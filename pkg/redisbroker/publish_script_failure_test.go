package redisbroker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/config"
	"github.com/messageloopio/messageloop/internal/stream"
)

func newPhaseARedisBroker(t *testing.T, redisCfg config.RedisConfig, username, password string) *redisBroker {
	t.Helper()
	admin := redis.NewClient(&redis.Options{Addr: redisCfg.Addr, Password: redisCfg.Password, DB: redisCfg.DB})
	t.Cleanup(func() { _ = admin.Close() })

	user := "phasea-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, admin.Do(ctx, "ACL", "SETUSER", user, "on", ">"+password, "~*", "+@all", "-"+username).Err())
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = admin.Do(cleanupCtx, "ACL", "DELUSER", user).Err()
	})

	broker := New(redisCfg).(*redisBroker)
	_ = broker.client.Close()
	broker.client = redis.NewClient(&redis.Options{
		Addr:     redisCfg.Addr,
		Username: user,
		Password: password,
		DB:       redisCfg.DB,
	})
	t.Cleanup(func() { _ = broker.client.Close() })
	return broker
}

func TestRedisPublishScript_PartialFailureRetainsIncrement(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	broker := New(redisCfg)
	startCtx, startCancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() { startDone <- broker.Start(startCtx, func(string, *stream.Publication) error { return nil }) }()
	ready, ok := broker.(interface{ Ready() <-chan struct{} })
	require.True(t, ok)
	select {
	case <-ready.Ready():
	case err := <-startDone:
		t.Fatalf("redis broker failed to start: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("redis broker did not become ready")
	}
	t.Cleanup(func() {
		startCancel()
		select {
		case <-startDone:
		case <-time.After(3 * time.Second):
			t.Log("redis broker did not stop within 3s")
		}
	})

	redisClient := redis.NewClient(&redis.Options{Addr: redisCfg.Addr, Password: redisCfg.Password, DB: redisCfg.DB})
	t.Cleanup(func() { _ = redisClient.Close() })

	channel := "dev:redis-publish-script-failure"
	streamKey := "ml2:stream:" + channel
	seqKey := "ml2:stream:seq:" + channel
	publication := &stream.Publication{Payload: []byte("first"), Kind: stream.PayloadKindText}

	offset, err := broker.Publish(channel, publication)
	require.NoError(t, err)
	require.NotZero(t, offset)
	seq, err := redisClient.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(1), seq)
	require.EqualValues(t, 1, redisClient.XLen(ctx, streamKey).Val())

	require.NoError(t, redisClient.Set(ctx, streamKey, "wrong-type", 0).Err())
	_, err = broker.Publish(channel, &stream.Publication{Payload: []byte("failed"), Kind: stream.PayloadKindText})
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "wrongtype")

	seq, err = redisClient.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(1), seq, "a rejected stream write must not consume a sequence number")
	streamType, err := redisClient.Type(ctx, streamKey).Result()
	require.NoError(t, err)
	require.Equal(t, "string", streamType)

	require.NoError(t, redisClient.Del(ctx, streamKey).Err())
	offset, err = broker.Publish(channel, &stream.Publication{Payload: []byte("recovered"), Kind: stream.PayloadKindText})
	require.NoError(t, err)
	require.NotZero(t, offset)
	seq, err = redisClient.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(2), seq, "recovery continues at the next dense sequence")
	entries, err := redisClient.XRange(ctx, streamKey, "-", "+").Result()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "2", entries[0].Values["s"])
}

func TestRedisPublishScript_WrongSeqTypeDoesNotWriteStream(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	broker := New(redisCfg)
	redisClient := redis.NewClient(&redis.Options{Addr: redisCfg.Addr, Password: redisCfg.Password, DB: redisCfg.DB})
	t.Cleanup(func() { _ = redisClient.Close() })

	channel := "dev:wrong-seq-type-" + uuid.NewString()
	streamKey := "ml2:stream:" + channel
	seqKey := "ml2:stream:seq:" + channel
	require.NoError(t, redisClient.RPush(ctx, seqKey, "not-a-counter").Err())

	_, err := broker.Publish(channel, &stream.Publication{Payload: []byte("x"), Kind: stream.PayloadKindText})
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "wrongtype")
	require.EqualValues(t, 0, redisClient.XLen(ctx, streamKey).Val(), "no stream entry may be written")
	require.Equal(t, "list", redisClient.Type(ctx, seqKey).Val())
}

func TestRedisPublishScript_XADDErrorRollsBackSeqIncrement(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// ACL-injected XADD failure passes the TYPE precheck and exercises the
	// runtime-error compensation path inside the Lua script.
	broker := newPhaseARedisBroker(t, redisCfg, "xadd", "phasea-pass")
	admin := redis.NewClient(&redis.Options{Addr: redisCfg.Addr, Password: redisCfg.Password, DB: redisCfg.DB})
	t.Cleanup(func() { _ = admin.Close() })

	channel := "dev:xadd-acl-failure-" + uuid.NewString()
	streamKey := "ml2:stream:" + channel
	seqKey := "ml2:stream:seq:" + channel

	_, err := broker.Publish(channel, &stream.Publication{Payload: []byte("failed"), Kind: stream.PayloadKindText})
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "xadd")
	require.Contains(t, strings.ToLower(err.Error()), "permission")
	seqExists, existsErr := admin.Exists(ctx, seqKey).Result()
	require.NoError(t, existsErr)
	require.Zero(t, seqExists, "the script must restore/delete the seq key when XADD fails")
	require.EqualValues(t, 0, admin.XLen(ctx, streamKey).Val())
}

func TestRedisPublishScript_PUBLISHErrorStillCommitsHistory(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	broker := newPhaseARedisBroker(t, redisCfg, "publish", "phasea-pass")
	admin := redis.NewClient(&redis.Options{Addr: redisCfg.Addr, Password: redisCfg.Password, DB: redisCfg.DB})
	t.Cleanup(func() { _ = admin.Close() })

	channel := "dev:publish-acl-failure-" + uuid.NewString()
	offset, err := broker.Publish(channel, &stream.Publication{Payload: []byte("durable"), Kind: stream.PayloadKindText})
	require.NoError(t, err, "PUBLISH failure is best-effort once history committed")
	require.NotZero(t, offset)
	require.EqualValues(t, 1, admin.XLen(ctx, "ml2:stream:"+channel).Val())
	seq, err := admin.Get(ctx, "ml2:stream:seq:"+channel).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(1), seq)
}

func TestRedisPublishScript_ConsecutivePublishHistoryConsistency(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)

	broker := New(redisCfg)
	channel := "dev:consecutive-" + uuid.NewString()
	for i := 0; i < 3; i++ {
		offset, err := broker.Publish(channel, &stream.Publication{
			Payload: []byte("message"),
			Kind:    stream.PayloadKindText,
		})
		require.NoError(t, err)
		require.NotZero(t, offset)
	}
	page, err := broker.History(channel, 0, 10)
	require.NoError(t, err)
	require.False(t, page.Gap)
	require.Len(t, page.Publications, 3)
	for i, pub := range page.Publications {
		require.Equal(t, uint64(i+1), pub.Seq)
	}
}

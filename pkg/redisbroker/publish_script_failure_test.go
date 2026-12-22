package redisbroker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/stream"
)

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
	require.Equal(t, int64(2), seq, "INCR survives the failed XADD because scripts do not roll back")
	streamType, err := redisClient.Type(ctx, streamKey).Result()
	require.NoError(t, err)
	require.Equal(t, "string", streamType)

	require.NoError(t, redisClient.Del(ctx, streamKey).Err())
	offset, err = broker.Publish(channel, &stream.Publication{Payload: []byte("recovered"), Kind: stream.PayloadKindText})
	require.NoError(t, err)
	require.NotZero(t, offset)
	seq, err = redisClient.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(3), seq, "the failed attempt leaves a dense sequence gap")
	entries, err := redisClient.XRange(ctx, streamKey, "-", "+").Result()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "3", entries[0].Values["s"])
}

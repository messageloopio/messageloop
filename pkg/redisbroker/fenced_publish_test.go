package redisbroker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/cluster"
	"github.com/messageloopio/messageloop/internal/stream"
)

func TestRedisFencedPublish_ValidatesLeaseAtomically(t *testing.T) {
	cfg := requireCommandBusRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	directory := NewSessionDirectory(cfg)
	t.Cleanup(func() { _ = directory.Shutdown(ctx) })

	sessionID := "sess-fenced-" + uuid.NewString()
	lease := &cluster.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-a",
		IncarnationID: "inc-a",
		LeaseVersion:  7,
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	ok, err := directory.CompareAndSwapSessionLease(ctx, nil, lease, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)

	fence := stream.PublishFence{
		SessionID:     sessionID,
		NodeID:        "node-a",
		IncarnationID: "inc-a",
		LeaseVersion:  lease.LeaseVersion,
	}
	broker := New(cfg)
	t.Cleanup(func() { _ = broker.(*redisBroker).client.Close() })
	fenced := broker.(stream.FencedBroker)
	admin := redis.NewClient(&redis.Options{Addr: cfg.Addr, Password: cfg.Password, DB: cfg.DB})
	t.Cleanup(func() { _ = admin.Close() })

	channel := "dev:fenced-publish-" + uuid.NewString()
	streamKey := "ml2:stream:" + channel
	seqKey := "ml2:stream:seq:" + channel

	offset, err := fenced.PublishFenced(ctx, channel, &stream.Publication{
		Payload: []byte("first"),
		Kind:    stream.PayloadKindText,
	}, fence)
	require.NoError(t, err)
	require.NotZero(t, offset)
	require.EqualValues(t, 1, admin.XLen(ctx, streamKey).Val())
	seq, err := admin.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(1), seq)

	stale := fence
	stale.LeaseVersion--
	_, err = fenced.PublishFenced(ctx, channel, &stream.Publication{
		Payload: []byte("stale"),
		Kind:    stream.PayloadKindText,
	}, stale)
	require.ErrorIs(t, err, cluster.ErrSessionFenced)
	require.EqualValues(t, 1, admin.XLen(ctx, streamKey).Val(), "stale epoch must not write history")
	seq, err = admin.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(1), seq, "stale epoch must not consume a sequence")

	wrongOwner := fence
	wrongOwner.IncarnationID = "inc-other"
	_, err = fenced.PublishFenced(ctx, channel, &stream.Publication{
		Payload: []byte("wrong-owner"),
		Kind:    stream.PayloadKindText,
	}, wrongOwner)
	require.ErrorIs(t, err, cluster.ErrSessionFenced)
	require.EqualValues(t, 1, admin.XLen(ctx, streamKey).Val())

	pubsub := admin.Subscribe(ctx, "ml2:pubsub:"+channel)
	messages := pubsub.Channel()
	t.Cleanup(func() { _ = pubsub.Close() })

	liveMarker := "live-" + uuid.NewString()
	require.NoError(t, fenced.PublishTransientFenced(ctx, channel, &stream.Publication{
		Payload: []byte(liveMarker),
		Kind:    stream.PayloadKindText,
	}, fence))
	waitRedisPubSubMarker(t, messages, liveMarker, time.Second)

	rejectedMarker := "rejected-" + uuid.NewString()
	require.ErrorIs(t, fenced.PublishTransientFenced(ctx, channel, &stream.Publication{
		Payload: []byte(rejectedMarker),
		Kind:    stream.PayloadKindText,
	}, stale), cluster.ErrSessionFenced)
	select {
	case message := <-messages:
		require.NotNil(t, message)
		decoded, err := deserializeMessage([]byte(message.Payload))
		require.NoError(t, err)
		require.NotContains(t, string(decoded.Payload), rejectedMarker)
	case <-time.After(150 * time.Millisecond):
	}

	// Server-side / system publishes keep the unfenced API and remain usable.
	offset, err = broker.Publish(channel, &stream.Publication{
		Payload: []byte("server"),
		Kind:    stream.PayloadKindText,
	})
	require.NoError(t, err)
	require.NotZero(t, offset)
	require.EqualValues(t, 2, admin.XLen(ctx, streamKey).Val())
	seq, err = admin.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(2), seq)
}

func TestRedisFencedPublish_FailClosedWhenRedisUnavailable(t *testing.T) {
	cfg := requireCommandBusRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	broker := New(cfg).(*redisBroker)
	admin := redis.NewClient(&redis.Options{Addr: cfg.Addr, Password: cfg.Password, DB: cfg.DB})
	t.Cleanup(func() { _ = admin.Close() })
	require.NoError(t, broker.client.Close())

	channel := "dev:fenced-unavailable-" + uuid.NewString()
	fence := stream.PublishFence{
		SessionID:     "sess-unavailable",
		NodeID:        "node-a",
		IncarnationID: "inc-a",
		LeaseVersion:  1,
	}
	_, err := broker.PublishFenced(ctx, channel, &stream.Publication{
		Payload: []byte("blocked"),
		Kind:    stream.PayloadKindText,
	}, fence)
	require.Error(t, err)
	require.False(t, errors.Is(err, cluster.ErrSessionFenced))
	require.EqualValues(t, 0, admin.XLen(ctx, "ml2:stream:"+channel).Val())

	err = broker.PublishTransientFenced(ctx, channel, &stream.Publication{
		Payload: []byte("blocked"),
		Kind:    stream.PayloadKindText,
	}, fence)
	require.Error(t, err)
}

func waitRedisPubSubMarker(t *testing.T, messages <-chan *redis.Message, marker string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case message := <-messages:
			if message == nil {
				continue
			}
			decoded, err := deserializeMessage([]byte(message.Payload))
			if err == nil && strings.Contains(string(decoded.Payload), marker) {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for Redis pub/sub marker %q", marker)
		}
	}
}

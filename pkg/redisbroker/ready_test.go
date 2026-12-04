package redisbroker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/config"
	"github.com/messageloopio/messageloop/internal/metrics"

	"github.com/messageloopio/messageloop/internal/stream"
)

// failPublishHook injects an error for the atomic publish script.
type failPublishHook struct{}

func (failPublishHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (failPublishHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "evalsha" || cmd.Name() == "eval" {
			return errors.New("injected publish script failure")
		}
		return next(ctx, cmd)
	}
}
func (failPublishHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// TestRedisBroker_Publish_ScriptFailureIsAtomic verifies the P0-2 atomic
// publish contract: since the seq numbering, the stream append, and the
// live PUBLISH all execute inside one Lua script, a failed script leaves no
// partial state — no seq issued, no stream entry. (The KD-K14 tolerance for
// a pub/sub delivery failure lives inside the script via redis.pcall: the
// script still succeeds when only the PUBLISH fails, so the caller's
// contract — an assigned offset means the log accepted the message — is
// unchanged.)
func TestRedisBroker_Publish_ScriptFailureIsAtomic(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)
	broker := New(redisCfg).(*redisBroker)
	t.Cleanup(func() { _ = broker.client.Close() })
	broker.client.AddHook(failPublishHook{})

	ch := "publish-atomic-failure"
	pub := &stream.Publication{Payload: []byte("msg"), Kind: stream.PayloadKindBinary}
	_, err := broker.Publish(ch, pub)
	require.Error(t, err, "a failed publish script must fail the publish")

	streamKey := broker.opts.StreamPrefix + ch
	length, lerr := broker.client.XLen(context.Background(), streamKey).Result()
	require.NoError(t, lerr)
	require.Equal(t, int64(0), length, "a failed script must leave no stream entry (atomicity)")

	// The seq counter was not incremented either: no phantom "seq issued,
	// no entry" middle gap (C4).
	seqKey := broker.opts.StreamPrefix + "seq:" + ch
	exists, serr := broker.client.Exists(context.Background(), seqKey).Result()
	require.NoError(t, serr)
	require.Equal(t, int64(0), exists, "a failed script must leave no seq counter key")
}

// TestRedisBroker_Publish_SeqKeyHygiene verifies C4 §7.8: Publish leaves both
// the seq counter key and the stream with a TTL, and PublishTransient never
// creates a seq key.
func TestRedisBroker_Publish_SeqKeyHygiene(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)
	broker := New(redisCfg).(*redisBroker)
	t.Cleanup(func() { _ = broker.client.Close() })
	ctx := context.Background()

	ch := "seq-key-hygiene"
	_, err := broker.Publish(ch, &stream.Publication{Payload: []byte("m"), Kind: stream.PayloadKindBinary})
	require.NoError(t, err)

	seqKey := broker.opts.StreamPrefix + "seq:" + ch
	streamTTL, err := broker.client.TTL(ctx, broker.opts.StreamPrefix+ch).Result()
	require.NoError(t, err)
	require.Greater(t, streamTTL, time.Duration(0), "the stream must carry a TTL")
	seqTTL, err := broker.client.TTL(ctx, seqKey).Result()
	require.NoError(t, err)
	require.Greater(t, seqTTL, time.Duration(0), "the seq counter key must carry a TTL")
	val, err := broker.client.Get(ctx, seqKey).Result()
	require.NoError(t, err)
	require.Equal(t, "1", val, "the seq counter starts at 1")

	transientCh := "seq-key-transient"
	err = broker.PublishTransient(transientCh, &stream.Publication{Payload: []byte("t"), Kind: stream.PayloadKindBinary})
	require.NoError(t, err)
	exists, err := broker.client.Exists(ctx, broker.opts.StreamPrefix+"seq:"+transientCh).Result()
	require.NoError(t, err)
	require.Zero(t, exists, "PublishTransient must never create a seq key")
}

// requireCommandBusRedis lives in cluster_command_bus_test.go; this test file
// re-uses it via the package-level helper. Keep a compile-time reference to
// config so imports stay stable.
var _ = config.RedisConfig{}

// TestRedisBroker_Ready_ClosesAfterSubscribe verifies the Ready signal: not
// closed before Start, closed once the pub/sub subscription is confirmed.
func TestRedisBroker_Ready_ClosesAfterSubscribe(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)
	broker := New(redisCfg).(*redisBroker)
	t.Cleanup(func() { _ = broker.client.Close() })

	select {
	case <-broker.Ready():
		t.Fatal("Ready must not be closed before Start")
	default:
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan error, 1)
	go func() { started <- broker.Start(ctx, func(string, *stream.Publication) error { return nil }) }()

	select {
	case <-broker.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("Ready must close once the subscription is live")
	}

	cancel()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("broker did not stop")
	}
}

// TestRedisBroker_Reconnect_CatchesUpMissedMessages verifies that messages
// published while the pub/sub connection was down are replayed from the
// stream after the reconnect, without duplicates.
func TestRedisBroker_Reconnect_CatchesUpMissedMessages(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)

	var mu sync.Mutex
	var received []uint64
	brokerA := New(redisCfg).(*redisBroker)
	brokerB := New(redisCfg).(*redisBroker)
	t.Cleanup(func() { _ = brokerB.client.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan error, 1)
	go func() {
		started <- brokerA.Start(ctx, func(_ string, pub *stream.Publication) error {
			mu.Lock()
			received = append(received, pub.Offset)
			mu.Unlock()
			return nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
		}
	})

	require.NoError(t, brokerA.Subscribe("catchup-ch"))
	select {
	case <-brokerA.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("broker never became ready")
	}

	waitForOffsets := func(want int) []uint64 {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(received)
			mu.Unlock()
			if n >= want {
				mu.Lock()
				snapshot := append([]uint64(nil), received...)
				mu.Unlock()
				return snapshot
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d offsets, have %v", want, received)
		return nil
	}

	// Warm the subscription with three live messages.
	var offsets []uint64
	for i := 0; i < 3; i++ {
		offset, err := brokerB.Publish("catchup-ch", &stream.Publication{Payload: []byte("live"), Kind: stream.PayloadKindBinary})
		require.NoError(t, err)
		offsets = append(offsets, offset)
	}
	waitForOffsets(3)

	// Simulate a disconnect: close the live pub/sub subscription. The retry
	// loop reconnects with 1s backoff.
	brokerA.pubsubMu.Lock()
	if brokerA.activePubSub != nil {
		_ = brokerA.activePubSub.Close()
	}
	brokerA.pubsubMu.Unlock()

	// Wait until the consumer has actually torn down the subscription before
	// publishing the missed messages, so they cannot be delivered live by the
	// old connection (which would make the catch-up path nondeterministic).
	require.Eventually(t, func() bool {
		brokerA.pubsubMu.Lock()
		defer brokerA.pubsubMu.Unlock()
		return brokerA.activePubSub == nil
	}, 5*time.Second, 25*time.Millisecond)

	// Publish two more messages while the consumer is disconnected.
	for i := 0; i < 2; i++ {
		offset, err := brokerB.Publish("catchup-ch", &stream.Publication{Payload: []byte("missed"), Kind: stream.PayloadKindBinary})
		require.NoError(t, err)
		offsets = append(offsets, offset)
	}

	// After the reconnect, all five messages must arrive exactly once, in
	// order: the two missed ones are caught up from the stream.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		snapshot := append([]uint64(nil), received...)
		mu.Unlock()
		if len(snapshot) >= 5 {
			require.Equal(t, offsets, snapshot, "every publication must arrive exactly once, in order")
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for catch-up, have %v want %v", received, offsets)
}

// TestRedisBroker_Publish_ConcurrentLiveDeliveryIsOrdered pins the P0-2
// source fix against real Redis: with the seq numbering, the stream append,
// and the live PUBLISH inside one atomic Lua script, concurrent publishers
// can no longer put a higher offset on the wire before a lower one — the
// consumer must receive every publication exactly once, in offset order.
// Before the fix the two round trips between XADD (offset assignment) and
// PUBLISH let a higher-offset publication win the race; the late lower
// offset was then dropped by the dedupe and never replayed (its history
// offset was already below the delivery cursor): silent, permanent loss.
func TestRedisBroker_Publish_ConcurrentLiveDeliveryIsOrdered(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)
	broker := New(redisCfg).(*redisBroker)
	t.Cleanup(func() { _ = broker.client.Close() })
	metricsObj := metrics.NewMetrics(prometheus.NewRegistry())
	broker.SetMetrics(metricsObj)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var mu sync.Mutex
	var delivered []uint64
	go func() {
		_ = broker.Start(ctx, func(_ string, pub *stream.Publication) error {
			mu.Lock()
			delivered = append(delivered, pub.Offset)
			mu.Unlock()
			return nil
		})
	}()
	select {
	case <-broker.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("broker did not become ready")
	}

	ch := "publish-concurrent-order"
	require.NoError(t, broker.Subscribe(ch))

	const publishers = 8
	const perPublisher = 12
	var wg sync.WaitGroup
	for p := 0; p < publishers; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			for i := 0; i < perPublisher; i++ {
				_, err := broker.Publish(ch, &stream.Publication{
					Payload: []byte{byte('a' + p), byte('0' + i)},
					Kind:    stream.PayloadKindBinary,
				})
				require.NoError(t, err)
			}
		}(p)
	}
	wg.Wait()

	total := publishers * perPublisher
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(delivered) == total
	}, 5*time.Second, 20*time.Millisecond, "every publication must be delivered exactly once")

	mu.Lock()
	defer mu.Unlock()
	for i := 1; i < len(delivered); i++ {
		require.Less(t, delivered[i-1], delivered[i],
			"live delivery must follow offset order even under concurrent publishers (P0-2)")
	}
	require.Equal(t, float64(0), testutil.ToFloat64(metricsObj.LiveReorderTotal),
		"no publication may arrive out of order")
}

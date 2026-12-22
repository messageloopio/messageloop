package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/config"
	"github.com/messageloopio/messageloop/internal/proxy"
	"github.com/messageloopio/messageloop/internal/runtime"
	"github.com/messageloopio/messageloop/internal/stream"
	shared "github.com/messageloopio/messageloop/protocol"
)

type multiBlockingRPCProxy struct {
	noopProxyCore
	started     chan struct{}
	contextDone chan struct{}
	releaseCh   chan struct{}
	releaseOnce sync.Once
	sideEffects atomic.Int32
}

func (p *multiBlockingRPCProxy) release() {
	p.releaseOnce.Do(func() { close(p.releaseCh) })
}

func (p *multiBlockingRPCProxy) RPC(ctx context.Context, _ *proxy.RPCProxyRequest) (*proxy.RPCProxyResponse, error) {
	p.started <- struct{}{}
	select {
	case <-ctx.Done():
		p.contextDone <- struct{}{}
		return nil, ctx.Err()
	case <-p.releaseCh:
		p.sideEffects.Add(1)
		return &proxy.RPCProxyResponse{}, nil
	}
}

type countingRPCProxy struct {
	noopProxyCore
	calls atomic.Int32
}

func (p *countingRPCProxy) RPC(context.Context, *proxy.RPCProxyRequest) (*proxy.RPCProxyResponse, error) {
	p.calls.Add(1)
	return &proxy.RPCProxyResponse{}, nil
}

func TestProxyRPC_CanceledBeforeProxyInvocation(t *testing.T) {
	node := runtime.NewNode(nil)
	p := &countingRPCProxy{}
	require.NoError(t, node.AddProxy(p, "phasea:rpc", "execute"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := node.ProxyRPC(ctx, "phasea:rpc", "execute", &proxy.RPCProxyRequest{})
	require.ErrorIs(t, err, proxy.ErrNotInvoked)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, p.calls.Load(), "an operation canceled before Proxy.RPC must not invoke the backend")
}

type multiRPCOutcome struct {
	sideEffects   int32
	contextClosed int
	handlerErrors int
}

func runMultiRPCRace(t *testing.T, nodes *takeoverRaceNodes) multiRPCOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const rpcCount = 4
	channel := takeoverRaceNamespace + ":multi-rpc-" + uuid.NewString()
	p := &multiBlockingRPCProxy{
		started:     make(chan struct{}, rpcCount),
		contextDone: make(chan struct{}, rpcCount),
		releaseCh:   make(chan struct{}),
	}
	require.NoError(t, nodes.a.AddProxy(p, channel, "execute"))
	defer p.release()

	oldTransport := newTakeoverTransport(false)
	oldClient, oldClose := connectRaceClient(t, ctx, nodes.a, oldTransport, shared.JSONMarshaler{}, "", "multi-old")
	defer func() { _ = oldClose() }()

	handlers := make(chan error, rpcCount)
	for i := 0; i < rpcCount; i++ {
		message := rpcRaceMessage(fmt.Sprintf("rpc-%d", i), channel)
		go func() {
			handlers <- oldClient.HandleRPC(ctx, message, message.GetRpcRequest())
		}()
	}
	for i := 0; i < rpcCount; i++ {
		require.True(t, waitSignal(p.started, takeoverRaceTimeout), "RPC never reached the proxy")
	}

	newTransport := newTakeoverTransport(false)
	_, newClose := connectRaceClient(t, ctx, nodes.b, newTransport, shared.JSONMarshaler{}, oldClient.SessionID(), "multi-new")
	defer func() { _ = newClose() }()

	for i := 0; i < rpcCount; i++ {
		select {
		case <-p.contextDone:
		case <-time.After(takeoverRaceTimeout):
			t.Fatal("Fence did not cancel every in-flight RPC context")
		}
	}
	p.release()

	handlerErrors := 0
	for i := 0; i < rpcCount; i++ {
		if err := mustWaitError(t, handlers, takeoverRaceTimeout); err != nil {
			handlerErrors++
		}
	}
	return multiRPCOutcome{
		sideEffects:   p.sideEffects.Load(),
		contextClosed: rpcCount,
		handlerErrors: handlerErrors,
	}
}

func TestTakeoverRace_OldSessionRPC_MultipleInFlight(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, &config.Server{RPCTimeout: "10s"})
	for iteration := 0; iteration < takeoverRaceIterations; iteration++ {
		outcome := runMultiRPCRace(t, nodes)
		require.Zero(t, outcome.sideEffects, "fenced proxies must not execute side effects")
		require.Equal(t, 4, outcome.contextClosed)
		require.Equal(t, 4, outcome.handlerErrors, "every old-owner RPC must fail after fencing")
	}
}

func waitPubSubMarker(t *testing.T, messages <-chan *redis.Message, marker string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case message := <-messages:
			if message != nil && redisPubSubContains(t, []byte(message.Payload), marker) {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for pub/sub marker %q", marker)
		}
	}
}

func redisPubSubContains(t *testing.T, payload []byte, marker string) bool {
	t.Helper()
	var envelope struct {
		Payload []byte `json:"p"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return false
	}
	return strings.Contains(string(envelope.Payload), marker)
}

func TestSessionPublishFencing_NewOwnerAndServerPublishContinue(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	channel := takeoverRaceNamespace + ":owner-continue-" + uuid.NewString()
	streamKey := "ml2:stream:" + channel
	pubsub := nodes.redis.Subscribe(ctx, "ml2:pubsub:"+channel)
	pubsubMessages := pubsub.Channel()
	defer func() { _ = pubsub.Close() }()

	oldTransport := newTakeoverTransport(false)
	oldClient, oldClose := connectRaceClient(t, ctx, nodes.a, oldTransport, shared.JSONMarshaler{}, "", "owner-old")
	defer func() { _ = oldClose() }()
	subscribeRaceClient(t, ctx, oldClient, channel)

	require.NoError(t, oldClient.HandleMessage(ctx, publishRaceMessage("old-before", channel, "old-before", false)))
	require.EqualValues(t, 1, nodes.redis.XLen(ctx, streamKey).Val())

	newTransport := newTakeoverTransport(false)
	newClient, newClose := connectRaceClientWithRecovery(t, ctx, nodes.b, newTransport, shared.JSONMarshaler{},
		oldClient.SessionID(), "owner-new", channel)
	defer func() { _ = newClose() }()

	require.Error(t, oldClient.HandleMessage(ctx, publishRaceMessage("old-after", channel, "old-after", false)),
		"the fenced owner must not publish")
	require.EqualValues(t, 1, nodes.redis.XLen(ctx, streamKey).Val())

	require.NoError(t, newClient.HandleMessage(ctx, publishRaceMessage("new-after", channel, "new-after", false)))
	require.EqualValues(t, 2, nodes.redis.XLen(ctx, streamKey).Val())
	require.True(t, transportHasPublishAck(t, newTransport, "new-after"))
	require.True(t, waitTransportPublication(t, newTransport, "new-after", time.Second))

	transientMarker := "owner-transient-" + uuid.NewString()
	require.NoError(t, newClient.HandleMessage(ctx,
		publishRaceMessage("new-transient", channel, transientMarker, true)))
	waitPubSubMarker(t, pubsubMessages, transientMarker, time.Second)

	offset, err := nodes.b.Publish(channel, &stream.Publication{
		Payload: []byte("server-persistent"),
		Kind:    stream.PayloadKindText,
	})
	require.NoError(t, err)
	require.NotZero(t, offset)
	require.EqualValues(t, 3, nodes.redis.XLen(ctx, streamKey).Val())

	serverTransientMarker := "server-transient-" + uuid.NewString()
	require.NoError(t, nodes.b.PublishTransient(channel, &stream.Publication{
		Payload: []byte(serverTransientMarker),
		Kind:    stream.PayloadKindText,
	}))
	waitPubSubMarker(t, pubsubMessages, serverTransientMarker, time.Second)
}

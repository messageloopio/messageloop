package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	clusterpkg "github.com/messageloopio/messageloop/internal/cluster"
	"github.com/messageloopio/messageloop/internal/config"
	"github.com/messageloopio/messageloop/internal/proxy"
	"github.com/messageloopio/messageloop/internal/runtime"
	"github.com/messageloopio/messageloop/internal/session"
	"github.com/messageloopio/messageloop/internal/stream"
	protocol "github.com/messageloopio/messageloop/internal/wire"
	"github.com/messageloopio/messageloop/pkg/redisbroker"
	shared "github.com/messageloopio/messageloop/protocol"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

const (
	takeoverRaceIterations = 100
	takeoverRaceDB         = 13
	takeoverRaceNamespace  = "race"
	takeoverRaceTimeout    = 3 * time.Second
)

type noopProxyCore struct{}

func (noopProxyCore) RPC(context.Context, *proxy.RPCProxyRequest) (*proxy.RPCProxyResponse, error) {
	return nil, nil
}

func (noopProxyCore) Authenticate(context.Context, *proxy.AuthenticateProxyRequest) (*proxy.AuthenticateProxyResponse, error) {
	return &proxy.AuthenticateProxyResponse{}, nil
}

func (noopProxyCore) SubscribeAcl(context.Context, *proxy.SubscribeAclProxyRequest) (*proxy.SubscribeAclProxyResponse, error) {
	return &proxy.SubscribeAclProxyResponse{}, nil
}

func (noopProxyCore) PublishAcl(context.Context, *proxy.PublishAclProxyRequest) (*proxy.PublishAclProxyResponse, error) {
	return &proxy.PublishAclProxyResponse{}, nil
}

func (noopProxyCore) OnConnected(context.Context, *proxy.OnConnectedProxyRequest) (*proxy.OnConnectedProxyResponse, error) {
	return &proxy.OnConnectedProxyResponse{}, nil
}

func (noopProxyCore) OnSubscribed(context.Context, *proxy.OnSubscribedProxyRequest) (*proxy.OnSubscribedProxyResponse, error) {
	return &proxy.OnSubscribedProxyResponse{}, nil
}

func (noopProxyCore) OnUnsubscribed(context.Context, *proxy.OnUnsubscribedProxyRequest) (*proxy.OnUnsubscribedProxyResponse, error) {
	return &proxy.OnUnsubscribedProxyResponse{}, nil
}

func (noopProxyCore) OnDisconnected(context.Context, *proxy.OnDisconnectedProxyRequest) (*proxy.OnDisconnectedProxyResponse, error) {
	return &proxy.OnDisconnectedProxyResponse{}, nil
}

func (noopProxyCore) AuthenticateAPIKey(context.Context, *proxy.AuthenticateAPIKeyProxyRequest) (*proxy.AuthenticateAPIKeyProxyResponse, error) {
	return &proxy.AuthenticateAPIKeyProxyResponse{}, nil
}

func (noopProxyCore) Name() string { return "takeover-race-proxy" }

func (noopProxyCore) Close() error { return nil }

type takeoverAuthProxy struct {
	noopProxyCore
	userID string
}

func (p *takeoverAuthProxy) Authenticate(context.Context, *proxy.AuthenticateProxyRequest) (*proxy.AuthenticateProxyResponse, error) {
	return &proxy.AuthenticateProxyResponse{
		UserInfo: &proxy.UserInfo{ID: p.userID, Namespace: takeoverRaceNamespace},
	}, nil
}

type blockingPublishProxy struct {
	noopProxyCore
	started     chan struct{}
	releaseCh   chan struct{}
	releaseOnce sync.Once
}

func (p *blockingPublishProxy) release() {
	p.releaseOnce.Do(func() { close(p.releaseCh) })
}

func (p *blockingPublishProxy) PublishAcl(context.Context, *proxy.PublishAclProxyRequest) (*proxy.PublishAclProxyResponse, error) {
	p.started <- struct{}{}
	<-p.releaseCh
	return &proxy.PublishAclProxyResponse{}, nil
}

type blockingRPCProxy struct {
	noopProxyCore
	cancellable bool
	started     chan struct{}
	releaseCh   chan struct{}
	releaseOnce sync.Once
	contextDone chan struct{}
	sideEffect  atomic.Int32
	rpcContext  atomic.Pointer[context.Context]
}

func (p *blockingRPCProxy) release() {
	p.releaseOnce.Do(func() { close(p.releaseCh) })
}

func (p *blockingRPCProxy) RPC(ctx context.Context, _ *proxy.RPCProxyRequest) (*proxy.RPCProxyResponse, error) {
	p.rpcContext.Store(&ctx)
	p.started <- struct{}{}
	if p.cancellable {
		select {
		case <-ctx.Done():
			p.contextDone <- struct{}{}
			return nil, ctx.Err()
		case <-p.releaseCh:
			p.sideEffect.Add(1)
			return &proxy.RPCProxyResponse{}, nil
		}
	}
	<-p.releaseCh
	p.sideEffect.Add(1)
	return &proxy.RPCProxyResponse{}, nil
}

func (p *blockingRPCProxy) contextErr() error {
	if stored := p.rpcContext.Load(); stored != nil {
		return (*stored).Err()
	}
	return nil
}

type takeoverTransport struct {
	mu            sync.Mutex
	frames        [][]byte
	closed        atomic.Bool
	closeCount    atomic.Int32
	closeReason   protocol.Disconnect
	written       chan struct{}
	writeStarted  chan struct{}
	continueWrite chan struct{}
	releaseOnce   sync.Once
	blocking      atomic.Bool
}

func newTakeoverTransport(blocking bool) *takeoverTransport {
	return &takeoverTransport{
		written:       make(chan struct{}, 256),
		writeStarted:  make(chan struct{}, 1),
		continueWrite: make(chan struct{}),
	}
}

func (t *takeoverTransport) enableBlocking() { t.blocking.Store(true) }

func (t *takeoverTransport) releaseWrite() {
	t.releaseOnce.Do(func() { close(t.continueWrite) })
}

func (t *takeoverTransport) Write(data []byte) error {
	t.mu.Lock()
	t.frames = append(t.frames, append([]byte(nil), data...))
	t.mu.Unlock()
	if t.blocking.Load() {
		t.writeStarted <- struct{}{}
		<-t.continueWrite
		return nil
	}
	select {
	case t.written <- struct{}{}:
	default:
	}
	return nil
}

func (t *takeoverTransport) WriteMany(data ...[]byte) error {
	for _, item := range data {
		if err := t.Write(item); err != nil {
			return err
		}
	}
	return nil
}

func (t *takeoverTransport) Close(disconnect protocol.Disconnect) error {
	t.closed.Store(true)
	t.closeCount.Add(1)
	t.mu.Lock()
	t.closeReason = disconnect
	t.mu.Unlock()
	return nil
}

func (t *takeoverTransport) Healthy() error {
	if t.closed.Load() {
		return errors.New("transport closed")
	}
	return nil
}

func (t *takeoverTransport) RemoteAddr() string { return "127.0.0.1:65535" }

func (t *takeoverTransport) messagesSnapshot() [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([][]byte, 0, len(t.frames))
	for _, data := range t.frames {
		out = append(out, append([]byte(nil), data...))
	}
	return out
}

func (t *takeoverTransport) isClosed() bool { return t.closed.Load() }

type blockingMarshaler struct {
	shared.JSONMarshaler
	enabled     atomic.Bool
	started     chan struct{}
	releaseCh   chan struct{}
	releaseOnce sync.Once
}

func newBlockingMarshaler() *blockingMarshaler {
	return &blockingMarshaler{
		started:   make(chan struct{}, 1),
		releaseCh: make(chan struct{}),
	}
}

func (m *blockingMarshaler) MarshalAppend(buf []byte, msg any) ([]byte, error) {
	if m.enabled.Load() {
		m.started <- struct{}{}
		<-m.releaseCh
	}
	return m.JSONMarshaler.MarshalAppend(buf, msg)
}

func (m *blockingMarshaler) enable() { m.enabled.Store(true) }
func (m *blockingMarshaler) release() {
	m.releaseOnce.Do(func() { close(m.releaseCh) })
}

type takeoverRaceNodes struct {
	a         *runtime.Node
	b         *runtime.Node
	directory clusterpkg.SessionDirectory
	redis     *redis.Client
}

func newTakeoverRaceNodes(t *testing.T, nodeAConfig *config.Server) *takeoverRaceNodes {
	t.Helper()
	ctx := context.Background()
	redisCfg := requireClusterRedis(t, takeoverRaceDB)
	if nodeAConfig == nil {
		nodeAConfig = &config.Server{RequireAuth: true}
	}
	nodeAConfig.RequireAuth = true
	nodeBConfig := &config.Server{RequireAuth: true}

	nodeA := newClusterRedisTestNodeWithConfig(t, ctx, redisCfg, "takeover-a", nodeAConfig)
	nodeB := newClusterRedisTestNodeWithConfig(t, ctx, redisCfg, "takeover-b", nodeBConfig)
	require.NoError(t, nodeA.AddProxy(&takeoverAuthProxy{userID: "race-user"}, "", session.SystemMethodAuthenticate))
	require.NoError(t, nodeB.AddProxy(&takeoverAuthProxy{userID: "race-user"}, "", session.SystemMethodAuthenticate))

	directory := redisbroker.NewSessionDirectory(redisCfg)
	redisClient := redis.NewClient(&redis.Options{Addr: redisCfg.Addr, Password: redisCfg.Password, DB: redisCfg.DB})
	t.Cleanup(func() {
		_ = redisClient.Close()
		_ = directory.Shutdown(ctx)
	})

	return &takeoverRaceNodes{a: nodeA, b: nodeB, directory: directory, redis: redisClient}
}

func connectRaceClient(t *testing.T, ctx context.Context, node *runtime.Node, transport *takeoverTransport, marshaler shared.Marshaler, sessionID, clientID string) (*runtime.Session, func() error) {
	return connectRaceClientWithRecovery(t, ctx, node, transport, marshaler, sessionID, clientID, "")
}

func connectRaceClientWithRecovery(t *testing.T, ctx context.Context, node *runtime.Node, transport *takeoverTransport, marshaler shared.Marshaler, sessionID, clientID, recoverChannel string) (*runtime.Session, func() error) {
	t.Helper()
	client, closeFn, err := runtime.NewClient(ctx, node, transport, marshaler)
	require.NoError(t, err)
	var subscriptions []*clientpb.Subscription
	if recoverChannel != "" {
		subscriptions = []*clientpb.Subscription{{
			Channel: recoverChannel,
			Recover: true,
			Fresh:   true,
		}}
	}
	connect := &clientpb.InboundMessage{
		Id: "connect-" + clientID,
		Envelope: &clientpb.InboundMessage_Connect{
			Connect: &clientpb.Connect{
				Version:       "2.0.0",
				ClientId:      clientID,
				Token:         "token",
				SessionId:     sessionID,
				Subscriptions: subscriptions,
			},
		},
	}
	require.NoError(t, client.HandleMessage(ctx, connect))
	return client, closeFn
}

func subscribeRaceClient(t *testing.T, ctx context.Context, client *runtime.Session, channel string) {
	t.Helper()
	message := &clientpb.InboundMessage{
		Id: "subscribe-" + uuid.NewString(),
		Envelope: &clientpb.InboundMessage_Subscribe{
			Subscribe: &clientpb.Subscribe{Subscriptions: []*clientpb.Subscription{{Channel: channel}}},
		},
	}
	require.NoError(t, client.HandleMessage(ctx, message))
}

func publishRaceMessage(id, channel, marker string, transient bool) *clientpb.InboundMessage {
	return &clientpb.InboundMessage{
		Id: id,
		Envelope: &clientpb.InboundMessage_Publish{
			Publish: &clientpb.Publish{
				Channel:   channel,
				Transient: transient,
				Payload:   &sharedpb.Payload{Data: &sharedpb.Payload_Text{Text: marker}},
			},
		},
	}
}

type publishRaceOutcome struct {
	publishErr   error
	streamLength int64
	seq          int64
	pubsubSeen   bool
	newOwnerSeen bool
	oldAckSeen   bool
	duplicates   int
	timeline     string
}

func runPublishRace(t *testing.T, nodes *takeoverRaceNodes, transient bool) publishRaceOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	channel := takeoverRaceNamespace + ":publish-" + uuid.NewString()
	marker := "publish-marker-" + uuid.NewString()
	publishProxy := &blockingPublishProxy{started: make(chan struct{}, 1), releaseCh: make(chan struct{})}
	require.NoError(t, nodes.a.AddProxy(publishProxy, channel, "publish"))
	defer publishProxy.release()

	oldTransport := newTakeoverTransport(false)
	oldClient, oldClose := connectRaceClient(t, ctx, nodes.a, oldTransport, shared.JSONMarshaler{}, "", "client-old")
	defer func() { _ = oldClose() }()
	subscribeRaceClient(t, ctx, oldClient, channel)

	pubsub := nodes.redis.Subscribe(ctx, "ml2:pubsub:"+channel)
	pubsubMessages := pubsub.Channel()
	defer func() { _ = pubsub.Close() }()

	newTransport := newTakeoverTransport(false)
	publishStart := time.Now()
	handlerDone := make(chan error, 1)
	go func() {
		handlerDone <- oldClient.HandleMessage(ctx, publishRaceMessage("publish-old", channel, marker, transient))
	}()
	require.True(t, waitSignal(publishProxy.started, takeoverRaceTimeout), "publish handler never reached ACL barrier")

	takeoverStart := time.Now()
	newClient, newClose := connectRaceClientWithRecovery(t, ctx, nodes.b, newTransport, shared.JSONMarshaler{}, oldClient.SessionID(), "client-new", channel)
	defer func() { _ = newClose() }()
	lease, err := nodes.directory.GetSessionLease(ctx, oldClient.SessionID())
	require.NoError(t, err)
	require.Equal(t, nodes.b.ClusterNodeID(), lease.NodeID)
	require.Equal(t, nodes.b.ClusterIncarnationID(), lease.IncarnationID)
	_, ok := nodes.b.Hub().LookupSubscriber(channel, newClient)
	require.True(t, ok, "new owner did not restore subscription")
	takeoverDone := time.Now()

	publishProxy.release()
	publishErr := mustWaitError(t, handlerDone, takeoverRaceTimeout)
	handlerDoneAt := time.Now()

	pubsubSeen := false
	select {
	case message := <-pubsubMessages:
		pubsubSeen = strings.Contains(message.Payload, marker)
	case <-time.After(300 * time.Millisecond):
	}
	newOwnerSeen := waitTransportPublication(t, newTransport, marker, 100*time.Millisecond)

	streamKey := "ml2:stream:" + channel
	streamLength, err := nodes.redis.XLen(ctx, streamKey).Result()
	require.NoError(t, err)
	seqValue, err := nodes.redis.Get(ctx, "ml2:stream:seq:"+channel).Int64()
	if errors.Is(err, redis.Nil) {
		seqValue = 0
	} else {
		require.NoError(t, err)
	}

	return publishRaceOutcome{
		publishErr:   publishErr,
		streamLength: streamLength,
		seq:          seqValue,
		pubsubSeen:   pubsubSeen,
		newOwnerSeen: newOwnerSeen,
		oldAckSeen:   transportHasPublishAck(t, oldTransport, "publish-old"),
		duplicates:   countTransportPublications(t, newTransport, marker),
		timeline: fmt.Sprintf("publishStart=%s takeoverStart=%s leaseCASAndTakeoverDone=%s handlerDone=%s",
			publishStart.Format(time.RFC3339Nano), takeoverStart.Format(time.RFC3339Nano), takeoverDone.Format(time.RFC3339Nano), handlerDoneAt.Format(time.RFC3339Nano)),
	}
}

func TestTakeoverRace_OldSessionPublish(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, nil)
	failures := 0
	for iteration := 0; iteration < takeoverRaceIterations; iteration++ {
		outcome := runPublishRace(t, nodes, false)
		if outcome.streamLength != 0 || outcome.seq != 0 || outcome.pubsubSeen || outcome.newOwnerSeen || outcome.oldAckSeen || outcome.duplicates != 0 {
			failures++
			if failures <= 3 {
				t.Logf("persistent publish race failure iteration=%d outcome=%+v timeline=%s", iteration, outcome, outcome.timeline)
			}
		}
		if iteration == 0 {
			t.Logf("persistent publish race timeline=%s streamLength=%d seq=%d pubsubSeen=%t newOwnerSeen=%t oldAckSeen=%t duplicates=%d publishErr=%v",
				outcome.timeline, outcome.streamLength, outcome.seq, outcome.pubsubSeen, outcome.newOwnerSeen, outcome.oldAckSeen, outcome.duplicates, outcome.publishErr)
		}
	}
	if failures != 0 {
		t.Errorf("old owner committed persistent publications after takeover in %d/%d iterations", failures, takeoverRaceIterations)
	}
}

func TestTakeoverRace_OldSessionPublishTransient(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, nil)
	failures := 0
	for iteration := 0; iteration < takeoverRaceIterations; iteration++ {
		outcome := runPublishRace(t, nodes, true)
		if outcome.streamLength != 0 || outcome.seq != 0 || outcome.pubsubSeen || outcome.newOwnerSeen || outcome.oldAckSeen || outcome.duplicates != 0 {
			failures++
			if failures <= 3 {
				t.Logf("transient publish race failure iteration=%d outcome=%+v timeline=%s", iteration, outcome, outcome.timeline)
			}
		}
		if iteration == 0 {
			t.Logf("transient publish race timeline=%s streamLength=%d seq=%d pubsubSeen=%t newOwnerSeen=%t oldAckSeen=%t duplicates=%d publishErr=%v",
				outcome.timeline, outcome.streamLength, outcome.seq, outcome.pubsubSeen, outcome.newOwnerSeen, outcome.oldAckSeen, outcome.duplicates, outcome.publishErr)
		}
	}
	if failures != 0 {
		t.Errorf("old owner committed transient publications after takeover in %d/%d iterations", failures, takeoverRaceIterations)
	}
}

type rpcRaceOutcome struct {
	contextCanceledAfterTakeover bool
	sideEffects                  int32
	handlerErr                   error
	replySeen                    bool
	timeline                     string
}

func rpcRaceMessage(id, channel string) *clientpb.InboundMessage {
	return &clientpb.InboundMessage{
		Id: id,
		Envelope: &clientpb.InboundMessage_RpcRequest{
			RpcRequest: &clientpb.RpcRequest{
				Channel: channel,
				Method:  "execute",
				Payload: &sharedpb.Payload{Data: &sharedpb.Payload_Text{Text: "rpc"}},
			},
		},
	}
}

func runRPCRace(t *testing.T, nodes *takeoverRaceNodes, cancellable bool) rpcRaceOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	channel := takeoverRaceNamespace + ":rpc-" + uuid.NewString()
	rpcProxy := &blockingRPCProxy{
		cancellable: cancellable,
		started:     make(chan struct{}, 1),
		releaseCh:   make(chan struct{}),
		contextDone: make(chan struct{}, 1),
	}
	require.NoError(t, nodes.a.AddProxy(rpcProxy, channel, "execute"))
	defer rpcProxy.release()

	oldTransport := newTakeoverTransport(false)
	oldClient, oldClose := connectRaceClient(t, ctx, nodes.a, oldTransport, shared.JSONMarshaler{}, "", "client-old")
	defer func() { _ = oldClose() }()

	rpcStart := time.Now()
	handlerDone := make(chan error, 1)
	go func() {
		handlerDone <- oldClient.HandleRPC(ctx, rpcRaceMessage("rpc-old", channel), rpcRaceMessage("rpc-old", channel).GetRpcRequest())
	}()
	require.True(t, waitSignal(rpcProxy.started, takeoverRaceTimeout), "RPC handler never reached proxy barrier")

	takeoverStart := time.Now()
	newTransport := newTakeoverTransport(false)
	_, newClose := connectRaceClient(t, ctx, nodes.b, newTransport, shared.JSONMarshaler{}, oldClient.SessionID(), "client-new")
	defer func() { _ = newClose() }()
	lease, err := nodes.directory.GetSessionLease(ctx, oldClient.SessionID())
	require.NoError(t, err)
	require.Equal(t, nodes.b.ClusterNodeID(), lease.NodeID)
	require.Equal(t, nodes.b.ClusterIncarnationID(), lease.IncarnationID)
	takeoverDone := time.Now()
	contextCanceled := rpcProxy.contextErr() != nil

	var handlerErr error
	rpcProxy.release()
	handlerErr = mustWaitError(t, handlerDone, takeoverRaceTimeout)
	handlerDoneAt := time.Now()

	return rpcRaceOutcome{
		contextCanceledAfterTakeover: contextCanceled,
		sideEffects:                  rpcProxy.sideEffect.Load(),
		handlerErr:                   handlerErr,
		replySeen:                    transportHasRPCReply(t, oldTransport, "rpc-old"),
		timeline: fmt.Sprintf("rpcStart=%s takeoverStart=%s leaseCASAndTakeoverDone=%s contextCanceledAfterTakeover=%t handlerDone=%s",
			rpcStart.Format(time.RFC3339Nano), takeoverStart.Format(time.RFC3339Nano), takeoverDone.Format(time.RFC3339Nano), contextCanceled, handlerDoneAt.Format(time.RFC3339Nano)),
	}
}

func TestTakeoverRace_OldSessionRPC_Cancellable(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, &config.Server{RPCTimeout: "10s"})
	failures := 0
	for iteration := 0; iteration < takeoverRaceIterations; iteration++ {
		outcome := runRPCRace(t, nodes, true)
		if !outcome.contextCanceledAfterTakeover || outcome.sideEffects != 0 || outcome.replySeen {
			failures++
			if failures <= 3 {
				t.Logf("cancellable RPC race failure iteration=%d outcome=%+v", iteration, outcome)
			}
		}
		if iteration == 0 {
			t.Logf("cancellable RPC race outcome=%+v", outcome)
		}
	}
	if failures != 0 {
		t.Errorf("takeover did not cancel in-flight cancellable RPC after takeover in %d/%d iterations", failures, takeoverRaceIterations)
	}
}

func TestTakeoverRace_OldSessionRPC_NonCancelable(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, nil)
	for iteration := 0; iteration < takeoverRaceIterations; iteration++ {
		outcome := runRPCRace(t, nodes, false)
		require.Equal(t, int32(1), outcome.sideEffects, "non-cancelable proxy must execute exactly once after release")
		require.Error(t, outcome.handlerErr, "old owner must not receive a successful RPC reply after fencing")
		require.False(t, outcome.replySeen, "old transport must not receive RPC reply after fencing")
		if iteration == 0 {
			t.Logf("non-cancelable RPC race outcome=%+v", outcome)
		}
	}
}

func TestTakeoverRace_OldSessionRPC_TimeoutConcurrent(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, &config.Server{RPCTimeout: "100ms"})
	for iteration := 0; iteration < takeoverRaceIterations; iteration++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		channel := takeoverRaceNamespace + ":rpc-timeout-" + uuid.NewString()
		rpcProxy := &blockingRPCProxy{
			cancellable: true,
			started:     make(chan struct{}, 1),
			releaseCh:   make(chan struct{}),
			contextDone: make(chan struct{}, 1),
		}
		require.NoError(t, nodes.a.AddProxy(rpcProxy, channel, "execute"))
		defer rpcProxy.release()

		oldTransport := newTakeoverTransport(false)
		oldClient, oldClose := connectRaceClient(t, ctx, nodes.a, oldTransport, shared.JSONMarshaler{}, "", "client-old")
		defer func() { _ = oldClose() }()

		handlerDone := make(chan error, 1)
		rpcMessage := rpcRaceMessage("rpc-old", channel)
		go func() {
			handlerDone <- oldClient.HandleRPC(ctx, rpcMessage, rpcMessage.GetRpcRequest())
		}()
		require.True(t, waitSignal(rpcProxy.started, takeoverRaceTimeout), "RPC handler never reached proxy barrier")

		newTransport := newTakeoverTransport(false)
		newClient, newClose, err := runtime.NewClient(ctx, nodes.b, newTransport, shared.JSONMarshaler{})
		require.NoError(t, err)
		defer func() { _ = newClose() }()
		resume := &clientpb.InboundMessage{
			Id: "connect-new",
			Envelope: &clientpb.InboundMessage_Connect{
				Connect: &clientpb.Connect{
					Version:   "2.0.0",
					ClientId:  "client-new",
					Token:     "token",
					SessionId: oldClient.SessionID(),
				},
			},
		}

		start := make(chan struct{})
		takeoverDone := make(chan error, 1)
		timeoutDone := make(chan struct{})
		timeout := nodes.a.GetRPCTimeout()
		go func() {
			<-start
			takeoverDone <- newClient.HandleMessage(ctx, resume)
		}()
		go func() {
			<-start
			<-time.After(timeout)
			close(timeoutDone)
		}()
		close(start)

		require.True(t, waitSignal(rpcProxy.contextDone, 2*time.Second), "RPC context never timed out")
		require.True(t, waitSignal(timeoutDone, 2*time.Second), "RPC timeout barrier never fired")
		takeoverErr := mustWaitError(t, takeoverDone, takeoverRaceTimeout)
		handlerErr := mustWaitError(t, handlerDone, takeoverRaceTimeout)
		require.Equal(t, int32(0), rpcProxy.sideEffect.Load())
		require.True(t, handlerErr != nil || transportHasRPCError(t, oldTransport, "rpc-old"), "old caller must observe the RPC failure")
		require.False(t, transportHasRPCReply(t, oldTransport, "rpc-old"))
		if iteration == 0 {
			t.Logf("concurrent RPC timeout race takeoverErr=%v handlerErr=%v contextCanceled=%v", takeoverErr, handlerErr, rpcProxy.contextErr())
		}
	}
}

type broadcastRaceOutcome struct {
	oldPublications    int
	newOwnerSeen       bool
	newDelivered       uint64
	broadcastErr       error
	postFenceErr       error
	oldTransportClosed bool
	leaseNodeID        string
	leaseIncarnationID string
	timeline           string
}

func broadcastPublication(marker string) *stream.Publication {
	return &stream.Publication{
		Payload: []byte(marker),
		Kind:    stream.PayloadKindText,
	}
}

func runBroadcastBeforeEnqueueRace(t *testing.T, nodes *takeoverRaceNodes) broadcastRaceOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	channel := takeoverRaceNamespace + ":broadcast-before-" + uuid.NewString()
	marker := "broadcast-before-" + uuid.NewString()
	marshaler := newBlockingMarshaler()
	defer marshaler.release()
	oldTransport := newTakeoverTransport(false)
	oldClient, oldClose := connectRaceClient(t, ctx, nodes.a, oldTransport, marshaler, "", "client-old")
	defer func() { _ = oldClose() }()
	subscribeRaceClient(t, ctx, oldClient, channel)

	newTransport := newTakeoverTransport(false)
	broadcastStart := time.Now()
	broadcastDone := make(chan error, 1)
	go func() {
		_, err := nodes.a.Publish(channel, broadcastPublication(marker))
		broadcastDone <- err
	}()
	marshaler.enable()
	require.True(t, waitSignal(marshaler.started, takeoverRaceTimeout), "broadcast never reached marshal barrier")
	marshalBarrierAt := time.Now()

	takeoverStart := time.Now()
	newClient, newClose := connectRaceClientWithRecovery(t, ctx, nodes.b, newTransport, shared.JSONMarshaler{}, oldClient.SessionID(), "client-new", channel)
	defer func() { _ = newClose() }()
	lease, err := nodes.directory.GetSessionLease(ctx, oldClient.SessionID())
	require.NoError(t, err)
	require.Equal(t, nodes.b.ClusterNodeID(), lease.NodeID)
	require.Equal(t, nodes.b.ClusterIncarnationID(), lease.IncarnationID)
	takeoverDone := time.Now()

	marshaler.release()
	broadcastErr := mustWaitError(t, broadcastDone, takeoverRaceTimeout)
	broadcastDoneAt := time.Now()
	newOwnerSeen := waitTransportPublication(t, newTransport, marker, 100*time.Millisecond)
	var newDelivered uint64
	if sub, ok := nodes.b.Hub().LookupSubscriber(channel, newClient); ok {
		newDelivered = sub.DeliveredOffset
	}

	return broadcastRaceOutcome{
		oldPublications:    countTransportPublications(t, oldTransport, marker),
		newOwnerSeen:       newOwnerSeen,
		newDelivered:       newDelivered,
		broadcastErr:       broadcastErr,
		oldTransportClosed: oldTransport.isClosed(),
		leaseNodeID:        lease.NodeID,
		leaseIncarnationID: lease.IncarnationID,
		timeline: fmt.Sprintf("broadcastStart=%s marshalBarrier=%s takeoverStart=%s leaseCASAndTakeoverDone=%s broadcastDone=%s",
			broadcastStart.Format(time.RFC3339Nano), marshalBarrierAt.Format(time.RFC3339Nano), takeoverStart.Format(time.RFC3339Nano), takeoverDone.Format(time.RFC3339Nano), broadcastDoneAt.Format(time.RFC3339Nano)),
	}
}

func TestTakeoverRace_OldSessionBroadcast_BeforeEnqueue(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, nil)
	failures := 0
	for iteration := 0; iteration < takeoverRaceIterations; iteration++ {
		outcome := runBroadcastBeforeEnqueueRace(t, nodes)
		if outcome.oldPublications != 0 || !outcome.oldTransportClosed ||
			outcome.leaseNodeID != nodes.b.ClusterNodeID() || outcome.leaseIncarnationID != nodes.b.ClusterIncarnationID() {
			failures++
			if failures <= 3 {
				t.Logf("before-enqueue broadcast race failure iteration=%d outcome=%+v", iteration, outcome)
			}
		}
		if iteration == 0 {
			t.Logf("before-enqueue broadcast race outcome=%+v", outcome)
		}
	}
	if failures != 0 {
		t.Errorf("old transport received publication after fence before enqueue in %d/%d iterations", failures, takeoverRaceIterations)
	}
}

func runBroadcastInFlightWriteRace(t *testing.T, nodes *takeoverRaceNodes) broadcastRaceOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	channel := takeoverRaceNamespace + ":broadcast-write-" + uuid.NewString()
	marker := "broadcast-write-" + uuid.NewString()
	oldTransport := newTakeoverTransport(false)
	oldClient, oldClose := connectRaceClient(t, ctx, nodes.a, oldTransport, shared.JSONMarshaler{}, "", "client-old")
	defer func() { _ = oldClose() }()
	subscribeRaceClient(t, ctx, oldClient, channel)

	newTransport := newTakeoverTransport(false)
	broadcastStart := time.Now()
	broadcastDone := make(chan error, 1)
	oldTransport.enableBlocking()
	defer oldTransport.releaseWrite()
	go func() {
		_, err := nodes.a.Publish(channel, broadcastPublication(marker))
		broadcastDone <- err
	}()
	require.True(t, waitSignal(oldTransport.writeStarted, takeoverRaceTimeout), "transport write never started")
	writeStartedAt := time.Now()

	takeoverStart := time.Now()
	newClient, newClose := connectRaceClientWithRecovery(t, ctx, nodes.b, newTransport, shared.JSONMarshaler{}, oldClient.SessionID(), "client-new", channel)
	defer func() { _ = newClose() }()
	lease, err := nodes.directory.GetSessionLease(ctx, oldClient.SessionID())
	require.NoError(t, err)
	takeoverDone := time.Now()

	framesAtFence := len(oldTransport.messagesSnapshot())
	postFenceErr := oldClient.Send(ctx, &clientpb.OutboundMessage{
		Envelope: &clientpb.OutboundMessage_Pong{Pong: &clientpb.Pong{}},
	})
	require.ErrorIs(t, postFenceErr, session.ErrSessionNotAttached)
	require.Len(t, oldTransport.messagesSnapshot(), framesAtFence,
		"Fence must reject new outbound frames before they reach the old transport")

	oldTransport.releaseWrite()
	broadcastErr := mustWaitError(t, broadcastDone, takeoverRaceTimeout)
	broadcastDoneAt := time.Now()
	newOwnerSeen := waitTransportPublication(t, newTransport, marker, 100*time.Millisecond)
	var newDelivered uint64
	if sub, ok := nodes.b.Hub().LookupSubscriber(channel, newClient); ok {
		newDelivered = sub.DeliveredOffset
	}

	return broadcastRaceOutcome{
		oldPublications:    countTransportPublications(t, oldTransport, marker),
		newOwnerSeen:       newOwnerSeen,
		newDelivered:       newDelivered,
		broadcastErr:       broadcastErr,
		postFenceErr:       postFenceErr,
		oldTransportClosed: oldTransport.isClosed(),
		leaseNodeID:        lease.NodeID,
		leaseIncarnationID: lease.IncarnationID,
		timeline: fmt.Sprintf("broadcastStart=%s writeStarted=%s takeoverStart=%s leaseCASAndTakeoverDone=%s broadcastDone=%s",
			broadcastStart.Format(time.RFC3339Nano), writeStartedAt.Format(time.RFC3339Nano), takeoverStart.Format(time.RFC3339Nano), takeoverDone.Format(time.RFC3339Nano), broadcastDoneAt.Format(time.RFC3339Nano)),
	}
}

func TestTakeoverRace_OldSessionBroadcast_InFlightWrite(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, nil)
	failures := 0
	for iteration := 0; iteration < takeoverRaceIterations; iteration++ {
		outcome := runBroadcastInFlightWriteRace(t, nodes)
		// The frame was already handed to the old transport before Fence
		// blocked it, so it remains observable as a possible duplicate. The
		// safety boundary is that Fence adds no further writes, the transport
		// closes, and the new owner recovers the publication.
		if outcome.oldPublications != 1 || !outcome.newOwnerSeen ||
			outcome.postFenceErr == nil || !outcome.oldTransportClosed ||
			outcome.leaseNodeID != nodes.b.ClusterNodeID() || outcome.leaseIncarnationID != nodes.b.ClusterIncarnationID() {
			failures++
			if failures <= 3 {
				t.Logf("in-flight write broadcast race failure iteration=%d outcome=%+v", iteration, outcome)
			}
		}
		if iteration == 0 {
			t.Logf("in-flight write broadcast race outcome=%+v", outcome)
		}
	}
	if failures != 0 {
		t.Errorf("in-flight write fence boundary failed in %d/%d iterations", failures, takeoverRaceIterations)
	}
}

func runBroadcastAlreadyEnqueuedRace(t *testing.T, nodes *takeoverRaceNodes) broadcastRaceOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	channel := takeoverRaceNamespace + ":broadcast-queued-" + uuid.NewString()
	marker := "broadcast-queued-" + uuid.NewString()
	oldTransport := newTakeoverTransport(false)
	oldClient, oldClose := connectRaceClient(t, ctx, nodes.a, oldTransport, shared.JSONMarshaler{}, "", "client-old")
	defer func() { _ = oldClose() }()
	subscribeRaceClient(t, ctx, oldClient, channel)

	oldTransport.enableBlocking()
	defer oldTransport.releaseWrite()
	pingDone := make(chan error, 1)
	go func() {
		pingDone <- oldClient.HandleMessage(ctx, &clientpb.InboundMessage{
			Id:       "ping-old",
			Envelope: &clientpb.InboundMessage_Ping{Ping: &clientpb.Ping{}},
		})
	}()
	require.True(t, waitSignal(oldTransport.writeStarted, takeoverRaceTimeout), "Pong write never started")

	enqueued := make(chan struct{})
	session.SetBroadcastEnqueueHookForTest(func() { close(enqueued) })
	broadcastStart := time.Now()
	broadcastDone := make(chan error, 1)
	go func() {
		_, err := nodes.a.Publish(channel, broadcastPublication(marker))
		broadcastDone <- err
	}()
	require.True(t, waitSignal(enqueued, takeoverRaceTimeout), "publication was never enqueued")
	enqueuedAt := time.Now()
	session.SetBroadcastEnqueueHookForTest(nil)

	takeoverStart := time.Now()
	newTransport := newTakeoverTransport(false)
	newClient, newClose := connectRaceClient(t, ctx, nodes.b, newTransport, shared.JSONMarshaler{}, oldClient.SessionID(), "client-new")
	defer func() { _ = newClose() }()
	lease, err := nodes.directory.GetSessionLease(ctx, oldClient.SessionID())
	require.NoError(t, err)
	takeoverDone := time.Now()

	oldTransport.releaseWrite()
	pingErr := mustWaitError(t, pingDone, takeoverRaceTimeout)
	require.ErrorIs(t, pingErr, context.Canceled,
		"Fence must cancel the waiting operation even when the old transport later completes its write")
	broadcastErr := mustWaitError(t, broadcastDone, takeoverRaceTimeout)
	broadcastDoneAt := time.Now()
	newOwnerSeen := waitTransportPublication(t, newTransport, marker, 100*time.Millisecond)
	var newDelivered uint64
	if sub, ok := nodes.b.Hub().LookupSubscriber(channel, newClient); ok {
		newDelivered = sub.DeliveredOffset
	}

	return broadcastRaceOutcome{
		oldPublications:    countTransportPublications(t, oldTransport, marker),
		newOwnerSeen:       newOwnerSeen,
		newDelivered:       newDelivered,
		broadcastErr:       broadcastErr,
		oldTransportClosed: oldTransport.isClosed(),
		leaseNodeID:        lease.NodeID,
		leaseIncarnationID: lease.IncarnationID,
		timeline: fmt.Sprintf("broadcastStart=%s enqueueObserved=%s takeoverStart=%s leaseCASAndTakeoverDone=%s broadcastDone=%s",
			broadcastStart.Format(time.RFC3339Nano), enqueuedAt.Format(time.RFC3339Nano), takeoverStart.Format(time.RFC3339Nano), takeoverDone.Format(time.RFC3339Nano), broadcastDoneAt.Format(time.RFC3339Nano)),
	}
}

func TestTakeoverRace_OldSessionBroadcast_AlreadyEnqueued(t *testing.T) {
	nodes := newTakeoverRaceNodes(t, nil)
	failures := 0
	for iteration := 0; iteration < takeoverRaceIterations; iteration++ {
		outcome := runBroadcastAlreadyEnqueuedRace(t, nodes)
		if outcome.oldPublications != 0 || !outcome.oldTransportClosed ||
			outcome.leaseNodeID != nodes.b.ClusterNodeID() || outcome.leaseIncarnationID != nodes.b.ClusterIncarnationID() {
			failures++
			if failures <= 3 {
				t.Logf("already-enqueued broadcast race failure iteration=%d outcome=%+v", iteration, outcome)
			}
		}
		if iteration == 0 {
			t.Logf("already-enqueued broadcast race outcome=%+v", outcome)
		}
	}
	if failures != 0 {
		t.Errorf("old transport received publication after fence while queued in %d/%d iterations", failures, takeoverRaceIterations)
	}
}

func waitSignal(ch <-chan struct{}, timeout time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

func mustWaitError(t *testing.T, ch <-chan error, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(timeout):
		t.Fatal("async operation did not finish before timeout")
		return nil
	}
}

func waitTransportPublication(t *testing.T, transport *takeoverTransport, marker string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if countTransportPublications(t, transport, marker) > 0 {
			return true
		}
		select {
		case <-transport.written:
		case <-deadline:
			return false
		}
	}
}

func decodeTransportMessages(t *testing.T, transport *takeoverTransport) []*clientpb.OutboundMessage {
	t.Helper()
	messages := make([]*clientpb.OutboundMessage, 0)
	for _, data := range transport.messagesSnapshot() {
		message := new(clientpb.OutboundMessage)
		require.NoError(t, shared.JSONMarshaler{}.Unmarshal(data, message))
		messages = append(messages, message)
	}
	return messages
}

func countTransportPublications(t *testing.T, transport *takeoverTransport, marker string) int {
	t.Helper()
	count := 0
	for _, message := range decodeTransportMessages(t, transport) {
		publication := message.GetPublication()
		if publication == nil {
			continue
		}
		for _, item := range publication.Messages {
			if item != nil && item.Payload != nil && strings.Contains(item.Payload.GetText(), marker) {
				count++
			}
		}
	}
	return count
}

func transportHasPublishAck(t *testing.T, transport *takeoverTransport, id string) bool {
	t.Helper()
	for _, message := range decodeTransportMessages(t, transport) {
		if ack := message.GetPublishAck(); ack != nil && ack.Id == id {
			return true
		}
	}
	return false
}

func transportHasRPCReply(t *testing.T, transport *takeoverTransport, id string) bool {
	t.Helper()
	for _, message := range decodeTransportMessages(t, transport) {
		if reply := message.GetRpcReply(); reply != nil && reply.RequestId == id {
			return true
		}
	}
	return false
}

func transportHasRPCError(t *testing.T, transport *takeoverTransport, id string) bool {
	t.Helper()
	for _, message := range decodeTransportMessages(t, transport) {
		if message.GetError() != nil && message.Id == id {
			return true
		}
	}
	return false
}

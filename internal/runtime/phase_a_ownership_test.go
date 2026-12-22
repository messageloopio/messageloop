package runtime_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	clusterpkg "github.com/messageloopio/messageloop/internal/cluster"
	"github.com/messageloopio/messageloop/internal/runtime"
	"github.com/messageloopio/messageloop/internal/session"
	"github.com/messageloopio/messageloop/pkg/redisbroker"
	shared "github.com/messageloopio/messageloop/protocol"
)

const phaseARedisDB = 14

type phaseACommandBus struct {
	result   *clusterpkg.ClusterCommandResult
	commands []*clusterpkg.ClusterCommand
	handler  clusterpkg.ClusterCommandHandler
}

func (b *phaseACommandBus) Start(context.Context) error    { return nil }
func (b *phaseACommandBus) Shutdown(context.Context) error { return nil }
func (b *phaseACommandBus) SetHandler(handler clusterpkg.ClusterCommandHandler) {
	b.handler = handler
}
func (b *phaseACommandBus) SendCommand(_ context.Context, cmd *clusterpkg.ClusterCommand) (*clusterpkg.ClusterCommandResult, error) {
	b.commands = append(b.commands, cmd)
	if b.result != nil {
		return b.result, nil
	}
	return &clusterpkg.ClusterCommandResult{
		CommandID: cmd.CommandID,
		SessionID: cmd.SessionID,
		Status:    clusterpkg.ClusterCommandStatusSucceeded,
	}, nil
}
func (b *phaseACommandBus) BroadcastCommand(context.Context, *clusterpkg.ClusterCommand) ([]*clusterpkg.ClusterCommandResult, error) {
	return nil, nil
}

type phaseAQueryStore struct{}

func (phaseAQueryStore) Start(context.Context) error    { return nil }
func (phaseAQueryStore) Shutdown(context.Context) error { return nil }
func (phaseAQueryStore) AdjustChannelSubscriptions(context.Context, string, int64, time.Duration) error {
	return nil
}
func (phaseAQueryStore) ReplaceNodeChannels(context.Context, map[string]int64, time.Duration) error {
	return nil
}
func (phaseAQueryStore) ListChannels(context.Context) ([]clusterpkg.ClusterChannelInfo, error) {
	return nil, nil
}
func (phaseAQueryStore) ListNodeProjections(context.Context) ([]clusterpkg.ClusterNodeProjection, error) {
	return nil, nil
}
func (phaseAQueryStore) DeleteNodeProjection(context.Context, string, string) error {
	return nil
}

func newPhaseAClusterNode(t *testing.T, nodeID, incarnationID string, directory runtime.SessionDirectory, bus runtime.ClusterCommandBus) *runtime.Node {
	t.Helper()
	node := runtime.NewNode(nil)
	if bus == nil {
		bus = &phaseACommandBus{}
	}
	cluster, err := runtime.NewCluster(runtime.ClusterOptions{
		Enabled:       true,
		NodeID:        nodeID,
		IncarnationID: incarnationID,
		Backend:       "redis",
	}, runtime.ClusterDependencies{
		SessionDirectory: directory,
		CommandBus:       bus,
		QueryStore:       phaseAQueryStore{},
	})
	require.NoError(t, err)
	node.SetCluster(cluster)
	return node
}

func TestTakeoverRollbackEpochMonotonic(t *testing.T) {
	redisCfg := requireClusterRedis(t, phaseARedisDB)
	ctx := context.Background()
	directory := redisbroker.NewSessionDirectory(redisCfg)
	t.Cleanup(func() { _ = directory.Shutdown(ctx) })

	sessionID := "sess-phasea-rollback"
	original := &clusterpkg.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-b",
		IncarnationID: "inc-b",
		UserID:        "user-1",
		LeaseVersion:  7,
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	ok, err := directory.CompareAndSwapSessionLease(ctx, nil, original, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(7), original.LeaseVersion, "initial explicit version is preserved")

	snapshot := &clusterpkg.ClusterSessionSnapshot{
		SessionID:     sessionID,
		UserID:        "user-1",
		ClientID:      "client-1",
		Subscriptions: []clusterpkg.ClusterSubscriptionSnapshot{{Channel: "phasea:rollback"}},
	}
	require.NoError(t, directory.PutSessionSnapshot(ctx, snapshot, time.Hour))
	require.NoError(t, directory.PutNodeLease(ctx, &clusterpkg.ClusterNodeLease{
		NodeID:        "node-b",
		IncarnationID: "inc-b",
		StartedAt:     time.Now(),
		ExpiresAt:     time.Now().Add(time.Hour),
	}, time.Minute))

	bus := &phaseACommandBus{result: &clusterpkg.ClusterCommandResult{
		Status:       clusterpkg.ClusterCommandStatusFailed,
		ErrorCode:    "TAKEOVER_REJECTED",
		ErrorMessage: "takeover rejected",
	}}
	nodeA := newPhaseAClusterNode(t, "node-a", "inc-a", directory, bus)
	client, _, err := runtime.NewClient(ctx, nodeA, simNoopTransport{}, shared.JSONMarshaler{})
	require.NoError(t, err)

	_, resumed, err := runtime.SimResumeRemoteSession(nodeA, ctx, client, sessionID, "user-1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "takeover rejected")
	require.False(t, resumed)

	stored, err := directory.GetSessionLease(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, "node-b", stored.NodeID)
	require.Equal(t, "inc-b", stored.IncarnationID)
	require.Greater(t, stored.LeaseVersion, uint64(8), "rollback must allocate a new epoch after the claimed version")

	require.NotEmpty(t, bus.commands)
	last := bus.commands[len(bus.commands)-1]
	require.Equal(t, clusterpkg.ClusterCommandReactivateLease, last.Type)
	require.Equal(t, stored.LeaseVersion, last.LeaseVersion)
	require.Equal(t, "node-b", last.TargetNodeID)
	require.Equal(t, "inc-b", last.TargetIncarnationID)
}

func TestTakeoverUnknownFinalStateDoesNotRollback(t *testing.T) {
	redisCfg := requireClusterRedis(t, phaseARedisDB)
	ctx := context.Background()
	directory := redisbroker.NewSessionDirectory(redisCfg)
	t.Cleanup(func() { _ = directory.Shutdown(ctx) })

	sessionID := "sess-phasea-unknown"
	original := &clusterpkg.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-b",
		IncarnationID: "inc-b",
		LeaseVersion:  4,
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	ok, err := directory.CompareAndSwapSessionLease(ctx, nil, original, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, directory.PutSessionSnapshot(ctx, &clusterpkg.ClusterSessionSnapshot{SessionID: sessionID, UserID: "user-1"}, time.Hour))
	require.NoError(t, directory.PutNodeLease(ctx, &clusterpkg.ClusterNodeLease{
		NodeID: "node-b", IncarnationID: "inc-b", ExpiresAt: time.Now().Add(time.Hour),
	}, time.Minute))

	bus := &phaseACommandBus{result: &clusterpkg.ClusterCommandResult{
		Status:       clusterpkg.ClusterCommandStatusUnknownFinalState,
		ErrorCode:    "UNKNOWN_FINAL_STATE",
		ErrorMessage: "command timed out",
	}}
	nodeA := newPhaseAClusterNode(t, "node-a", "inc-a", directory, bus)
	client, _, err := runtime.NewClient(ctx, nodeA, simNoopTransport{}, shared.JSONMarshaler{})
	require.NoError(t, err)

	_, resumed, err := runtime.SimResumeRemoteSession(nodeA, ctx, client, sessionID, "user-1")
	require.ErrorIs(t, err, runtime.ErrSessionTakeoverUnknown)
	require.False(t, resumed)

	stored, err := directory.GetSessionLease(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, "node-a", stored.NodeID, "UNKNOWN must keep the new claim, not roll back")
	require.Equal(t, "inc-a", stored.IncarnationID)
	require.Greater(t, stored.LeaseVersion, original.LeaseVersion)
}

func TestDelayedTakeoverCommandAfterRollback(t *testing.T) {
	redisCfg := requireClusterRedis(t, phaseARedisDB)
	ctx := context.Background()
	directory := redisbroker.NewSessionDirectory(redisCfg)
	t.Cleanup(func() { _ = directory.Shutdown(ctx) })

	nodeA := newPhaseAClusterNode(t, "node-a", "inc-a", directory, &phaseACommandBus{})
	client, _, err := runtime.NewClient(ctx, nodeA, simNoopTransport{}, shared.JSONMarshaler{})
	require.NoError(t, err)
	client.ForceTestIDs("sess-phasea-delayed", "user-1", "client-1")
	require.NoError(t, nodeA.AddClient(client))

	original, err := directory.GetSessionLease(ctx, "sess-phasea-delayed")
	require.NoError(t, err)
	require.NotNil(t, original)
	claimed := *original
	claimed.NodeID = "node-b"
	claimed.IncarnationID = "inc-b"
	claimed.LeaseVersion = original.LeaseVersion + 1
	ok, err := directory.CompareAndSwapSessionLease(ctx, original, &claimed, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	rollback := *original
	rollback.LeaseVersion = claimed.LeaseVersion + 1
	ok, err = directory.CompareAndSwapSessionLease(ctx, &claimed, &rollback, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.Greater(t, rollback.LeaseVersion, claimed.LeaseVersion)
	require.NoError(t, client.ReactivateLease(rollback.LeaseVersion))

	handler := nodeA.ClusterCommandHandler()
	delayed := &clusterpkg.ClusterCommand{
		CommandID:           "delayed-takeover",
		Type:                clusterpkg.ClusterCommandTakeover,
		TargetNodeID:        "node-a",
		TargetIncarnationID: "inc-a",
		SessionID:           "sess-phasea-delayed",
		LeaseVersion:        original.LeaseVersion,
		Metadata: map[string]string{
			"new_node_id":        "node-b",
			"new_incarnation_id": "inc-b",
		},
	}
	result, err := handler(ctx, delayed)
	require.NoError(t, err)
	require.Equal(t, runtime.ClusterCommandStatusFailed, result.Status)
	require.Equal(t, "LEASE_VERSION_MISMATCH", result.ErrorCode)
	require.Equal(t, session.SessionAttached, client.State(), "a delayed takeover must not fence the reactivated owner")
	require.NotNil(t, nodeA.Hub().LookupSession("sess-phasea-delayed"))
}

func TestDelayedOrdinaryCommandRejectedByDirectoryEpoch(t *testing.T) {
	redisCfg := requireClusterRedis(t, phaseARedisDB)
	ctx := context.Background()
	directory := redisbroker.NewSessionDirectory(redisCfg)
	t.Cleanup(func() { _ = directory.Shutdown(ctx) })

	nodeA := newPhaseAClusterNode(t, "node-a", "inc-a", directory, &phaseACommandBus{})
	client, _, err := runtime.NewClient(ctx, nodeA, simNoopTransport{}, shared.JSONMarshaler{})
	require.NoError(t, err)
	client.ForceTestIDs("sess-phasea-ordinary-delayed", "user-1", "client-1")
	require.NoError(t, nodeA.AddClient(client))

	original, err := directory.GetSessionLease(ctx, "sess-phasea-ordinary-delayed")
	require.NoError(t, err)
	require.NotNil(t, original)
	claimed := *original
	claimed.NodeID = "node-b"
	claimed.IncarnationID = "inc-b"
	claimed.LeaseVersion = original.LeaseVersion + 1
	ok, err := directory.CompareAndSwapSessionLease(ctx, original, &claimed, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)

	result, err := nodeA.ClusterCommandHandler()(ctx, &clusterpkg.ClusterCommand{
		CommandID:           "delayed-disconnect",
		Type:                clusterpkg.ClusterCommandDisconnect,
		TargetNodeID:        "node-a",
		TargetIncarnationID: "inc-a",
		SessionID:           "sess-phasea-ordinary-delayed",
		LeaseVersion:        original.LeaseVersion,
	})
	require.NoError(t, err)
	require.Equal(t, clusterpkg.ClusterCommandStatusFailed, result.Status)
	require.Equal(t, "LEASE_VERSION_MISMATCH", result.ErrorCode)
	require.Equal(t, session.SessionAttached, client.State(),
		"a delayed ordinary command must not act on a stale local owner")

	result, err = nodeA.ClusterCommandHandler()(ctx, &clusterpkg.ClusterCommand{
		CommandID:           "unversioned-disconnect",
		Type:                clusterpkg.ClusterCommandDisconnect,
		TargetNodeID:        "node-a",
		TargetIncarnationID: "inc-a",
		SessionID:           "sess-phasea-ordinary-delayed",
	})
	require.NoError(t, err)
	require.Equal(t, clusterpkg.ClusterCommandStatusFailed, result.Status)
	require.Equal(t, "LEASE_VERSION_REQUIRED", result.ErrorCode)
	require.Equal(t, session.SessionAttached, client.State())
}

func TestLeaseExpirationReclaimEpochMonotonic(t *testing.T) {
	redisCfg := requireClusterRedis(t, phaseARedisDB)
	ctx := context.Background()
	directory := redisbroker.NewSessionDirectory(redisCfg)
	t.Cleanup(func() { _ = directory.Shutdown(ctx) })

	first := &clusterpkg.ClusterSessionLease{
		SessionID: "sess-phasea-expiry", NodeID: "node-a", IncarnationID: "inc-a",
		LeaseVersion: 1, ExpiresAt: time.Now().Add(time.Hour),
	}
	ok, err := directory.CompareAndSwapSessionLease(ctx, nil, first, 150*time.Millisecond)
	require.NoError(t, err)
	require.True(t, ok)
	require.Eventually(t, func() bool {
		lease, getErr := directory.GetSessionLease(ctx, "sess-phasea-expiry")
		return getErr == nil && lease == nil
	}, 3*time.Second, 25*time.Millisecond)

	reclaimed := &clusterpkg.ClusterSessionLease{
		SessionID: "sess-phasea-expiry", NodeID: "node-a", IncarnationID: "inc-a",
		LeaseVersion: 1, ExpiresAt: time.Now().Add(time.Hour),
	}
	ok, err = directory.CompareAndSwapSessionLease(ctx, nil, reclaimed, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	stored, err := directory.GetSessionLease(ctx, "sess-phasea-expiry")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Greater(t, stored.LeaseVersion, first.LeaseVersion,
		"expiry must not make the previous epoch reusable")
	require.Equal(t, reclaimed.LeaseVersion, stored.LeaseVersion,
		"CAS must expose the allocated epoch on the desired record")
}

func TestLeaseDeleteRecreateEpochMonotonic(t *testing.T) {
	redisCfg := requireClusterRedis(t, phaseARedisDB)
	ctx := context.Background()
	directory := redisbroker.NewSessionDirectory(redisCfg)
	t.Cleanup(func() { _ = directory.Shutdown(ctx) })

	first := &clusterpkg.ClusterSessionLease{
		SessionID: "sess-phasea-delete", NodeID: "node-a", IncarnationID: "inc-a",
		LeaseVersion: 1, ExpiresAt: time.Now().Add(time.Hour),
	}
	ok, err := directory.CompareAndSwapSessionLease(ctx, nil, first, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotZero(t, first.LeaseVersion)
	require.NoError(t, directory.DeleteSessionLease(ctx, "sess-phasea-delete"))

	recreated := &clusterpkg.ClusterSessionLease{
		SessionID: "sess-phasea-delete", NodeID: "node-b", IncarnationID: "inc-b",
		LeaseVersion: 1, ExpiresAt: time.Now().Add(time.Hour),
	}
	ok, err = directory.CompareAndSwapSessionLease(ctx, nil, recreated, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.Greater(t, recreated.LeaseVersion, first.LeaseVersion,
		"lease deletion must not reuse an issued epoch")

	require.NoError(t, directory.DeleteSessionLease(ctx, "sess-phasea-delete"))
	third := &clusterpkg.ClusterSessionLease{
		SessionID: "sess-phasea-delete", NodeID: "node-a", IncarnationID: "inc-a",
		LeaseVersion: 1, ExpiresAt: time.Now().Add(time.Hour),
	}
	ok, err = directory.CompareAndSwapSessionLease(ctx, nil, third, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.Greater(t, third.LeaseVersion, recreated.LeaseVersion)
}

func TestLeaseEpochRepeatedTransitionsMonotonic(t *testing.T) {
	redisCfg := requireClusterRedis(t, phaseARedisDB)
	ctx := context.Background()
	directory := redisbroker.NewSessionDirectory(redisCfg)
	t.Cleanup(func() { _ = directory.Shutdown(ctx) })

	sessionID := "sess-phasea-repeated-transitions"
	previousVersion := uint64(0)
	claim := func(expected *clusterpkg.ClusterSessionLease, nodeID, incarnationID string, ttl time.Duration) *clusterpkg.ClusterSessionLease {
		desired := &clusterpkg.ClusterSessionLease{
			SessionID:     sessionID,
			NodeID:        nodeID,
			IncarnationID: incarnationID,
			LeaseVersion:  1,
			ExpiresAt:     time.Now().Add(time.Hour),
		}
		ok, err := directory.CompareAndSwapSessionLease(ctx, expected, desired, ttl)
		require.NoError(t, err)
		require.True(t, ok)
		require.Greater(t, desired.LeaseVersion, previousVersion)
		previousVersion = desired.LeaseVersion
		return desired
	}

	a10 := &clusterpkg.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-a",
		IncarnationID: "inc-a",
		LeaseVersion:  10,
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	ok, err := directory.CompareAndSwapSessionLease(ctx, nil, a10, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(10), a10.LeaseVersion)
	previousVersion = a10.LeaseVersion

	b11 := claim(a10, "node-b", "inc-b", time.Minute)
	a12 := claim(b11, "node-a", "inc-a", time.Minute)
	b13 := claim(a12, "node-b", "inc-b", 150*time.Millisecond)
	require.Eventually(t, func() bool {
		lease, getErr := directory.GetSessionLease(ctx, sessionID)
		return getErr == nil && lease == nil
	}, 3*time.Second, 25*time.Millisecond)

	a14 := claim(nil, "node-a", "inc-a", time.Minute)
	require.Greater(t, a14.LeaseVersion, b13.LeaseVersion,
		"reclaim after lease expiry must allocate a fresh, strictly monotonic epoch")
	require.Greater(t, a14.LeaseVersion, a10.LeaseVersion)
}

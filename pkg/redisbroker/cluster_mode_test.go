package redisbroker

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/cluster"
	"github.com/messageloopio/messageloop/internal/config"
	"github.com/messageloopio/messageloop/internal/occupancy"
	"github.com/messageloopio/messageloop/internal/redistest"
	"github.com/messageloopio/messageloop/internal/stream"
)

func TestRedisClusterOptions_ShareOneHashTag(t *testing.T) {
	cfg := config.RedisConfig{
		Cluster: true,
		Addrs:   []string{"127.0.0.1:7000", "127.0.0.1:7001"},
	}
	opts := NewOptions(cfg)
	require.True(t, opts.Cluster)
	for _, prefix := range []string{
		opts.StreamPrefix,
		opts.PubSubPrefix,
		opts.PresencePrefix,
		opts.ClusterPrefix,
		opts.ClusterNodePrefix,
		opts.ClusterSessionLeasePrefix,
		opts.ClusterSessionSnapshotPrefix,
		opts.ClusterChannelPrefix,
		opts.ClusterCommandStreamPrefix,
		opts.ClusterCommandReplyPrefix,
		opts.ClusterCommandStatePrefix,
		opts.EpochKey,
	} {
		require.Contains(t, prefix, "{messageloop}:", "cluster key/channel prefix %q must carry the shared hash tag", prefix)
	}
	require.IsType(t, &redis.ClusterClient{}, newRedisClient(opts))

	standaloneOpts := NewOptions(config.RedisConfig{Addr: "127.0.0.1:6379"})
	require.False(t, standaloneOpts.Cluster)
	require.NotContains(t, standaloneOpts.StreamPrefix, "{")
	require.Equal(t, defaultStreamPrefix, standaloneOpts.StreamPrefix,
		"standalone mode must keep the existing un-tagged key layout")
	require.IsType(t, &redis.Client{}, newRedisClient(standaloneOpts))
}

func TestRedisCluster_FencedPublishAndTakeover(t *testing.T) {
	cfg := requireRedisCluster(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	opts := NewOptions(cfg)

	directory := NewSessionDirectory(cfg)
	t.Cleanup(func() { _ = directory.Shutdown(context.Background()) })

	sessionID := "cluster-fenced-" + uuid.NewString()
	ownerA := &cluster.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-a",
		IncarnationID: "inc-a",
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	ok, err := directory.CompareAndSwapSessionLease(ctx, nil, ownerA, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotZero(t, ownerA.LeaseVersion)

	broker := New(cfg).(*redisBroker)
	t.Cleanup(func() { _ = broker.client.Close() })
	fenced := stream.FencedBroker(broker)
	channel := "dev:cluster-fenced-" + uuid.NewString()
	streamKey := opts.StreamPrefix + channel
	seqKey := opts.StreamPrefix + "seq:" + channel

	pubsub := broker.client.Subscribe(ctx, opts.PubSubPrefix+channel)
	t.Cleanup(func() { _ = pubsub.Close() })
	_, err = pubsub.Receive(ctx)
	require.NoError(t, err)
	messages := pubsub.Channel()

	fenceA := stream.PublishFence{
		SessionID:     ownerA.SessionID,
		NodeID:        ownerA.NodeID,
		IncarnationID: ownerA.IncarnationID,
		LeaseVersion:  ownerA.LeaseVersion,
	}
	markerA := "cluster-a-" + uuid.NewString()
	offset, err := fenced.PublishFenced(ctx, channel, &stream.Publication{
		Payload: []byte(markerA),
		Kind:    stream.PayloadKindText,
	}, fenceA)
	require.NoError(t, err)
	require.NotZero(t, offset)
	waitRedisPubSubMarker(t, messages, markerA, 2*time.Second)
	require.EqualValues(t, 1, broker.client.XLen(ctx, streamKey).Val())
	seq, err := broker.client.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(1), seq)

	transientA := "cluster-transient-a-" + uuid.NewString()
	require.NoError(t, fenced.PublishTransientFenced(ctx, channel, &stream.Publication{
		Payload: []byte(transientA),
		Kind:    stream.PayloadKindText,
	}, fenceA))
	waitRedisPubSubMarker(t, messages, transientA, 2*time.Second)

	ownerB := &cluster.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-b",
		IncarnationID: "inc-b",
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	ok, err = directory.CompareAndSwapSessionLease(ctx, ownerA, ownerB, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.Greater(t, ownerB.LeaseVersion, ownerA.LeaseVersion,
		"takeover must allocate a strictly larger persistent ownership epoch")

	stale := "cluster-stale-" + uuid.NewString()
	_, err = fenced.PublishFenced(ctx, channel, &stream.Publication{
		Payload: []byte(stale),
		Kind:    stream.PayloadKindText,
	}, fenceA)
	require.ErrorIs(t, err, cluster.ErrSessionFenced)
	require.ErrorIs(t, fenced.PublishTransientFenced(ctx, channel, &stream.Publication{
		Payload: []byte(stale),
		Kind:    stream.PayloadKindText,
	}, fenceA), cluster.ErrSessionFenced)
	require.EqualValues(t, 1, broker.client.XLen(ctx, streamKey).Val(),
		"a fenced publish must not commit a stream entry")
	seq, err = broker.client.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(1), seq,
		"a fenced publish must not consume a dense sequence number")

	fenceB := stream.PublishFence{
		SessionID:     ownerB.SessionID,
		NodeID:        ownerB.NodeID,
		IncarnationID: ownerB.IncarnationID,
		LeaseVersion:  ownerB.LeaseVersion,
	}
	markerB := "cluster-b-" + uuid.NewString()
	_, err = fenced.PublishFenced(ctx, channel, &stream.Publication{
		Payload: []byte(markerB),
		Kind:    stream.PayloadKindText,
	}, fenceB)
	require.NoError(t, err)
	waitRedisPubSubMarker(t, messages, markerB, 2*time.Second)
	require.EqualValues(t, 2, broker.client.XLen(ctx, streamKey).Val())
	seq, err = broker.client.Get(ctx, seqKey).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(2), seq)
}

func TestRedisCluster_StateCASAndMonotonicEpoch(t *testing.T) {
	cfg := requireRedisCluster(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	directory := NewSessionDirectory(cfg)
	t.Cleanup(func() { _ = directory.Shutdown(context.Background()) })
	stateSwapper, ok := directory.(cluster.SessionStateCompareAndSwapper)
	require.True(t, ok)

	sessionID := "cluster-state-" + uuid.NewString()
	lease := &cluster.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-state",
		IncarnationID: "inc-state",
		UserID:        "user-state",
		Namespace:     "dev",
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	snapshot := &cluster.ClusterSessionSnapshot{
		SessionID: sessionID,
		UserID:    "user-state",
		Namespace: "dev",
		UpdatedAt: time.Now(),
		ChannelOffsets: map[string]uint64{
			"dev:cluster-state": 42,
		},
	}
	ok, err := stateSwapper.CompareAndSwapSessionState(ctx, nil, lease, snapshot, time.Minute, time.Hour)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotZero(t, lease.LeaseVersion)

	storedLease, err := directory.GetSessionLease(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, storedLease)
	require.Equal(t, lease.LeaseVersion, storedLease.LeaseVersion)
	storedSnapshot, err := directory.GetSessionSnapshot(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, storedSnapshot)
	require.Equal(t, snapshot.ChannelOffsets, storedSnapshot.ChannelOffsets)

	lister, ok := directory.(cluster.ClusterSessionLeaseLister)
	require.True(t, ok)
	leases, err := lister.ListSessionLeases(ctx)
	require.NoError(t, err)
	found := false
	for _, candidate := range leases {
		if candidate.SessionID == sessionID {
			found = true
			break
		}
	}
	require.True(t, found, "cluster-wide lease scan must find the session on its slot master")

	require.NoError(t, directory.DeleteSessionLease(ctx, sessionID))
	recreated := &cluster.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-state",
		IncarnationID: "inc-state",
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	ok, err = directory.CompareAndSwapSessionLease(ctx, nil, recreated, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.Greater(t, recreated.LeaseVersion, lease.LeaseVersion,
		"deleting a lease must not reuse its persistent epoch")
}

func TestRedisCluster_PresenceAndUserIndex(t *testing.T) {
	cfg := requireRedisCluster(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	presence := NewPresenceStore(cfg).(*redisPresenceStore)
	t.Cleanup(func() { _ = presence.client.Close() })
	channel := "dev:cluster-presence-" + uuid.NewString()
	require.NoError(t, presence.Add(ctx, channel, &occupancy.PresenceInfo{ClientID: "c1", UserID: "u1"}))
	require.NoError(t, presence.Add(ctx, channel, &occupancy.PresenceInfo{ClientID: "c2", UserID: "u2"}))
	got, err := presence.Get(ctx, channel)
	require.NoError(t, err)
	require.Contains(t, got, "c1")
	require.Contains(t, got, "c2")
	require.NoError(t, presence.Remove(ctx, channel, "c1"))
	got, err = presence.Get(ctx, channel)
	require.NoError(t, err)
	require.NotContains(t, got, "c1")
	require.Contains(t, got, "c2")

	directory := NewSessionDirectory(cfg)
	t.Cleanup(func() { _ = directory.Shutdown(context.Background()) })
	namespace := "dev"
	userID := "cluster-user-" + uuid.NewString()
	sessionID := "cluster-user-session-a-" + uuid.NewString()
	sessionID2 := "cluster-user-session-b-" + uuid.NewString()
	require.NoError(t, directory.AddUserSession(ctx, namespace, userID, sessionID, time.Minute))
	require.NoError(t, directory.AddUserSession(ctx, namespace, userID, sessionID2, time.Minute))
	sessions, err := directory.ListUserSessions(ctx, namespace, userID)
	require.NoError(t, err)
	require.Contains(t, sessions, sessionID)
	require.Contains(t, sessions, sessionID2)
	require.NoError(t, directory.RemoveUserSession(ctx, namespace, userID, sessionID))
	sessions, err = directory.ListUserSessions(ctx, namespace, userID)
	require.NoError(t, err)
	require.NotContains(t, sessions, sessionID)
	require.Contains(t, sessions, sessionID2)
}

func TestRedisCluster_BrokerStartLiveDelivery(t *testing.T) {
	cfg := requireRedisCluster(t)
	ctx, cancel := context.WithCancel(context.Background())

	broker := New(cfg).(*redisBroker)
	received := make(chan *stream.Publication, 4)
	started := make(chan error, 1)
	go func() {
		started <- broker.Start(ctx, func(_ string, pub *stream.Publication) error {
			received <- pub
			return nil
		})
	}()
	defer func() {
		cancel()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
		}
	}()
	select {
	case <-broker.Ready():
	case err := <-started:
		require.FailNow(t, "redis cluster broker failed to start", "%v", err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for redis cluster broker readiness")
	}

	channel := "dev:cluster-live-" + uuid.NewString()
	require.NoError(t, broker.Subscribe(channel))
	marker := "cluster-live-" + uuid.NewString()
	offset, err := broker.Publish(channel, &stream.Publication{
		Payload: []byte(marker),
		Kind:    stream.PayloadKindText,
	})
	require.NoError(t, err)
	require.NotZero(t, offset)

	select {
	case pub := <-received:
		require.Equal(t, channel, pub.Channel)
		require.Equal(t, []byte(marker), pub.Payload)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for live publication on redis cluster")
	}
}

func TestRedisCluster_CommandBusAndControlPlaneScans(t *testing.T) {
	cfg := requireRedisCluster(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	receiverNode := "cluster-it-recv-" + suffix
	receiverInc := "cluster-it-inc-a-" + suffix
	senderNode := "cluster-it-send-" + suffix
	senderInc := "cluster-it-inc-b-" + suffix
	receiver := newTestClusterCommandBus(t, cfg, receiverNode, receiverInc)
	sender := newTestClusterCommandBus(t, cfg, senderNode, senderInc)
	receiver.SetHandler(func(context.Context, *cluster.ClusterCommand) (*cluster.ClusterCommandResult, error) {
		return &cluster.ClusterCommandResult{Status: cluster.ClusterCommandStatusSucceeded}, nil
	})
	receiver.start(t, ctx)

	commandID := "cluster-command-" + suffix
	result, err := sender.SendCommand(ctx, testClusterCommand(commandID, receiverNode, receiverInc))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, cluster.ClusterCommandStatusSucceeded, result.Status)

	store := NewClusterQueryStore(cfg, receiverNode, receiverInc).(*redisClusterQueryStore)
	t.Cleanup(func() { _ = store.client.Close() })
	channel := "dev:cluster-projection-" + suffix
	require.NoError(t, store.ReplaceNodeChannels(ctx, map[string]int64{channel: 3}, time.Minute))

	channels, err := store.ListChannels(ctx)
	require.NoError(t, err)
	require.Contains(t, channels, cluster.ClusterChannelInfo{Name: channel, Subscribers: 3})

	projections, err := store.ListNodeProjections(ctx)
	require.NoError(t, err)
	require.Contains(t, projections, cluster.ClusterNodeProjection{NodeID: receiverNode, IncarnationID: receiverInc})

	directory := NewSessionDirectory(cfg)
	t.Cleanup(func() { _ = directory.Shutdown(context.Background()) })
	nodeLister, ok := directory.(cluster.ClusterNodeLeaseLister)
	require.True(t, ok)
	nodeLeases, err := nodeLister.ListNodeLeases(ctx)
	require.NoError(t, err)
	foundNodeLease := false
	for _, lease := range nodeLeases {
		if lease.NodeID == receiverNode && lease.IncarnationID == receiverInc {
			foundNodeLease = true
			break
		}
	}
	require.True(t, foundNodeLease, "cluster-wide node lease scan must find the lease")
}

func requireRedisCluster(t *testing.T) config.RedisConfig {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(redistest.ClusterAddrsEnv))
	if raw == "" {
		t.Skipf("Redis Cluster integration test skipped: set %s to a comma-separated seed list", redistest.ClusterAddrsEnv)
	}
	addrs := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			addrs = append(addrs, trimmed)
		}
	}
	require.NotEmpty(t, addrs, "%s must contain at least one seed address", redistest.ClusterAddrsEnv)

	cfg := config.RedisConfig{
		Cluster:           true,
		Addrs:             addrs,
		Password:          firstNonEmpty(os.Getenv("MESSAGELOOP_TEST_REDIS_PASSWORD"), os.Getenv("REDIS_PASSWORD")),
		StreamApproximate: true,
		DialTimeout:       "2s",
		ReadTimeout:       "2s",
		WriteTimeout:      "2s",
	}
	client, ok := newRedisClient(NewOptions(cfg)).(*redis.ClusterClient)
	require.True(t, ok, "cluster configuration must build a *redis.ClusterClient")
	t.Cleanup(func() { _ = client.Close() })

	pingCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		redistest.SkipOrFatal(t, "Redis Cluster integration tests", err)
	}
	return cfg
}

package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lynxland/lynx/contrib/registry"
	"github.com/lynxland/x/log"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"github.com/messageloopio/messageloop/internal/config"
	"github.com/messageloopio/messageloop/internal/occupancy"
	"github.com/messageloopio/messageloop/internal/proxy"
	"github.com/messageloopio/messageloop/internal/session"
	"github.com/messageloopio/messageloop/internal/stream"
	"github.com/messageloopio/messageloop/pkg/topics"
	"github.com/messageloopio/messageloop/protocol"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

type Node struct {
	hub              *Hub
	broker           Broker
	presence         PresenceStore
	cluster          *Cluster
	subLocks         [numSubLocks]sync.Mutex
	proxy            *proxy.Router
	heartbeatManager *HeartbeatManager
	rpcTimeout       time.Duration
	limits           config.Limits
	metrics          *Metrics
	surveys          map[string]*Survey
	surveyMu         sync.RWMutex
	// batcher merges high-occupancy channels' publications into one frame
	// per flush window (server.broadcast). nil = disabled: the broker
	// handler calls the hub fan-out directly, byte-identical to the
	// pre-batching path.
	batcher *publicationBatcher
	// authorizer is the single authorization evaluator; it is never nil
	// (PR-KA-A4). It replaced the ACL engine and the channel policy engine.
	authorizer *Authorizer
	// apiCaps carries the configured Server API capability bits: nil
	// server.api.capabilities → DefaultCapabilityCeiling; an explicit
	// empty list → zero.
	apiCaps     Capability
	requireAuth bool
	// serverNamespace is the static server.namespace fallback for sessions
	// whose auth proxy returns none (config.Server.Namespace).
	serverNamespace string
	healthCheck     func(context.Context) error
	// occupancy tracking (B2): lastApplied records the highest applied gen
	// per (channel, session) so late/replayed occupancy events are dropped;
	// occGens is the in-process per-channel gen fallback for presence
	// adapters without a gen source.
	occMu       sync.Mutex
	lastApplied map[string]map[string]uint64 // ch -> session -> last applied gen
	occGens     map[string]uint64            // ch -> fallback gen counter

	// gapSlots bounds concurrent gap-notice fan-outs. The notices run off the
	// broker's catch-up goroutine, so a burst of gapped channels must not put
	// unbounded concurrent writers on the network. Lazily initialised in
	// onGap so a zero-value Node stays usable (tests build them directly).
	gapSlots     chan struct{}
	gapSlotsOnce sync.Once
}

const (
	numSubLocks = 16384
	// clusterStepTimeout bounds each cluster-side step (session/channel
	// state sync) inside the subscription saga. Short by design: the state
	// sync is an optimization for cross-node resume/query, and a slow
	// cluster must not block client unsubscribe for 10s per channel.
	clusterStepTimeout = 2 * time.Second
)

// surveySendTimeout bounds each local survey request send; a subscriber
// whose transport blocks writes is recorded as a failed response instead of
// hanging the whole survey. Variable for testability.
var surveySendTimeout = 10 * time.Second

// maxActiveSurveys caps the survey registry size as a defense against
// unbounded growth (e.g. many slow surveys). Under normal operation the
// per-send and per-wait timeouts keep the registry small. Variable for
// testability.
var maxActiveSurveys = 1000

func NewNode(cfg *config.Server) *Node {
	var limits config.Limits
	if cfg != nil {
		limits = cfg.Limits
	}

	node := &Node{
		hub:         session.NewHub(0, limits.MaxConnectionsPerUser),
		rpcTimeout:  proxy.DefaultRPCTimeout,
		limits:      limits,
		surveys:     make(map[string]*Survey),
		presence:    NewMemoryPresenceStore(),
		requireAuth: cfg != nil && cfg.RequireAuth,
	}
	if cfg != nil {
		node.serverNamespace = cfg.Namespace
	}

	if cfg != nil && cfg.RPCTimeout != "" {
		rpcTimeout, err := time.ParseDuration(cfg.RPCTimeout)
		if err != nil {
			rpcTimeout = proxy.DefaultRPCTimeout
		}
		node.rpcTimeout = rpcTimeout
	}

	// Idle timeout detection is always on: an unconfigured heartbeat falls
	// back to DefaultHeartbeatIdleTimeout (300s) so idle connections cannot
	// linger forever when the operator forgets to configure it. Server pings
	// stay off unless ping_interval is configured (default "0s").
	idleTimeout := DefaultHeartbeatIdleTimeout
	pingInterval := time.Duration(0)
	pingTimeout := time.Duration(0)
	if cfg != nil {
		if cfg.Heartbeat.IdleTimeout != "" {
			parsed, err := time.ParseDuration(cfg.Heartbeat.IdleTimeout)
			if err != nil {
				parsed = DefaultHeartbeatIdleTimeout
			}
			idleTimeout = parsed
		}
		if cfg.Heartbeat.PingInterval != "" {
			if parsed, err := time.ParseDuration(cfg.Heartbeat.PingInterval); err == nil {
				pingInterval = parsed
			}
		}
		if cfg.Heartbeat.PingTimeout != "" {
			if parsed, err := time.ParseDuration(cfg.Heartbeat.PingTimeout); err == nil {
				pingTimeout = parsed
			}
		}
	}
	// An empty ping_timeout falls back to ping_interval so that enabling
	// server pings works without spelling out the timeout (config.Validate
	// documents this; NewNode fills the default).
	if pingInterval > 0 && pingTimeout <= 0 {
		pingTimeout = pingInterval
	}
	node.heartbeatManager = NewHeartbeatManager(HeartbeatConfig{
		IdleTimeout:  idleTimeout,
		PingInterval: pingInterval,
		PingTimeout:  pingTimeout,
	})

	node.broker = NewMemoryBroker(MemoryBrokerOptions{})

	// Broadcast batching (server.broadcast). A nil block keeps the batcher
	// nil: the broker handler stays the direct hub call. Resolve failures
	// cannot normally happen (config.Validate rejects invalid values before
	// startup), but NewNode must not fail the server over one — warn and
	// stay disabled, matching the authorizer fallback discipline.
	if cfg != nil && cfg.Broadcast != nil {
		if settings, err := cfg.Broadcast.Resolve(); err != nil {
			log.WarnContext(context.Background(), "broadcast batching disabled: invalid configuration", "error", err)
		} else {
			node.batcher = newPublicationBatcher(node, settings)
		}
	}

	// The single authorization table. An empty server.authorizer (or a nil
	// cfg) compiles to the pre-policy defaults (history on, presence on,
	// survey off, subscribe/publish open), so an unconfigured server behaves
	// exactly as before. Invalid rule patterns are rejected by
	// config.Validate; an Authorizer build failure must not take the server
	// down, so fall back to the empty table.
	var authzCfg config.AuthorizerConfig
	if cfg != nil {
		authzCfg = cfg.Authorizer
	}
	authorizer, err := NewAuthorizer(authzCfg)
	if err != nil {
		log.WarnContext(context.Background(), "authorizer build failed, falling back to defaults", "error", err)
		authorizer, err = NewAuthorizer(config.AuthorizerConfig{})
		if err != nil {
			// The empty table compiles the built-in defaults and cannot
			// fail in a consistent build; if it does, fail startup here
			// instead of nil-panicking on the first Decide call.
			panic(fmt.Errorf("build default authorizer: %w", err))
		}
	}
	node.authorizer = authorizer

	// Server API capability bits: omitted capabilities → every closed bit
	// except pattern.global; an explicit empty list → zero bits (locked
	// Server API data plane). Unknown names are rejected by config.Validate
	// and skipped here.
	node.apiCaps = DefaultCapabilityCeiling
	if cfg != nil && cfg.API.Capabilities != nil {
		node.apiCaps = ParseCapabilityNames(cfg.API.Capabilities)
	}

	return node
}

// Run starts the broker in the background, bound to ctx.
// Waits until the broker's handler is registered before returning.
func (n *Node) Run(ctx context.Context) error {
	if n.cluster != nil {
		// Review 2026-09-14 #8: the node lease renewer is assembled in cmd
		// wiring without a metrics handle; inject it here by optional
		// interface (the same SetMetrics pattern the command bus uses), so
		// renewal failures are counted from the first control-plane beat on.
		if leaseManager, ok := n.cluster.deps.NodeLeaseManager.(interface{ SetMetrics(*Metrics) }); ok {
			leaseManager.SetMetrics(n.metrics)
		}
		if err := n.cluster.Start(ctx); err != nil {
			return fmt.Errorf("start cluster: %w", err)
		}
	}

	// The presence store's TTL-evaporation prune point (Redis only) feeds the
	// occupancy emit path: every ghost member pruned by an existing Get
	// synthesizes a leave with a fresh generation (B2 §5.3).
	if reporter, ok := n.presence.(SyntheticLeaveReporter); ok {
		reporter.SetSyntheticLeaveHook(func(ctx context.Context, ch, clientID string) {
			n.onSyntheticLeave(ctx, ch, clientID)
		})
	}

	// Broker failures are funneled through an error channel instead of a
	// panic: a broker that fails to start (e.g. Redis unreachable) must
	// surface as a Run error so the caller (lynx) can react, rather than
	// crashing the process after Run has returned (P1-A6).
	startErr := make(chan error, 1)
	go func() {
		if err := n.broker.SetOccupancyHandler(n.onOccupancy); err != nil {
			log.ErrorContext(ctx, "failed to register occupancy handler", err)
			startErr <- err
			return
		}
		// C6: catch-up gap notifications fan out to local subscribers via the
		// same second-pipe pattern as occupancy (the broker knows no sessions).
		n.broker.SetGapHandler(n.onGap)
		deliver := func(ch string, pub *Publication) error {
			return n.hub.BroadcastPublication(ch, pub)
		}
		if n.batcher != nil {
			deliver = n.batcher.Deliver
		}
		if err := n.broker.Start(ctx, deliver); err != nil {
			log.ErrorContext(ctx, "broker stopped with error", err)
			startErr <- err
		}
	}()
	type readyBroker interface{ Ready() <-chan struct{} }
	if r, ok := n.broker.(readyBroker); ok {
		select {
		case <-r.Ready():
		case err := <-startErr:
			return err
		case <-ctx.Done():
		}
	}
	return nil
}

// Shutdown gracefully drains all client connections and cleans up resources.
func (n *Node) Shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultShutdownTimeout)
	defer cancel()

	// Flush and stop the batching layer before draining clients, so buffered
	// publications reach their subscribers instead of racing the disconnect.
	if n.batcher != nil {
		if abandoned := n.batcher.Close(); abandoned > 0 {
			log.WarnContext(ctx, "shutdown: abandoned buffered broadcasts with an in-flight fan-out",
				"channels", abandoned)
		}
	}

	// Signal the disconnect code to indicate server-initiated shutdown.
	done := make(chan struct{})
	go func() {
		n.hub.DrainAll(DisconnectForceNoReconnect)
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		log.WarnContext(ctx, "shutdown: timed out draining client connections")
	}

	if n.cluster != nil {
		// The control plane gets its own budget: reusing the drain ctx would
		// hand it an already-expired deadline exactly when the drain timed
		// out, turning an orderly shutdown into "cancel everything at once".
		// A skipped cluster shutdown leaves the node lease to expire by TTL,
		// so peers keep routing to a node that is gone.
		clusterCtx, clusterCancel := context.WithTimeout(context.Background(), DefaultShutdownTimeout)
		defer clusterCancel()
		if err := n.cluster.Shutdown(clusterCtx); err != nil {
			log.WarnContext(clusterCtx, "cluster shutdown error", "error", err)
		}
	}

	// Release the proxy backends (gRPC/HTTP conns) on shutdown (P1-14): the
	// design docs promise the Router.Close chain runs, but nothing called it,
	// so backend connections were torn down only by process exit.
	if n.proxy != nil {
		if err := n.proxy.Close(); err != nil {
			log.WarnContext(ctx, "proxy router close error", "error", err)
		}
	}
}

// SetCluster sets the cluster control-plane coordinator for this node.
func (n *Node) SetCluster(runtime *Cluster) {
	n.cluster = runtime
}

// SetHealthCheck registers a connectivity probe (e.g. a Redis ping) invoked
// by the health endpoint when cluster mode is enabled. Passing nil disables
// the probe.
func (n *Node) SetHealthCheck(fn func(context.Context) error) {
	n.healthCheck = fn
}

// Cluster returns the configured cluster control-plane coordinator.
func (n *Node) Cluster() *Cluster {
	return n.cluster
}

func (n *Node) SetBroker(broker Broker) {
	n.broker = broker
}

func (n *Node) Broker() Broker {
	return n.broker
}

func (n *Node) SetPresenceStore(ps PresenceStore) {
	n.presence = ps
}

// Presence returns all clients currently present in ch.
func (n *Node) Presence(ctx context.Context, ch string) (map[string]*PresenceInfo, error) {
	return n.presence.Get(ctx, ch)
}

// SetPresenceForSession records presence for one subscribed session.
// ClientID is the session ID in v1.0; SessionID carries the same value
// formally, and ConnectClientID is the Connect.client_id.
func (n *Node) SetPresenceForSession(ctx context.Context, ch string, c *Client) error {
	if c == nil {
		return nil
	}
	return n.presence.Add(ctx, ch, &PresenceInfo{
		ClientID:        c.SessionID(),
		SessionID:       c.SessionID(),
		ConnectClientID: c.ClientID(),
		UserID:          c.UserID(),
		ConnectedAt:     c.ConnectedAt().UnixMilli(),
	})
}

// ClearPresenceForSession removes presence for one subscribed session.
func (n *Node) ClearPresenceForSession(ctx context.Context, ch string, c *Client) error {
	if c == nil {
		return nil
	}
	return n.presence.Remove(ctx, ch, c.SessionID())
}

func (n *Node) subLock(ch string) *sync.Mutex {
	return &n.subLocks[index(ch, numSubLocks)]
}

func (n *Node) Hub() *Hub {
	return n.hub
}

// SetMetrics sets the Prometheus metrics collector for the node.
func (n *Node) SetMetrics(m *Metrics) {
	n.metrics = m
}

// ChannelPolicy returns the effective channel policy for ch, resolved by the
// Authorizer's Effects (server.authorizer table overlay, PR-KA-A4 §5.5).
func (n *Node) ChannelPolicy(ch string) ChannelPolicy {
	return n.authorizer.Effects(ch)
}

// userPrincipal builds the principal for an authenticated client user.
func (n *Node) userPrincipal(userID string) Principal {
	return Principal{Kind: PrincipalUser, UserID: userID}
}

// superadminPrincipal builds the principal for the server-side admin API
// (UserID "admin", matching allow lists like today's superadminPrincipal).
func (n *Node) apiPrincipal() Principal {
	return Principal{Kind: PrincipalServer, UserID: superadminPrincipal, Caps: n.apiCaps}
}

// APIPrincipal returns the node's built-in superadmin principal (UserID
// "admin", capability bits from server.api.capabilities). Production call
// sites carry the per-request identity from the auth context since S4 of the
// API key design (§2.4); this remains the constructor for tests that need the
// static superadmin identity (e.g. cluster Redis integration tests driving
// admin handlers from the external test package).
func (n *Node) APIPrincipal() Principal {
	return n.apiPrincipal()
}

// APIDecide evaluates one action for the caller-supplied principal p (used
// by the gRPC admin API: Recover / Presence / Survey gates). Design §2.4:
// the principal travels with the call instead of being built here, so the
// decision follows whatever identity the caller carries.
func (n *Node) APIDecide(p Principal, action Action, channel string) Decision {
	return n.authorizer.Decide(p, action, channel)
}

// APISessionNamespace resolves the namespace of the session identified by
// sessionID for the admin API (design §2.4). The local hub is consulted
// first; on a miss with the cluster enabled, the cluster session directory
// is queried. The boolean reports whether the session was found *with a
// resolved namespace*: a session whose namespace is still empty (never
// resolved) reports ("", false), so scoped identities cannot observe it
// (fail-closed). Callers holding the ["*"] identity may treat the boolean as
// pure existence. Directory lookup errors are surfaced as not-found: the
// result only feeds visibility decisions, never writes.
func (n *Node) APISessionNamespace(ctx context.Context, sessionID string) (string, bool) {
	if sessionID == "" {
		return "", false
	}
	if client := n.hub.LookupSession(sessionID); client != nil {
		ns := client.Namespace()
		return ns, ns != ""
	}
	if !n.ClusterEnabled() {
		return "", false
	}
	lease, err := n.clusterSessionDirectory().GetSessionLease(ctx, sessionID)
	if err != nil {
		log.WarnContext(ctx, "admin session namespace lookup failed", "session", sessionID, "error", err)
		return "", false
	}
	if lease == nil || lease.Namespace == "" {
		return "", false
	}
	return lease.Namespace, true
}

// APICapabilities returns the configured admin capability bits.
func (n *Node) APICapabilities() Capability {
	return n.apiCaps
}

// ReplaceRules swaps the authorizer rule table, then revokes every local
// subscription whose pattern is no longer allowed (PR-KA-A4 §8.4). Revoked
// patterns are removed whole — never split into exact channels.
func (n *Node) ReplaceRules(cfg config.AuthorizerConfig) error {
	if err := n.authorizer.ReplaceRules(cfg); err != nil {
		return err
	}
	sessions := n.hub.Sessions()
	for _, client := range sessions {
		channels := client.SubscribedChannels()
		userID := client.UserID()
		p := Principal{Kind: PrincipalUser, UserID: userID}
		for _, ch := range n.authorizer.PatternsToRevoke(p, channels) {
			if err := n.RemoveSubscription(ch, client); err != nil {
				log.WarnContext(context.Background(), "failed to revoke subscription after rule replacement",
					"channel", ch, "session", client.SessionID(), "error", err)
			}
		}
	}
	return nil
}

// AddClient adds a client session to the node's hub.
// Returns an error (DisconnectConnectionLimit) if the per-user connection limit is exceeded.
func (n *Node) AddClient(c *Client) error {
	if err := n.hub.Add(c); err != nil {
		return err
	}
	if err := n.syncClusterSessionState(context.Background(), c); err != nil {
		n.hub.RemoveSession(c.SessionID())
		return fmt.Errorf("sync cluster session: %w", err)
	}
	if n.metrics != nil {
		n.metrics.ConnectionsTotal.WithLabelValues(c.TransportLabel()).Inc()
	}
	return nil
}

// AddSubscription adds a subscription for a client to a channel.
func (n *Node) AddSubscription(ctx context.Context, ch string, sub Subscriber) error {
	mu := n.subLock(ch)
	mu.Lock()
	defer mu.Unlock()

	if _, exists := n.hub.LookupSubscriber(ch, sub.Session); exists {
		return nil
	}

	var first bool

	// Each step captures the state needed to commit and undo itself.
	err := runSubSaga([]subSagaStep{
		{
			name: "hub.addSub",
			commit: func() (err error) {
				first, err = n.hub.AddSub(ch, sub)
				return err
			},
			rollback: func() {
				_, _ = n.hub.RemoveSub(ch, sub.Session)
			},
		},
		{
			name: "track.client",
			commit: func() error {
				// Reject subscriptions on a closing/closed client: close()
				// snapshots subscribedChannels under this same lock, so a
				// subscribe admitted here after the snapshot would never be
				// cleaned up and would leak in the hub (P1-A3).
				if sub.Session.TrackChannel(ch) {
					return fmt.Errorf("client is closed")
				}
				return nil
			},
			rollback: func() {
				sub.Session.UntrackChannel(ch)
			},
		},
		{
			name: "broker.Subscribe",
			commit: func() error {
				if !first {
					return nil
				}
				if err := n.broker.Subscribe(ch); err != nil {
					return err
				}
				if n.metrics != nil {
					n.metrics.ActiveChannels.Inc()
				}
				return nil
			},
			rollback: func() {
				if !first {
					return
				}
				_ = n.broker.Unsubscribe(ch)
				if n.metrics != nil {
					n.metrics.ActiveChannels.Dec()
				}
			},
		},
		{
			name: "cluster.session",
			commit: func() error {
				// The same step budget the Remove path uses (P1-5): the caller
				// ctx rides the read loop with no deadline, so without the
				// wrapper a Redis stall pins this channel's subLock (and the
				// connection's read loop) for the go-redis command timeouts
				// instead of the 2s the rest of the saga is budgeted for.
				sctx, cancel := context.WithTimeout(ctx, clusterStepTimeout)
				defer cancel()
				return n.syncClusterSessionState(sctx, sub.Session)
			},
			rollback: func() {
				rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = n.syncClusterSessionState(rctx, sub.Session)
			},
		},
		{
			name: "cluster.channel",
			commit: func() error {
				cctx, cancel := context.WithTimeout(ctx, clusterStepTimeout)
				defer cancel()
				return n.adjustClusterChannelSubscriptions(cctx, ch, 1)
			},
			rollback: func() {
				rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = n.adjustClusterChannelSubscriptions(rctx, ch, -1)
			},
		},
	})
	if err != nil {
		return err
	}

	if n.metrics != nil {
		n.metrics.SubscriptionsTotal.Inc()
	}
	return nil
}

// RemoveSubscription removes a subscription for a client from a channel.
func (n *Node) RemoveSubscription(ch string, c *Client) error {
	mu := n.subLock(ch)
	mu.Lock()
	defer mu.Unlock()

	subscriber, exists := n.hub.LookupSubscriber(ch, c)
	if !exists {
		return nil
	}
	var last, removed bool

	err := runSubSaga([]subSagaStep{
		{
			name: "hub.removeSub",
			commit: func() (err error) {
				last, removed = n.hub.RemoveSub(ch, c)
				if !removed {
					return fmt.Errorf("subscription not found for channel %s", ch)
				}
				return nil
			},
			rollback: func() {
				_, _ = n.hub.AddSub(ch, subscriber)
			},
		},
		{
			name: "untrack.client",
			commit: func() error {
				c.UntrackChannel(ch)
				return nil
			},
			rollback: func() {
				c.ForceTrackChannel(ch)
			},
		},
		{
			name: "broker.Unsubscribe",
			commit: func() error {
				if !last {
					return nil
				}
				if err := n.broker.Unsubscribe(ch); err != nil {
					return err
				}
				if n.metrics != nil {
					n.metrics.ActiveChannels.Dec()
				}
				return nil
			},
			rollback: func() {
				if !last {
					return
				}
				_ = n.broker.Subscribe(ch)
				if n.metrics != nil {
					n.metrics.ActiveChannels.Inc()
				}
			},
		},
		{
			name: "cluster.session",
			commit: func() error {
				rctx, cancel := context.WithTimeout(context.Background(), clusterStepTimeout)
				defer cancel()
				return n.syncClusterSessionState(rctx, c)
			},
			rollback: func() {
				rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = n.syncClusterSessionState(rctx, c)
			},
		},
		{
			name: "cluster.channel",
			commit: func() error {
				rctx, cancel := context.WithTimeout(context.Background(), clusterStepTimeout)
				defer cancel()
				return n.adjustClusterChannelSubscriptions(rctx, ch, -1)
			},
			rollback: func() {
				rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = n.adjustClusterChannelSubscriptions(rctx, ch, 1)
			},
		},
	})
	if err != nil {
		return err
	}

	if n.metrics != nil {
		n.metrics.SubscriptionsTotal.Dec()
	}
	return nil
}

// Channels returns active channels from either the local hub or the shared query store.
func (n *Node) Channels(ctx context.Context) ([]ChannelInfo, error) {
	if !n.ClusterEnabled() {
		return n.hub.GetActiveChannels(), nil
	}

	channels, err := n.clusterQueryStore().ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]ChannelInfo, 0, len(channels))
	for _, ch := range channels {
		result = append(result, ChannelInfo{
			Name:        ch.Name,
			Subscribers: int(ch.Subscribers),
		})
	}
	return result, nil
}

// Publish sends payload to ch via the broker.
// Returns the offset assigned to the publication by the broker (0 if history is disabled).
func (n *Node) Publish(ch string, pub *Publication) (uint64, error) {
	return n.publishWithFence(context.Background(), ch, pub, nil)
}

func (n *Node) publishForSession(ctx context.Context, sessionID string, leaseVersion uint64, ch string, pub *Publication) (uint64, error) {
	fence := n.publishFence(sessionID, leaseVersion)
	return n.publishWithFence(ctx, ch, pub, fence)
}

func (n *Node) publishFence(sessionID string, leaseVersion uint64) *stream.PublishFence {
	if !n.ClusterEnabled() || n.cluster == nil || n.cluster.Backend() != "redis" {
		return nil
	}
	return &stream.PublishFence{
		SessionID:     sessionID,
		NodeID:        n.ClusterNodeID(),
		IncarnationID: n.ClusterIncarnationID(),
		LeaseVersion:  leaseVersion,
	}
}

func (n *Node) publishWithFence(ctx context.Context, ch string, pub *Publication, fence *stream.PublishFence) (uint64, error) {
	if n.metrics != nil {
		timer := prometheus.NewTimer(n.metrics.PublishDuration)
		defer timer.ObserveDuration()
	}
	pol := n.ChannelPolicy(ch)
	if pol.TransientOnly || !pol.History {
		// History is disabled for this channel: callers must use
		// PublishTransient (the client path does this transparently).
		return 0, ErrHistoryDisabled
	}
	// Per-policy history sizing: a caller-specified value wins, otherwise
	// the policy cap (0 on both sides means the broker global default).
	if pub.HistorySize == 0 && pol.HistorySize > 0 {
		pub.HistorySize = pol.HistorySize
	}
	if pub.HistoryTTL == 0 && pol.HistoryTTL > 0 {
		pub.HistoryTTL = pol.HistoryTTL
	}
	var offset uint64
	var err error
	if fence == nil {
		offset, err = n.broker.Publish(ch, pub)
	} else {
		fenced, ok := n.broker.(stream.FencedBroker)
		if !ok {
			return 0, stream.ErrFencedPublishUnsupported
		}
		offset, err = fenced.PublishFenced(ctx, ch, pub, *fence)
	}
	if err == nil && n.metrics != nil {
		n.metrics.MessagesPublished.Inc()
	}
	return offset, err
}

// PublishTransient delivers payload to ch in real time without writing
// broker history. Used for events (e.g. presence join/leave) that must not
// appear in the recovery message stream.
func (n *Node) PublishTransient(ch string, pub *Publication) error {
	return n.publishTransientWithFence(context.Background(), ch, pub, nil)
}

func (n *Node) publishTransientForSession(ctx context.Context, sessionID string, leaseVersion uint64, ch string, pub *Publication) error {
	return n.publishTransientWithFence(ctx, ch, pub, n.publishFence(sessionID, leaseVersion))
}

func (n *Node) publishTransientWithFence(ctx context.Context, ch string, pub *Publication, fence *stream.PublishFence) error {
	if n.metrics != nil {
		timer := prometheus.NewTimer(n.metrics.PublishDuration)
		defer timer.ObserveDuration()
	}
	var err error
	if fence == nil {
		err = n.broker.PublishTransient(ch, pub)
	} else {
		fenced, ok := n.broker.(stream.FencedBroker)
		if !ok {
			return stream.ErrFencedPublishUnsupported
		}
		err = fenced.PublishTransientFenced(ctx, ch, pub, *fence)
	}
	if err == nil && n.metrics != nil {
		n.metrics.MessagesPublished.Inc()
	}
	return err
}

// PublishForAPI publishes pub to ch on behalf of a Server API caller,
// honoring add_history: with addHistory the publication goes through
// Publish (per-policy history sizing applies); without it, through
// PublishTransient. A channel whose policy disables history plus
// addHistory=true yields ErrAddHistoryDenied and publishes nothing — the
// caller must not assume the message was written (the client path differs
// on purpose: it converts to transient transparently and acks offset 0).
func (n *Node) PublishForAPI(ch string, pub *Publication, addHistory bool) error {
	if addHistory {
		if pol := n.ChannelPolicy(ch); pol.TransientOnly || !pol.History {
			return ErrAddHistoryDenied
		}
		_, err := n.Publish(ch, pub)
		return err
	}
	return n.PublishTransient(ch, pub)
}

// SetupProxy configures the proxy router with the given proxy configurations.
// resolver is the node-level registry resolver handed to service-type
// proxies (v1.1 PR-B); it may be nil only when no configuration uses service
// discovery — a service-type config with a nil resolver fails here. Each
// config is validated (endpoint/service exclusivity, routing semantics)
// before any backend is constructed.
func (n *Node) SetupProxy(cfgs []*proxy.ProxyConfig, resolver *registry.Resolver) error {
	n.proxy = proxy.NewRouter()
	for _, cfg := range cfgs {
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid proxy config %s: %w", cfg.Name, err)
		}
		p, err := n.createProxy(cfg, resolver)
		if err != nil {
			return fmt.Errorf("failed to create proxy %s: %w", cfg.Name, err)
		}
		// Wire the shared metrics into proxies that accept them — the same
		// optional-interface injection the broker and the command bus use
		// (v1.1 design §4.6; only ServiceProxy implements SetMetrics today).
		// Assembly calls Node.SetMetrics before SetupProxy; a proxy wired
		// without metrics simply counts nothing (nil-tolerant).
		if n.metrics != nil {
			if metricsAware, ok := p.(interface{ SetMetrics(*Metrics) }); ok {
				metricsAware.SetMetrics(n.metrics)
			}
		}
		if err := n.proxy.AddFromConfig(p, cfg); err != nil {
			return fmt.Errorf("failed to add routes for proxy %s: %w", cfg.Name, err)
		}
	}
	return nil
}

func (n *Node) createProxy(cfg *proxy.ProxyConfig, resolver *registry.Resolver) (proxy.Proxy, error) {
	if cfg.Service != "" {
		// Discovery-based backend: NewServiceProxy rejects a nil resolver.
		return proxy.NewServiceProxy(cfg, resolver)
	}
	if cfg.GRPC != nil {
		return proxy.NewGRPCProxy(cfg)
	}
	if cfg.HTTP != nil {
		return proxy.NewHTTPProxy(cfg)
	}
	if strings.HasPrefix(cfg.Endpoint, "http://") ||
		strings.HasPrefix(cfg.Endpoint, "https://") {
		return proxy.NewHTTPProxy(cfg)
	}
	return proxy.NewGRPCProxy(cfg)
}

// FindProxy finds a proxy for the given channel and method.
func (n *Node) FindProxy(channel, method string) proxy.Proxy {
	if n.proxy == nil {
		return nil
	}
	return n.proxy.Match(channel, method)
}

// FindProxyByName returns the proxy registered under its configuration name,
// bypassing channel/method glob routing. Explicit assignments (api_auth)
// resolve through this so an earlier broad pattern cannot shadow them and a
// route-less entry stays reachable.
func (n *Node) FindProxyByName(name string) proxy.Proxy {
	if n.proxy == nil {
		return nil
	}
	return n.proxy.ByName(name)
}

// AddProxy adds a proxy to the router.
func (n *Node) AddProxy(p proxy.Proxy, channelPattern, methodPattern string) error {
	if n.proxy == nil {
		n.proxy = proxy.NewRouter()
	}
	return n.proxy.Add(p, channelPattern, methodPattern)
}

// ProxyRPC proxies an RPC request to the configured backend.
func (n *Node) ProxyRPC(ctx context.Context, channel, method string, req *proxy.RPCProxyRequest) (*proxy.RPCProxyResponse, error) {
	p := n.FindProxy(channel, method)
	if p == nil {
		return nil, proxy.ErrNoProxyFound
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", proxy.ErrNotInvoked, err)
	}
	return p.RPC(ctx, req)
}

// GetRPCTimeout returns the configured RPC timeout.
func (n *Node) GetRPCTimeout() time.Duration {
	if n.rpcTimeout > 0 {
		return n.rpcTimeout
	}
	return proxy.DefaultRPCTimeout
}

// heartbeatIdleTimeout returns the configured heartbeat idle timeout.
func (n *Node) heartbeatIdleTimeout() time.Duration {
	if n.heartbeatManager != nil {
		return n.heartbeatManager.Config().IdleTimeout
	}
	return 0
}

// GetHeartbeatConfig returns the parsed heartbeat configuration.
func (n *Node) GetHeartbeatConfig() HeartbeatConfig {
	if n.heartbeatManager != nil {
		return n.heartbeatManager.Config()
	}
	return HeartbeatConfig{}
}

// sessionLeaseTTL returns the cluster session lease TTL for the configured
// heartbeat. With second-scale idle/ping the lease shrinks below the 600s
// default (it must be strictly longer than idle + the 10s throttled refresh
// window plus headroom), while a disabled heartbeat keeps the 600s default
// so a live-but-silent session is never taken over early.
func (n *Node) sessionLeaseTTL() time.Duration {
	idle, ping := n.heartbeatIdleAndPing()
	if idle == 0 && ping == 0 {
		return defaultClusterSessionLeaseTTL
	}
	ttl := 30 * time.Second
	if t := 2 * idle; t > ttl {
		ttl = t
	}
	if t := 3 * ping; t > ttl {
		ttl = t
	}
	if t := idle + pingClusterRefreshInterval + 10*time.Second; t > ttl {
		ttl = t
	}
	return ttl
}

// heartbeatIdleAndPing returns the configured idle timeout and ping interval.
func (n *Node) heartbeatIdleAndPing() (time.Duration, time.Duration) {
	if n.heartbeatManager == nil {
		return 0, 0
	}
	cfg := n.heartbeatManager.Config()
	return cfg.IdleTimeout, cfg.PingInterval
}

// MaxMessageSize returns the max inbound message size in bytes.
// A configured value of 0 means "use the default", so DefaultMaxMessageSize
// (64KB) is applied; both WebSocket and gRPC transports read through this
// method to keep the limit uniform.
func (n *Node) MaxMessageSize() int {
	if n.limits.MaxMessageSize > 0 {
		return n.limits.MaxMessageSize
	}
	return DefaultMaxMessageSize
}

// surveyCommandBudgetMargin adds RTT and processing headroom on top of the
// 2×timeout a cluster survey needs: the remote nodes start their own
// localSurvey only after receiving the broadcast command, so their replies
// land at roughly T+ε after the command is sent.
const surveyCommandBudgetMargin = 2 * time.Second

// Survey sends a request to all subscribers of a channel and collects responses.
//
// In cluster mode the broadcast is sent first and the local collection runs
// concurrently with it. The remote nodes only begin their own localSurvey
// once the command arrives (~T from now, since the sender's localSurvey also
// waits up to T), so serializing the broadcast after the local wait pushed
// every remote reply past the sender's fixed command budget and the real
// answers were replaced by UNKNOWN_FINAL_STATE error entries (P0-1). With
// both phases in parallel the replies arrive well inside the sender's
// budget of 2T + margin; when the caller passes no deadline that budget is
// applied here (ensureCommandTimeout adopts it).
func (n *Node) Survey(ctx context.Context, channel string, payload []byte, timeout time.Duration) ([]*SurveyResult, error) {
	if !n.ClusterEnabled() {
		return n.localSurvey(ctx, channel, payload, timeout)
	}

	metadata := map[string]string{}
	if timeout > 0 {
		metadata[clusterCommandMetaSurveyTimeoutMS] = strconv.FormatInt(timeout.Milliseconds(), 10)
	}
	metadata[ClusterCommandMetaExcludeSelf] = "true"

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*timeout+surveyCommandBudgetMargin)
		defer cancel()
	}

	type broadcastOutcome struct {
		results []*ClusterCommandResult
		err     error
	}
	broadcastCh := make(chan broadcastOutcome, 1)
	go func() {
		results, err := n.clusterCommandBus().BroadcastCommand(ctx, &ClusterCommand{
			Type:     ClusterCommandSurvey,
			Channel:  channel,
			Payload:  payload,
			Metadata: metadata,
		})
		broadcastCh <- broadcastOutcome{results: results, err: err}
	}()

	localResults, err := n.localSurvey(ctx, channel, payload, timeout)
	if err != nil {
		return nil, err
	}
	annotateSurveyResults(localResults, n.ClusterNodeID(), n.ClusterIncarnationID())

	aggregated := append(make([]*SurveyResult, 0, len(localResults)), localResults...)
	outcome := <-broadcastCh
	if outcome.err != nil {
		// A broadcast failure must not discard the local answers: report
		// what was collected and surface the failure in the logs (P0-1).
		// The remote outcome is unknowable either way — the previous
		// behavior dropped the real local answers instead.
		log.WarnContext(ctx, "cluster survey broadcast failed; returning local results only",
			"channel", channel, "local_results", len(localResults), "error", outcome.err)
	} else {
		for _, result := range outcome.results {
			aggregated = append(aggregated, expandClusterSurveyResults(result)...)
		}
	}
	sortSurveyResults(aggregated)
	return aggregated, nil
}

func (n *Node) localSurvey(ctx context.Context, channel string, payload []byte, timeout time.Duration) ([]*SurveyResult, error) {
	subscribers := n.hub.GetMatchingSubscribers(channel)
	if len(subscribers) == 0 {
		return []*SurveyResult{}, nil
	}

	surveyID := uuid.NewString()
	survey := NewSurvey(surveyID, channel, payload, timeout)

	// Record the subscriber sessions the survey was sent to. Responses from
	// any other session are forged and must be rejected by AddSurveyResponse.
	for _, sub := range subscribers {
		survey.AddExpectedSession(sub.SessionID())
	}

	if !n.registerSurvey(ctx, survey) {
		return nil, fmt.Errorf("survey registry full (limit %d)", maxActiveSurveys)
	}
	defer n.unregisterSurvey(surveyID)

	// Bound each subscriber's request send: a client whose transport blocks
	// writes must not hang the whole survey — the send fails at
	// surveySendTimeout and is recorded as an error response.
	sendCtx, sendCancel := context.WithTimeout(ctx, surveySendTimeout)
	defer sendCancel()
	var wg sync.WaitGroup
	for _, sub := range subscribers {
		wg.Add(1)
		go func(session *Client) {
			defer wg.Done()
			n.sendSurveyRequest(sendCtx, session, survey)
		}(sub)
	}
	wg.Wait()

	results := survey.Wait(ctx)
	survey.Close()
	sortSurveyResults(results)

	return results, nil
}

func sortSurveyResults(results []*SurveyResult) {
	sort.Slice(results, func(i, j int) bool {
		left := results[i]
		right := results[j]
		if left.NodeID != right.NodeID {
			return left.NodeID < right.NodeID
		}
		if left.IncarnationID != right.IncarnationID {
			return left.IncarnationID < right.IncarnationID
		}
		return left.SessionID < right.SessionID
	})
}

func annotateSurveyResults(results []*SurveyResult, nodeID, incarnationID string) {
	for _, result := range results {
		if result == nil {
			continue
		}
		result.NodeID = nodeID
		result.IncarnationID = incarnationID
	}
}

func expandClusterSurveyResults(result *ClusterCommandResult) []*SurveyResult {
	if result == nil {
		return nil
	}
	if result.Status != ClusterCommandStatusSucceeded {
		return []*SurveyResult{{
			NodeID:        result.NodeID,
			IncarnationID: result.IncarnationID,
			Error:         fmt.Errorf("%s: %s", result.ErrorCode, result.ErrorMessage),
		}}
	}
	records, err := decodeClusterSurveyResults(result.Metadata[clusterCommandMetaSurveyResults])
	if err != nil {
		return []*SurveyResult{{
			NodeID:        result.NodeID,
			IncarnationID: result.IncarnationID,
			Error:         fmt.Errorf("decode cluster survey results: %w", err),
		}}
	}
	expanded := make([]*SurveyResult, 0, len(records))
	for _, record := range records {
		entry := &SurveyResult{
			SessionID:     record.SessionID,
			NodeID:        result.NodeID,
			IncarnationID: result.IncarnationID,
			Payload:       append([]byte(nil), record.Payload...),
		}
		if record.ErrorMessage != "" {
			entry.Error = fmt.Errorf("%s", record.ErrorMessage)
		}
		expanded = append(expanded, entry)
	}
	return expanded
}

type clusterSurveyResultRecord struct {
	SessionID    string `json:"session_id"`
	Payload      []byte `json:"payload,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

func encodeClusterSurveyResults(results []*SurveyResult) (string, error) {
	records := make([]clusterSurveyResultRecord, 0, len(results))
	for _, result := range results {
		if result == nil {
			continue
		}
		record := clusterSurveyResultRecord{
			SessionID: result.SessionID,
			Payload:   append([]byte(nil), result.Payload...),
		}
		if result.Error != nil {
			record.ErrorMessage = result.Error.Error()
		}
		records = append(records, record)
	}
	encoded, err := json.Marshal(records)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func decodeClusterSurveyResults(encoded string) ([]clusterSurveyResultRecord, error) {
	if encoded == "" {
		return nil, nil
	}
	var records []clusterSurveyResultRecord
	if err := json.Unmarshal([]byte(encoded), &records); err != nil {
		return nil, err
	}
	return records, nil
}

// countMatchingSubscribers returns the cluster-wide number of subscribers
// matching ch. Without a cluster this is the local matching subscriber count.
// With a cluster each node is asked for its local count only (count_only)
// and never runs localSurvey. The count is a soft gate: the documented
// TOCTOU between counting and sending is accepted, and a node that fails to
// answer is skipped (its subscribers are not counted).
func (n *Node) countMatchingSubscribers(ctx context.Context, ch string) (int, error) {
	local := len(n.hub.GetMatchingSubscribers(ch))
	if !n.ClusterEnabled() {
		return local, nil
	}

	results, err := n.clusterCommandBus().BroadcastCommand(ctx, &ClusterCommand{
		Type:    ClusterCommandSurvey,
		Channel: ch,
		Metadata: map[string]string{
			clusterCommandMetaSurveyCountOnly: "true",
			ClusterCommandMetaExcludeSelf:     "true",
		},
	})
	if err != nil {
		return 0, err
	}

	total := local
	for _, result := range results {
		if result == nil || result.Status != ClusterCommandStatusSucceeded {
			log.WarnContext(ctx, "survey subscriber count skipped for failed node",
				"node", resultNodeID(result))
			continue
		}
		if count, err := strconv.Atoi(result.Metadata[clusterCommandMetaSurveyCount]); err == nil && count > 0 {
			total += count
		}
	}
	return total, nil
}

func resultNodeID(result *ClusterCommandResult) string {
	if result == nil {
		return ""
	}
	return result.NodeID
}

// CountMatchingSubscribers exposes the cluster-wide matching subscriber count
// for the admin survey population gate (PR-KA-A4 §7 survey.bypass_gate).
func (n *Node) CountMatchingSubscribers(ctx context.Context, ch string) (int, error) {
	return n.countMatchingSubscribers(ctx, ch)
}

// buildClientSurveyResult assembles the client-facing SurveyResult from the
// aggregated server-side results. Each answer carries its session id, the
// payload (binary variant) and, for locally known sessions, a user_id
// metadata entry (the proto has no user_id field). A single answer whose
// payload exceeds MaxSurveyAnswerBytes becomes a SURVEY_ANSWER_TOO_LARGE
// error with an empty payload; when the whole encoded result exceeds
// MaxSurveyResultBytes, subsequent answers are stripped of their payload and
// turned into errors (dropped entirely if even that stays over the cap).
func (n *Node) buildClientSurveyResult(requestID, channel string, results []*SurveyResult) *clientpb.SurveyResult {
	out := &clientpb.SurveyResult{
		RequestId: requestID,
		Channel:   channel,
	}
	for _, result := range results {
		answer := n.surveyAnswerFor(result)
		out.Answers = append(out.Answers, answer)
		if encodedSurveyResultSize(out) > MaxSurveyResultBytes {
			answer.Payload = nil
			if answer.Error == nil {
				answer.Error = surveyTooLargeError("survey result exceeds size limit")
			}
			if encodedSurveyResultSize(out) > MaxSurveyResultBytes {
				out.Answers = out.Answers[:len(out.Answers)-1]
			}
		}
	}
	return out
}

func (n *Node) surveyAnswerFor(result *SurveyResult) *clientpb.SurveyAnswer {
	answer := &clientpb.SurveyAnswer{SessionId: result.SessionID}
	if result.Error != nil {
		answer.Error = &sharedv2.Error{
			Code:    "SURVEY_FAILED",
			Type:    "survey_error",
			Message: result.Error.Error(),
		}
		return answer
	}
	if len(result.Payload) > MaxSurveyAnswerBytes {
		answer.Error = surveyTooLargeError("answer exceeds size limit")
		return answer
	}
	if len(result.Payload) > 0 {
		answer.Payload = &sharedv2.Payload{
			Data: &sharedv2.Payload_Binary{
				Binary: append([]byte(nil), result.Payload...),
			},
		}
	}
	if sess := n.hub.LookupSession(result.SessionID); sess != nil && sess.UserID() != "" {
		answer.Metadata = &sharedv2.Metadata{Entries: map[string]string{"user_id": sess.UserID()}}
	}
	return answer
}

func surveyTooLargeError(message string) *sharedv2.Error {
	return &sharedv2.Error{
		Code:    "SURVEY_ANSWER_TOO_LARGE",
		Type:    "survey_error",
		Message: message,
	}
}

// surveyResultSizeUnencodable is returned by encodedSurveyResultSize when
// proto.Marshal fails: a size above any conceivable cap (MaxSurveyResultBytes
// is 256KiB), so the caller rejects the result rather than accepting a
// payload of unknown size.
const surveyResultSizeUnencodable = 1 << 30

// encodedSurveyResultSize returns the canonical binary encoding size of the
// outbound SurveyResult, used for the whole-result cap.
func encodedSurveyResultSize(result *clientpb.SurveyResult) int {
	encoded, err := proto.Marshal(result)
	if err != nil {
		return surveyResultSizeUnencodable
	}
	return len(encoded)
}

func (n *Node) sendSurveyRequest(ctx context.Context, session *Client, survey *Survey) {
	var payload *sharedv2.Payload
	if len(survey.Payload()) > 0 {
		payload = &sharedv2.Payload{
			Data: &sharedv2.Payload_Binary{
				Binary: survey.Payload(),
			},
		}
	}

	msg := MakeOutboundMessage(nil, func(out *clientpb.OutboundMessage) {
		out.Envelope = &clientpb.OutboundMessage_SurveyRequest{
			SurveyRequest: &clientpb.SurveyRequest{
				RequestId: survey.ID(),
				Channel:   survey.Channel(),
				Payload:   payload,
			},
		}
	})

	// Bound the actual write: transports may block (slow consumer), so give
	// up when the send context expires and record the failure as an error
	// response instead of hanging the survey.
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- session.Send(ctx, msg)
	}()
	select {
	case err := <-sendDone:
		if err != nil {
			log.WarnContext(ctx, "failed to send survey request", "session", session.SessionID(), "error", err)
			survey.AddResponse(session.SessionID(), nil, err)
		}
	case <-ctx.Done():
		log.WarnContext(ctx, "survey request send timed out", "session", session.SessionID(), "error", ctx.Err())
		survey.AddResponse(session.SessionID(), nil, ctx.Err())
	}
}

func (n *Node) registerSurvey(ctx context.Context, survey *Survey) bool {
	n.surveyMu.Lock()
	defer n.surveyMu.Unlock()
	if len(n.surveys) >= maxActiveSurveys {
		log.WarnContext(ctx, "survey registry full, rejecting survey registration",
			"survey_id", survey.ID(), "limit", maxActiveSurveys)
		return false
	}
	n.surveys[survey.ID()] = survey
	return true
}

func (n *Node) unregisterSurvey(surveyID string) {
	n.surveyMu.Lock()
	defer n.surveyMu.Unlock()
	delete(n.surveys, surveyID)
}

func (n *Node) getSurvey(surveyID string) *Survey {
	n.surveyMu.RLock()
	defer n.surveyMu.RUnlock()
	return n.surveys[surveyID]
}

// AddSurveyResponse adds a client response to the appropriate survey.
// Only sessions that were sent the survey request (i.e. subscribers of the
// survey channel) may respond; responses from any other session are forged
// and dropped.
func (n *Node) AddSurveyResponse(ctx context.Context, sessionID string, requestID string, payload []byte, err error) {
	survey := n.getSurvey(requestID)
	if survey == nil {
		log.WarnContext(ctx, "survey not found for response", "request_id", requestID, "session", sessionID)
		return
	}
	if !survey.IsExpectedSession(sessionID) {
		log.WarnContext(ctx, "dropping survey response from non-subscriber", "request_id", requestID, "session", sessionID)
		return
	}
	survey.AddResponse(sessionID, payload, err)
}

// presenceChannel returns the internal channel name for presence events.
func presenceChannel(ch string) string {
	return ch + "/__presence"
}

// publishPresenceJoin publishes a presence join event to the channel's presence sub-channel.
// Presence events are transient: they are delivered in real time but never
// written to broker history, so they do not leak into the recovery stream.
// Kept for the legacy companion path (legacy_presence_channel=true) and for
// direct callers; first-class occupancy flows over the live bus instead.
func (n *Node) publishPresenceJoin(channel, clientID, userID string) {
	evt := occupancy.NewPresenceEvent("join", channel, clientID, userID)
	data, err := occupancy.MarshalPresenceEvent(evt)
	if err != nil {
		return
	}
	err = n.PublishTransient(presenceChannel(channel), &Publication{Payload: data, Kind: PayloadKindText})
	if err != nil {
		log.WarnContext(context.Background(), "failed to publish presence join event",
			err, "channel", channel, "client_id", clientID)
		if n.metrics != nil {
			n.metrics.PresencePublishFailures.Inc()
			n.metrics.PresenceFailures.WithLabelValues("companion").Inc()
		}
	}
}

// publishPresenceLeave publishes a presence leave event to the channel's presence sub-channel.
// Presence events are transient: they are delivered in real time but never
// written to broker history, so they do not leak into the recovery stream.
func (n *Node) publishPresenceLeave(channel, clientID, userID string) {
	evt := occupancy.NewPresenceEvent("leave", channel, clientID, userID)
	data, err := occupancy.MarshalPresenceEvent(evt)
	if err != nil {
		return
	}
	err = n.PublishTransient(presenceChannel(channel), &Publication{Payload: data, Kind: PayloadKindText})
	if err != nil {
		log.WarnContext(context.Background(), "failed to publish presence leave event",
			err, "channel", channel, "client_id", clientID)
		if n.metrics != nil {
			n.metrics.PresencePublishFailures.Inc()
			n.metrics.PresenceFailures.WithLabelValues("companion").Inc()
		}
	}
}

// shouldTrackPresence is the single gate shared by every presence writer
// (subscribe, connect, unsubscribe, close, refresh, restore, cluster
// commands): ephemeral subscriptions, wildcard patterns and channels whose
// policy disables presence never touch the store, never join/leave and never
// take a snapshot.
func (n *Node) shouldTrackPresence(ch string, ephemeral bool) bool {
	return !ephemeral && !topics.IsWildcard(ch) && n.ChannelPolicy(ch).Presence
}

// presenceJoin records a session's presence in ch and emits the join event
// over the LiveBus as an occupancy event, excluding the joining session
// itself (no self-join). The store write is best-effort: a failure warns and
// counts op=store but never rolls back the subscription. Legacy companion
// publication runs only when the channel policy opts in and
// shouldTrackPresence already excluded wildcards.
func (n *Node) presenceJoin(ctx context.Context, ch string, c *Client) {
	if c == nil {
		return
	}
	ephemeral := false
	if stored, ok := n.hub.LookupSubscriber(ch, c); ok {
		ephemeral = stored.Ephemeral
	}
	if !n.shouldTrackPresence(ch, ephemeral) {
		return
	}
	if err := n.SetPresenceForSession(ctx, ch, c); err != nil {
		log.WarnContext(ctx, "failed to set presence for session", err, "channel", ch, "session", c.SessionID())
		if n.metrics != nil {
			n.metrics.PresenceFailures.WithLabelValues("store").Inc()
		}
	}
	n.publishOccupancy(ch, OccupancyEvent{
		Event: &clientpb.PresenceEvent{
			Channel: ch,
			Action:  PresenceActionJoin,
			Info: &clientpb.PresenceInfo{
				SessionId:   c.SessionID(),
				UserId:      c.UserID(),
				ClientId:    c.ClientID(),
				ConnectedAt: c.ConnectedAt().UnixMilli(),
			},
		},
	})
	if n.ChannelPolicy(ch).LegacyPresenceChannel {
		go n.publishPresenceJoin(ch, c.SessionID(), c.UserID())
	}
}

// presenceLeave removes a session's presence from ch and emits the leave
// event over the LiveBus as an occupancy event, excluding the leaving session
// itself. Only called for subscriptions that were tracked
// (shouldTrackPresence), so wildcard and ephemeral subscriptions never leak a
// leave.
func (n *Node) presenceLeave(ctx context.Context, ch, sessionID, userID string, ephemeral bool) {
	if !n.shouldTrackPresence(ch, ephemeral) {
		return
	}
	if err := n.presence.Remove(ctx, ch, sessionID); err != nil {
		log.WarnContext(ctx, "failed to remove presence", err, "channel", ch, "session", sessionID)
		if n.metrics != nil {
			n.metrics.PresenceFailures.WithLabelValues("store").Inc()
		}
	}
	info := &clientpb.PresenceInfo{
		SessionId: sessionID,
		UserId:    userID,
	}
	if sess := n.hub.LookupSession(sessionID); sess != nil {
		info.ClientId = sess.ClientID()
		info.ConnectedAt = sess.ConnectedAt().UnixMilli()
	}
	n.publishOccupancy(ch, OccupancyEvent{
		Event: &clientpb.PresenceEvent{
			Channel: ch,
			Action:  PresenceActionLeave,
			Info:    info,
		},
	})
	if n.ChannelPolicy(ch).LegacyPresenceChannel {
		go n.publishPresenceLeave(ch, sessionID, userID)
	}
}

// publishOccupancy attaches the next monotonic generation and fans the event
// on the LiveBus for the exact channel. A gen issuance failure (or a
// PublishOccupancy failure) warns and counts but never rolls back the
// subscription: the next snapshot covers any missed event (KD-K14).
func (n *Node) publishOccupancy(ch string, evt OccupancyEvent) {
	if evt.Event == nil {
		return
	}
	gen := n.nextOccupancyGen(ch)
	if gen == 0 {
		return
	}
	evt.Gen = gen
	if err := n.broker.PublishOccupancy(ch, evt); err != nil {
		log.WarnContext(context.Background(), "failed to emit occupancy", err, "channel", ch)
		if n.metrics != nil {
			n.metrics.PresenceFailures.WithLabelValues("emit").Inc()
		}
	}
}

// nextOccupancyGen issues the per-channel occupancy generation: the wired
// presence adapter owns cross-node monotonicity (memory = in-process counter,
// Redis = INCR), with an in-process per-channel fallback so a node without a
// gen-capable adapter still keeps same-node ordering. Returns 0 on failure,
// in which case callers drop the emit.
func (n *Node) nextOccupancyGen(ch string) uint64 {
	if src, ok := n.presence.(OccupancyGenSource); ok {
		gen, err := src.NextOccupancyGen(context.Background(), ch)
		if err != nil {
			log.WarnContext(context.Background(), "occupancy gen failed", err, "channel", ch)
			if n.metrics != nil {
				n.metrics.PresenceFailures.WithLabelValues("gen").Inc()
			}
			return 0
		}
		return gen
	}
	n.occMu.Lock()
	defer n.occMu.Unlock()
	if n.occGens == nil {
		n.occGens = make(map[string]uint64)
	}
	n.occGens[ch]++
	return n.occGens[ch]
}

// onOccupancy is the LiveBus occupancy receiver (registered as the broker's
// occupancy handler). It dedupes by generation per (channel, session) and
// fans the event out to every locally covered subscriber except the event
// subject itself (self-join/leave). It never touches the publication path.
func (n *Node) onOccupancy(ch string, evt OccupancyEvent) error {
	if evt.Gen == 0 || evt.Event == nil {
		log.WarnContext(context.Background(), "dropping invalid occupancy event", "channel", ch, "gen", evt.Gen)
		return nil
	}
	sid := evt.Event.Info.GetSessionId()
	if sid == "" {
		log.WarnContext(context.Background(), "dropping occupancy event without session", "channel", ch, "gen", evt.Gen)
		return nil
	}
	evt.Event.Channel = ch

	n.occMu.Lock()
	if n.lastApplied == nil {
		n.lastApplied = make(map[string]map[string]uint64)
	}
	bySession := n.lastApplied[ch]
	if bySession == nil {
		bySession = make(map[string]uint64)
		n.lastApplied[ch] = bySession
	}
	if last, ok := bySession[sid]; ok && evt.Gen <= last {
		n.occMu.Unlock()
		if n.metrics != nil {
			n.metrics.OccupancyGenDiscards.Inc()
		}
		return ErrLateOccupancy
	}
	bySession[sid] = evt.Gen
	n.occMu.Unlock()

	n.deliverPresenceEvent(ch, evt.Event, evt.Gen, sid)
	return nil
}

// onSyntheticLeave builds and emits a leave for a ghost member whose TTL
// evaporated in the Redis presence store (B2 §5.3). The store only knows the
// membership key, so the info is minimal; a fresh generation guarantees the
// leave is newer than any previously applied event for that session.
func (n *Node) onSyntheticLeave(ctx context.Context, ch, sessionID string) {
	if sessionID == "" {
		return
	}
	n.publishOccupancy(ch, OccupancyEvent{
		Event: &clientpb.PresenceEvent{
			Channel: ch,
			Action:  PresenceActionLeave,
			Info:    &clientpb.PresenceInfo{SessionId: sessionID},
		},
	})
}

// deliverPresenceEvent fans a presence event out to every session covered by
// ch: exact subscribers read from the channel's subShard (preserving the
// ephemeral flag) plus wildcard subscribers from the matcher. Recipients are
// deduplicated by session ID; ephemeral subscriptions and the excluded
// session never receive the event. The emitted v2 PresenceEvent carries the
// occupancy generation (B2/§4.4) so clients can order join/leave per channel.
// Delivery counts no MessagesDelivered.
func (n *Node) deliverPresenceEvent(ch string, evt *clientpb.PresenceEvent, gen uint64, excludeSession string) {
	if evt == nil {
		return
	}
	recipients := n.hub.PresenceRecipients(ch)
	if len(recipients) == 0 {
		return
	}

	// The occupancy generation travels with the live event: consumers on the
	// same channel deduplicate join/leave by it (OccupancyGen, not offset).
	evt.Gen = gen

	out := MakeOutboundMessage(nil, func(out *clientpb.OutboundMessage) {
		out.Envelope = &clientpb.OutboundMessage_PresenceEvent{PresenceEvent: evt}
	})
	n.fanOutToRecipients(ch, recipients, out, excludeSession)
}

// presenceGapWriteBudget bounds each presence/gap-notice Send the same way
// the publication fan-out bounds its writes (session.broadcastWriteBudget,
// same value): Send waits for the writer's write confirmation, and without
// a budget one slow subscriber would hold the fan-out — and on the memory
// broker the whole publish path — for the transport's full write timeout.
const presenceGapWriteBudget = 10 * time.Second

// fanOutToRecipients delivers one presence envelope to every non-ephemeral
// recipient except the excluded session. Every Send carries the
// presenceGapWriteBudget, and the fan-out is always parallel (bounded by
// broadcastParallelLimit) — the former ≤8-serial branch let ONE slow
// subscriber stall the presence delivery of the other seven (P1-4), and on
// the Redis broker the serial sends occupied the delivery worker that
// publications on every channel share.
func (n *Node) fanOutToRecipients(ch string, recipients []PresenceRecipient, out *clientpb.OutboundMessage, excludeSession string) {
	ctx, cancel := context.WithTimeout(context.Background(), presenceGapWriteBudget)
	defer cancel()
	send := func(r PresenceRecipient) {
		if err := r.Client.Send(ctx, out); err != nil {
			log.WarnContext(ctx, "failed to send presence event", err, "channel", ch, "session", r.Client.SessionID())
			if n.metrics != nil {
				n.metrics.PresenceFailures.WithLabelValues("deliver").Inc()
				n.metrics.DeliveryFailures.Inc()
			}
		}
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, broadcastParallelLimit)
	for _, r := range recipients {
		if r.Ephemeral || r.Client.SessionID() == excludeSession {
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(r PresenceRecipient) {
			defer func() {
				<-sem
				wg.Done()
			}()
			send(r)
		}(r)
	}
	wg.Wait()
}

// gapNoticeReasonV2 maps a catch-up gap reason to the client-wire GapReason
// (C6). It lives here, not in recover.go's gapReasonV2: the Replayer
// recovery path is untouched by C6.
func gapNoticeReasonV2(reason HistoryGapReason) sharedv2.GapReason {
	switch reason {
	case HistoryGapMiddle:
		return sharedv2.GapReason_GAP_REASON_MIDDLE
	case HistoryGapReplayTruncated:
		return sharedv2.GapReason_GAP_REASON_REPLAY_TRUNCATED
	}
	return sharedv2.GapReason_GAP_REASON_UNSPECIFIED
}

// gapNoticeReasonLabel is the live_gap_notice_total reason label.
func gapNoticeReasonLabel(reason HistoryGapReason) string {
	switch reason {
	case HistoryGapMiddle:
		return "middle"
	case HistoryGapReplayTruncated:
		return "replay_truncated"
	}
	return "unknown"
}

// onGap is the catch-up gap receiver (registered as the broker's gap
// handler, C6). It fans one GapNotice envelope out to every local session
// covered by the gap's channel — exact subscribers plus matching wildcard
// subscribers — so clients learn that reconnect catch-up could not replay
// the full missed range. The notice carries the channel, the gap reason, and
// the last known safe position (broker epoch + last-good offset; offset
// unset when unknown). With no local subscribers nothing is sent and no
// notice metric is counted (the broker's internal gap counter still ran).
// Delivery counts no MessagesDelivered.
//
// It never blocks the caller: it runs on the broker's catch-up consumer
// goroutine, whose handler contract forbids blocking, while Send waits for
// the writer's write confirmation (budgeted at broadcastWriteBudget). One
// slow subscriber would otherwise stall live consumption for every channel
// on this node — and a stalled Redis consumer starts dropping from its
// 1024-entry buffer. Only the cheap part (subscriber snapshot, envelope
// build, counter) stays here; the fan-out is handed to a background
// goroutine bounded by gapSlots.
func (n *Node) onGap(gap CatchUpGap) {
	recipients := n.hub.GetMatchingSubscribers(gap.Channel)
	if len(recipients) == 0 {
		return
	}

	notice := &clientpb.GapNotice{
		Channel:   gap.Channel,
		Position:  shared.PositionFrom(n.streamEpoch(), gap.LastGoodOffset, gap.LastGoodOffset > 0),
		GapReason: gapNoticeReasonV2(gap.Reason),
	}
	out := MakeOutboundMessage(nil, func(out *clientpb.OutboundMessage) {
		out.Envelope = &clientpb.OutboundMessage_GapNotice{GapNotice: notice}
	})

	if n.metrics != nil {
		n.metrics.LiveGapNoticeTotal.WithLabelValues(gapNoticeReasonLabel(gap.Reason)).Inc()
	}

	n.gapSlotsOnce.Do(func() { n.gapSlots = make(chan struct{}, gapFanoutConcurrency) })
	ch := gap.Channel
	go func() {
		// Waiting for a slot happens here, never on the catch-up path: a
		// burst of gapped channels queues up instead of dropping notices or
		// stalling the broker.
		n.gapSlots <- struct{}{}
		defer func() { <-n.gapSlots }()
		n.sendGapNotice(ch, recipients, out)
	}()
}

// gapFanoutConcurrency bounds simultaneous gap-notice fan-outs node-wide.
const gapFanoutConcurrency = 16

// sendGapNotice delivers one gap notice to the recipient snapshot taken by
// onGap, with the same budget-and-parallel rhythm as the presence fan-out
// (P1-4): every Send carries presenceGapWriteBudget and the fan-out is
// always parallel — the ≤8-serial branch let one slow subscriber stall the
// notice (and with it a gapSlots slot) for the other recipients.
func (n *Node) sendGapNotice(ch string, recipients []*session.Session, out *clientpb.OutboundMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), presenceGapWriteBudget)
	defer cancel()
	send := func(c *session.Session) {
		if err := c.Send(ctx, out); err != nil {
			log.WarnContext(ctx, "failed to send gap notice", "error", err, "channel", ch, "session", c.SessionID())
			if n.metrics != nil {
				n.metrics.DeliveryFailures.Inc()
			}
		}
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, broadcastParallelLimit)
	for _, c := range recipients {
		sem <- struct{}{}
		wg.Add(1)
		go func(c *session.Session) {
			defer func() {
				<-sem
				wg.Done()
			}()
			send(c)
		}(c)
	}
	wg.Wait()
}

// PresenceSnapshotLimit resolves the presence snapshot cap for ch: the
// channel policy override (presence_snapshot_limit) when set, otherwise
// MaxPresenceSnapshotClients. Both the client snapshot path
// (presenceSnapshot) and the Server API GetPresence truncation resolve
// their cap here so the two planes cannot drift.
func (n *Node) PresenceSnapshotLimit(ch string) int {
	if pol := n.ChannelPolicy(ch); pol.PresenceSnapshotLimit > 0 {
		return pol.PresenceSnapshotLimit
	}
	return MaxPresenceSnapshotClients
}

// presenceSnapshot builds the current snapshot for ch under the channel
// policy cap (MaxPresenceSnapshotClients unless presence_snapshot_limit
// overrides it). occupancy counts every client, truncated reports that the
// clients list was capped. A store failure yields an empty snapshot plus a
// Warn and op=store — callers keep the subscription alive regardless.
func (n *Node) presenceSnapshot(ctx context.Context, ch string) *clientpb.PresenceSnapshot {
	limit := n.PresenceSnapshotLimit(ch)
	clients, err := n.presence.Get(ctx, ch)
	if err != nil {
		log.WarnContext(ctx, "failed to read presence snapshot", err, "channel", ch)
		if n.metrics != nil {
			n.metrics.PresenceFailures.WithLabelValues("store").Inc()
		}
		return &clientpb.PresenceSnapshot{Channel: ch}
	}
	infos := make([]*clientpb.PresenceInfo, 0, len(clients))
	for _, info := range clients {
		infos = append(infos, &clientpb.PresenceInfo{
			SessionId:   firstNonEmpty(info.SessionID, info.ClientID),
			UserId:      info.UserID,
			ClientId:    info.ConnectClientID,
			ConnectedAt: info.ConnectedAt,
		})
	}
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].SessionId < infos[j].SessionId
	})
	snapshot := &clientpb.PresenceSnapshot{Channel: ch, Occupancy: int32(len(infos))}
	if len(infos) > limit {
		snapshot.Clients = infos[:limit]
		snapshot.Truncated = true
	} else {
		snapshot.Clients = infos
	}
	return snapshot
}

// firstNonEmpty returns the first non-empty value, used to fall back from
// the formal session_id to the legacy client_id key in old Redis records.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

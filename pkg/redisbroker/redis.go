package redisbroker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lynxland/x/log"
	"github.com/redis/go-redis/v9"

	"github.com/messageloopio/messageloop/internal/cluster"
	"github.com/messageloopio/messageloop/internal/metrics"

	"github.com/messageloopio/messageloop/internal/channel"
	"github.com/messageloopio/messageloop/internal/config"
	"github.com/messageloopio/messageloop/internal/occupancy"
	"github.com/messageloopio/messageloop/internal/stream"
	"github.com/messageloopio/messageloop/pkg/topics"
)

// redisBroker implements stream.Broker using Redis Streams (history)
// and Redis Pub/Sub (real-time fan-out).
type redisBroker struct {
	client  *redis.Client
	opts    *Options
	handler stream.PublicationHandler
	// occHandler receives live occupancy events (B2). Set via
	// SetOccupancyHandler before Start; never the publication handler.
	occHandler stream.OccupancyHandler
	// gapHandler receives catch-up gap notifications (C6). Set via
	// SetGapHandler; nil disables client notification while detection
	// counters/logging keep running. Written before Start and read on the
	// catch-up path, so it is guarded by gapHandlerMu for tests that
	// register it on a running broker.
	gapHandlerMu sync.RWMutex
	gapHandler   stream.GapHandler
	// epoch is set by initEpoch during Start and read concurrently by
	// Publish/PublishTransient/Epoch, so it is guarded by atomic.Value.
	epoch atomic.Value

	// Subscription bookkeeping. Exact channels and wildcard patterns are
	// reference counted: the hub removes a broker subscription whenever any
	// wildcard subscriber leaves (hub.removeWildcardSub always reports
	// last=true), so the broker must keep the interest until the count
	// reaches zero.
	subMu      sync.RWMutex
	subscribed map[string]int                  // exact channel -> refcount
	wcCounts   map[string]int                  // wildcard pattern -> refcount
	wcHandles  map[string]*topics.Subscription // pattern -> matcher handle
	matcher    topics.Matcher                  // wildcard pattern matching

	// readyCh is closed once the pub/sub subscription has been confirmed
	// (Ready semantics, aligned with the memory broker).
	readyCh   chan struct{}
	readyOnce sync.Once

	// lastOffsets tracks the highest delivered stream offset per exact
	// channel; it seeds the reconnect catch-up and deduplicates live vs
	// replayed delivery. Guarded by subMu.
	lastOffsets map[string]uint64

	// lastSeqs tracks the highest delivered dense per-channel seq per exact
	// channel, in parallel with lastOffsets (C4). It is the baseline for the
	// reconnect catch-up middle-gap check; only publications with Seq > 0
	// advance it. Guarded by subMu.
	lastSeqs map[string]uint64

	// deliverMu serializes the check+record of each offset so live delivery
	// and catch-up can never double-deliver, no matter the interleaving
	// between the two paths. The handler runs on the worker pool outside
	// this lock (see deliverOnce/dispatch).
	deliverMu sync.Mutex

	// degraded tracks the channels with live delivery-pressure evidence
	// (D4): an occupancy event dropped because its worker queue was full, or
	// a publication dense-seq jump detected by noteLiveSeqGap. A channel is
	// flagged on the transition only, cleared on its next successful enqueue
	// (dispatch/dispatchOccupancy), and the whole set is reset on every
	// reconnect (setActivePubSub). The set has no consumers beyond the
	// live_degraded_channels gauge and logs: it never feeds back into
	// interest or publish decisions. Guarded by degradedMu, a leaf lock: it
	// is never held while acquiring deliverMu/subMu/pubsubMu (at most
	// metricsMu, which itself never reaches back), so the established
	// deliverMu → subMu order is untouched.
	degradedMu sync.Mutex
	degraded   map[string]struct{}
	// degradedCount mirrors len(degraded) for the lock-free fast path in
	// clearDegraded: every publication on the data plane calls it, and taking
	// a global mutex there serialises all delivery workers for nothing on a
	// healthy bus. Always written under degradedMu, right after the map
	// changes; a reader that sees a stale non-zero value just takes the lock
	// and finds nothing, and the one stale-zero window right after a mark
	// self-heals on the next publication.
	degradedCount atomic.Int64

	// deliveryActive is true once the handler worker pool is running (see
	// startDeliveryWorkers). Before Start, deliverOnce dispatches inline.
	deliveryActive atomic.Bool
	// deliverChans routes publications to the per-channel workers.
	deliverChans [deliveryWorkers]chan delivery

	// handlerFailures counts publication handler errors and panics (see
	// deliver). Guarded by atomic ops; wiring into Prometheus would require
	// a metrics hook on the broker.
	handlerFailures atomic.Uint64
	// occupancyFailures counts occupancy handler errors, panics and
	// malformed occupancy envelopes that were dropped.
	occupancyFailures atomic.Uint64
	// catchUpGaps counts reconnect catch-up ranges that could not be
	// replayed in full (see checkCatchUpGap).
	catchUpGaps atomic.Uint64

	// metrics is the shared Prometheus metrics object (D3), wired via
	// SetMetrics after construction. Nil disables counting (nil-tolerant,
	// same paradigm as the cluster command bus).
	metricsMu sync.RWMutex
	metrics   *metrics.Metrics

	// activePubSub is the live pub/sub subscription; tests close it to
	// simulate a disconnect. Guarded by pubsubMu.
	pubsubMu     sync.Mutex
	activePubSub *redis.PubSub
	// liveActive mirrors the names (full Redis channel/pattern names, pubsub
	// prefix included) currently subscribed on the active connection; it is
	// rebuilt from scratch on every connection. Guarded by pubsubMu.
	liveActive map[string]struct{}

	// liveOps is the serial queue of Redis live-subscription changes
	// (add/remove exact channels and patterns) derived from CompileInterest.
	// runPubSub applies them on the active pub/sub connection so Subscribe /
	// Unsubscribe never touch Redis while holding subMu (A3 §5.3).
	liveOps chan liveOp
	// liveDesired tracks the desired live-sub set at the last enqueue: the
	// diff between it and the recomputed set yields the ops to apply. Guarded
	// by subMu.
	liveDesired map[string]struct{}
	// liveOpsDropped counts live-subscription changes dropped while the
	// serial queue was full (the consumer was stuck on a dead connection);
	// the reconnect rebuild recovers the desired set.
	liveOpsDropped atomic.Uint64
	// pendingLiveOps maps full Redis channel/pattern names to the
	// confirmation channels of add ops whose subscribe/psubscribe ack has
	// not arrived yet (a name can accumulate several waiters). Consumer-
	// goroutine-only (runPubSub), no lock needed.
	pendingLiveOps map[string][]chan struct{}
}

// New creates a new Redis-backed Broker.
// Call go broker.Start(ctx, handler) to start processing events.
func New(cfg config.RedisConfig) stream.Broker {
	opts := NewOptions(cfg)
	return &redisBroker{
		client:         newRedisClient(opts),
		opts:           opts,
		subscribed:     make(map[string]int),
		wcCounts:       make(map[string]int),
		wcHandles:      make(map[string]*topics.Subscription),
		matcher:        topics.NewCSTrieMatcher(),
		readyCh:        make(chan struct{}),
		lastOffsets:    make(map[string]uint64),
		lastSeqs:       make(map[string]uint64),
		degraded:       make(map[string]struct{}),
		liveOps:        make(chan liveOp, liveOpsBufferSize),
		liveDesired:    make(map[string]struct{}),
		liveActive:     make(map[string]struct{}),
		pendingLiveOps: make(map[string][]chan struct{}),
	}
}

// Ready returns a channel that is closed once the pub/sub subscription is
// live. It closes exactly once; reconnections after the initial ready do not
// reset it.
func (b *redisBroker) Ready() <-chan struct{} {
	return b.readyCh
}

// Start verifies the Redis connection, initializes the cluster-wide epoch,
// starts the bounded delivery worker pool, and then runs the Pub/Sub
// consumer loop until ctx is cancelled. Intended to be called as:
// go broker.Start(ctx, handler).
func (b *redisBroker) Start(ctx context.Context, handler stream.PublicationHandler) error {
	b.handler = handler

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := b.client.Ping(pingCtx).Err(); err != nil {
		return fmt.Errorf("redis broker: connect: %w", err)
	}
	if err := b.initEpoch(ctx); err != nil {
		return fmt.Errorf("redis broker: init epoch: %w", err)
	}

	b.startDeliveryWorkers(ctx)
	defer func() { _ = b.client.Close() }()
	return b.runPubSubWithRetry(ctx)
}

// initEpoch derives the cluster-wide epoch from a fixed Redis key: the first
// node to start creates it (SET NX) and every node (including restarts of the
// same deployment) reuses the stored value, so a node restart does not
// invalidate client offsets and force a full recovery.
func (b *redisBroker) initEpoch(ctx context.Context) error {
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Set with NX replaces the deprecated SetNX; a Nil reply means the key
	// already existed (another node won the race), which is not a failure.
	if _, err := b.client.SetArgs(c, b.opts.EpochKey, uuid.NewString(), redis.SetArgs{Mode: "NX"}).Result(); err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	epoch, err := b.client.Get(c, b.opts.EpochKey).Result()
	if err != nil {
		return err
	}
	b.epoch.Store(epoch)
	return nil
}

// Subscribe registers interest in ch on this node. Wildcard patterns are
// matched against incoming pub/sub channels via the topic matcher; both
// exact channels and patterns are reference counted so the underlying
// interest is kept until every subscriber has left. Keys that
// CompileInterest rejects (unroutable patterns like "*.room", bare "*"/"**",
// malformed topics) are refused with ErrPatternNotRoutable / ErrBadTopic
// before any state changes (A3). First subscriptions enqueue the compiled
// Redis live-subscription change; the pub/sub consumer applies it without
// holding subMu.
func (b *redisBroker) Subscribe(ch string) error {
	if _, err := channel.CompileInterest(ch); err != nil {
		return err
	}
	var ops []liveOp
	b.subMu.Lock()
	first := false
	if topics.IsWildcard(ch) {
		b.wcCounts[ch]++
		if b.wcCounts[ch] == 1 {
			sub, err := b.matcher.Subscribe(ch, ch)
			if err != nil {
				delete(b.wcCounts, ch)
				b.subMu.Unlock()
				return err
			}
			b.wcHandles[ch] = sub
			first = true
		}
	} else {
		b.subscribed[ch]++
		first = b.subscribed[ch] == 1
	}
	if first {
		ops = b.liveDiffLocked()
	}
	b.subMu.Unlock()
	b.enqueueLiveOps(ops)
	return nil
}

// Unsubscribe removes interest in ch on this node, keeping the interest
// while the reference count is still above zero. Last unsubscriptions enqueue
// the compiled Redis live-subscription removal (only when no other key shares
// the same compiled channel/pattern, see liveDiffLocked).
func (b *redisBroker) Unsubscribe(ch string) error {
	var ops []liveOp
	b.subMu.Lock()
	last := false
	if topics.IsWildcard(ch) {
		if b.wcCounts[ch] > 0 {
			b.wcCounts[ch]--
			if b.wcCounts[ch] == 0 {
				delete(b.wcCounts, ch)
				if sub, ok := b.wcHandles[ch]; ok {
					b.matcher.Unsubscribe(sub)
					delete(b.wcHandles, ch)
				}
				last = true
			}
		}
	} else {
		if b.subscribed[ch] > 0 {
			b.subscribed[ch]--
			if b.subscribed[ch] == 0 {
				delete(b.subscribed, ch)
				// The delivery baseline is meaningless without subscribers:
				// drop it so the map cannot grow without bound, and a fresh
				// subscription starts from its own baseline instead of
				// replaying history the previous subscriber already consumed.
				delete(b.lastOffsets, ch)
				delete(b.lastSeqs, ch)
				last = true
			}
		}
	}
	if last {
		ops = b.liveDiffLocked()
	}
	b.subMu.Unlock()
	b.enqueueLiveOps(ops)
	return nil
}

// interested reports whether this node wants messages for the given concrete
// channel: exact subscriptions or any wildcard pattern that matches it.
// Patterns are additionally verified with MatchAfterCompile so the Redis
// glob over-match (Redis "*" crosses dots: "im.room.*" also covers
// "im.room.a.b") is discarded before delivery (A3 §4).
func (b *redisBroker) interested(ch string) bool {
	b.subMu.RLock()
	defer b.subMu.RUnlock()
	if b.subscribed[ch] > 0 {
		return true
	}
	for _, pattern := range b.matcher.Lookup(ch) {
		key, ok := pattern.(string)
		if ok && channel.MatchAfterCompile(key, ch) {
			return true
		}
	}
	return false
}

// publishScript atomically assigns the per-channel dense seq, appends the
// history stream entry, and PUBLISHes the live envelope (C4 + P0-2).
//
// Redis Lua scripts execute atomically, but a runtime error does NOT roll
// back commands that already succeeded. The script therefore validates key
// types BEFORE INCR and uses redis.pcall around XADD; if XADD still fails, it
// restores the previous sequence counter (or deletes it when it did not
// exist) before returning the error. Once XADD succeeds the history commit is
// authoritative and TTL/PUBLISH failures are best-effort, matching the
// broker contract that a successful Publish means the log accepted the
// publication.
//
// KEYS: 1 = seq counter key, 2 = stream key.
// ARGV: 1 = maxLen, 2 = stream data, 3 = "1" for approximate MAXLEN trimming,
// 4 = TTL milliseconds (PEXPIRE), 5 = pub/sub channel.
// Returns {seq, streamID}.
var publishScript = redis.NewScript(`
local seq_type = redis.call('TYPE', KEYS[1]).ok
if seq_type ~= 'none' and seq_type ~= 'string' then
  return redis.error_reply('WRONGTYPE sequence key must be a string')
end
local stream_type = redis.call('TYPE', KEYS[2]).ok
if stream_type ~= 'none' and stream_type ~= 'stream' then
  return redis.error_reply('WRONGTYPE stream key must be a stream')
end
local seq_existed = seq_type == 'string' and redis.call('EXISTS', KEYS[1]) == 1
local previous_seq
if seq_existed then
  previous_seq = tonumber(redis.call('GET', KEYS[1]))
end
local seq = redis.call('INCR', KEYS[1])
local add
if ARGV[3] == '1' then
  add = redis.pcall('XADD', KEYS[2], 'MAXLEN', '~', ARGV[1], '*', 's', seq, 'data', ARGV[2])
else
  add = redis.pcall('XADD', KEYS[2], 'MAXLEN', ARGV[1], '*', 's', seq, 'data', ARGV[2])
end
if type(add) == 'table' and add.err then
  if seq_existed and previous_seq then
    redis.call('SET', KEYS[1], previous_seq, 'KEEPTTL')
  else
    redis.call('DEL', KEYS[1])
  end
  return redis.error_reply(add.err)
end
redis.pcall('PEXPIRE', KEYS[1], ARGV[4])
redis.pcall('PEXPIRE', KEYS[2], ARGV[4])
local live = string.sub(ARGV[2], 1, string.len(ARGV[2]) - 1) .. ',"seq":' .. seq .. ',"sid":"' .. add .. '"}'
redis.pcall('PUBLISH', ARGV[5], live)
return {seq, add}
`)

// fencedPublishScript validates the caller's Session ownership epoch and
// commits the stream write in one Redis atomic execution. The first three
// arguments are the lease identity; any mismatch, missing/expired lease, or
// malformed lease returns before any seq/stream side effect.
//
// KEYS: 1 = session lease key, 2 = seq counter key, 3 = stream key.
// ARGV: 1 = session_id, 2 = node_id, 3 = incarnation_id, 4 = lease_version,
// 5 = maxLen, 6 = stream data, 7 = "1" for approximate trimming, 8 = TTL ms,
// 9 = pub/sub channel.
//
// Compatibility: MessageLoop's Redis target is standalone Redis. These three
// existing prefixes are not hash-tagged, so a Redis Cluster deployment rejects
// the script with CROSSSLOT (fail-closed) until a versioned, hash-tagged key
// migration is introduced. Do not weaken this by moving the lease check into
// a separate round trip.
var fencedPublishScript = redis.NewScript(`
local lease = redis.call('GET', KEYS[1])
if not lease then return redis.error_reply('ML_SESSION_FENCED') end
local owner = cjson.decode(lease)
if owner['session_id'] ~= ARGV[1]
   or owner['node_id'] ~= ARGV[2]
   or owner['incarnation_id'] ~= ARGV[3]
   or tonumber(owner['lease_version']) ~= tonumber(ARGV[4]) then
  return redis.error_reply('ML_SESSION_FENCED')
end

local seq_type = redis.call('TYPE', KEYS[2]).ok
if seq_type ~= 'none' and seq_type ~= 'string' then
  return redis.error_reply('WRONGTYPE sequence key must be a string')
end
local stream_type = redis.call('TYPE', KEYS[3]).ok
if stream_type ~= 'none' and stream_type ~= 'stream' then
  return redis.error_reply('WRONGTYPE stream key must be a stream')
end
local seq_existed = seq_type == 'string' and redis.call('EXISTS', KEYS[2]) == 1
local previous_seq
if seq_existed then
  previous_seq = tonumber(redis.call('GET', KEYS[2]))
end
local seq = redis.call('INCR', KEYS[2])
local add
if ARGV[7] == '1' then
  add = redis.pcall('XADD', KEYS[3], 'MAXLEN', '~', ARGV[5], '*', 's', seq, 'data', ARGV[6])
else
  add = redis.pcall('XADD', KEYS[3], 'MAXLEN', ARGV[5], '*', 's', seq, 'data', ARGV[6])
end
if type(add) == 'table' and add.err then
  if seq_existed and previous_seq then
    redis.call('SET', KEYS[2], previous_seq, 'KEEPTTL')
  else
    redis.call('DEL', KEYS[2])
  end
  return redis.error_reply(add.err)
end
redis.pcall('PEXPIRE', KEYS[2], ARGV[8])
redis.pcall('PEXPIRE', KEYS[3], ARGV[8])
local live = string.sub(ARGV[6], 1, string.len(ARGV[6]) - 1) .. ',"seq":' .. seq .. ',"sid":"' .. add .. '"}'
redis.pcall('PUBLISH', ARGV[9], live)
return {seq, add}
`)

// fencedTransientPublishScript is the single-key transient counterpart: it
// validates the current session lease and issues PUBLISH inside the same
// atomic script.
//
// KEYS: 1 = session lease key.
// ARGV: 1..4 = session_id/node_id/incarnation_id/lease_version,
// 5 = pub/sub channel, 6 = encoded message.
var fencedTransientPublishScript = redis.NewScript(`
local lease = redis.call('GET', KEYS[1])
if not lease then return redis.error_reply('ML_SESSION_FENCED') end
local owner = cjson.decode(lease)
if owner['session_id'] ~= ARGV[1]
   or owner['node_id'] ~= ARGV[2]
   or owner['incarnation_id'] ~= ARGV[3]
   or tonumber(owner['lease_version']) ~= tonumber(ARGV[4]) then
  return redis.error_reply('ML_SESSION_FENCED')
end
return redis.call('PUBLISH', ARGV[5], ARGV[6])
`)

// Publish writes payload to the Redis Stream (for history) and broadcasts via
// Pub/Sub (for real-time delivery). Returns the stream offset assigned.
func (b *redisBroker) Publish(ch string, pub *stream.Publication) (uint64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return b.publish(ctx, ch, pub, nil)
}

// PublishFenced implements stream.FencedBroker. The ownership check and the
// stream/seq/live commit run in one Redis script, so an old owner cannot
// pause after a read and still commit after a takeover.
func (b *redisBroker) PublishFenced(ctx context.Context, ch string, pub *stream.Publication, fence stream.PublishFence) (uint64, error) {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return b.publish(runCtx, ch, pub, &fence)
}

func (b *redisBroker) publish(ctx context.Context, ch string, pub *stream.Publication, fence *stream.PublishFence) (uint64, error) {
	// Channels with explicit empty segments ("a.", ".a", "a..b") and the
	// empty channel are rejected up front so malformed channels never reach
	// Redis (B1).
	if err := topics.ValidateTopic(ch); err != nil {
		return 0, err
	}

	msg := &redisMessage{
		Type:        messageTypePublication,
		Channel:     ch,
		Payload:     pub.Payload,
		Kind:        pub.Kind,
		ContentType: pub.ContentType,
		Id:          pub.Id,
		Metadata:    pub.Metadata,
		Time:        time.Now().UnixMilli(),
		Epoch:       b.epochString(),
	}

	// First, write to stream to get the offset and the dense seq.
	streamData, err := serializeMessage(msg)
	if err != nil {
		return 0, err
	}
	// Per-publication history cap and TTL overrides (from channel policy):
	// a non-zero value wins over the broker global.
	maxLen := b.opts.StreamMaxLength
	if pub.HistorySize > 0 {
		maxLen = int64(pub.HistorySize)
	}
	ttl := b.opts.HistoryTTL
	if pub.HistoryTTL > 0 {
		ttl = pub.HistoryTTL
	}
	stream := b.opts.StreamPrefix + ch
	seqKey := b.opts.StreamPrefix + "seq:" + ch
	approx := "0"
	if b.opts.StreamApproximate {
		approx = "1"
	}
	var res interface{}
	if fence != nil {
		if fence.SessionID == "" || fence.NodeID == "" || fence.IncarnationID == "" || fence.LeaseVersion == 0 {
			return 0, fmt.Errorf("%w: incomplete publish fence", cluster.ErrSessionFenced)
		}
		res, err = fencedPublishScript.Run(ctx, b.client,
			[]string{b.opts.ClusterSessionLeasePrefix + fence.SessionID, seqKey, stream},
			fence.SessionID, fence.NodeID, fence.IncarnationID, fence.LeaseVersion,
			maxLen, streamData, approx, ttl.Milliseconds(), b.opts.PubSubPrefix+ch).Result()
	} else {
		res, err = publishScript.Run(ctx, b.client, []string{seqKey, stream},
			maxLen, streamData, approx, ttl.Milliseconds(), b.opts.PubSubPrefix+ch).Result()
	}
	if err != nil {
		if isFencedScriptError(err) {
			return 0, fmt.Errorf("%w: session %s epoch %d", cluster.ErrSessionFenced, fence.SessionID, fence.LeaseVersion)
		}
		return 0, err
	}
	values, ok := res.([]interface{})
	if !ok || len(values) != 2 {
		return 0, fmt.Errorf("redis broker: unexpected publish script result %T %v", res, res)
	}
	seq, ok := values[0].(int64)
	if !ok {
		return 0, fmt.Errorf("redis broker: unexpected seq type %T", values[0])
	}
	id, ok := values[1].(string)
	if !ok {
		return 0, fmt.Errorf("redis broker: unexpected stream id type %T", values[1])
	}

	offset := parseStreamOffset(id)
	msg.Offset = offset
	msg.Seq = uint64(seq)
	pub.Offset = offset
	pub.Seq = uint64(seq)
	pub.Time = msg.Time

	// The live envelope already went out from inside the script (P0-2): no
	// second round trip means no window for a concurrent publish to slip a
	// higher offset onto the wire first. Only the best-effort retained
	// marker remains.
	b.updateFirstRetained(ctx, ch, offset, ttl)
	return offset, nil
}

// updateFirstRetained refreshes the first_retained marker for ch after a
// successful XADD: the stream's first-entry ID read via XINFO, falling back
// to the just-assigned offset when XINFO is unavailable and no marker exists
// yet. The marker expires with the same TTL as the stream, so a fully
// expired channel cannot claim retained coverage. Best effort: failures are
// logged, the marker stays stale at worst.
func (b *redisBroker) updateFirstRetained(ctx context.Context, ch string, fallback uint64, ttl time.Duration) {
	retainedKey := b.opts.StreamPrefix + "retained:" + ch
	if info, err := b.client.XInfoStream(ctx, b.opts.StreamPrefix+ch).Result(); err == nil && info.FirstEntry.ID != "" {
		if first := parseStreamOffset(info.FirstEntry.ID); first > 0 {
			if err := b.client.Set(ctx, retainedKey, strconv.FormatUint(first, 10), ttl).Err(); err != nil {
				log.WarnContext(ctx, "failed to write first_retained marker", "channel", ch, "error", err)
			}
			return
		}
	}
	// XINFO unavailable or the stream reports no first entry: only write the
	// fallback when no marker exists, so a stale marker never claims a wider
	// retained range than reality.
	exists, err := b.client.Exists(ctx, retainedKey).Result()
	if err != nil {
		log.WarnContext(ctx, "failed to check first_retained marker", "channel", ch, "error", err)
		return
	}
	if exists == 0 {
		if err := b.client.Set(ctx, retainedKey, strconv.FormatUint(fallback, 10), ttl).Err(); err != nil {
			log.WarnContext(ctx, "failed to write first_retained marker", "channel", ch, "error", err)
		}
	}
}

// PublishTransient broadcasts via Pub/Sub only, without writing to the Redis
// Stream, so the publication never appears in History. The offset is always
// 0: no stream entry means there is no history offset to report.
func (b *redisBroker) PublishTransient(ch string, pub *stream.Publication) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return b.publishTransient(ctx, ch, pub, nil)
}

// PublishTransientFenced implements stream.FencedBroker. The lease check and
// PUBLISH are one atomic script; an expired or mismatched epoch never
// produces a live side effect.
func (b *redisBroker) PublishTransientFenced(ctx context.Context, ch string, pub *stream.Publication, fence stream.PublishFence) error {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return b.publishTransient(runCtx, ch, pub, &fence)
}

func (b *redisBroker) publishTransient(ctx context.Context, ch string, pub *stream.Publication, fence *stream.PublishFence) error {
	if err := topics.ValidateTopic(ch); err != nil {
		return err
	}

	msg := &redisMessage{
		Type:        messageTypePublication,
		Channel:     ch,
		Payload:     pub.Payload,
		Kind:        pub.Kind,
		ContentType: pub.ContentType,
		Id:          pub.Id,
		Metadata:    pub.Metadata,
		Time:        time.Now().UnixMilli(),
		Epoch:       b.epochString(),
	}
	pubSubData, err := serializeMessage(msg)
	if err != nil {
		return err
	}
	if fence != nil {
		if fence.SessionID == "" || fence.NodeID == "" || fence.IncarnationID == "" || fence.LeaseVersion == 0 {
			return fmt.Errorf("%w: incomplete transient publish fence", cluster.ErrSessionFenced)
		}
		err = fencedTransientPublishScript.Run(ctx, b.client,
			[]string{b.opts.ClusterSessionLeasePrefix + fence.SessionID},
			fence.SessionID, fence.NodeID, fence.IncarnationID, fence.LeaseVersion,
			b.opts.PubSubPrefix+ch, pubSubData).Err()
		if isFencedScriptError(err) {
			return fmt.Errorf("%w: session %s epoch %d", cluster.ErrSessionFenced, fence.SessionID, fence.LeaseVersion)
		}
		return err
	}
	return b.client.Publish(ctx, b.opts.PubSubPrefix+ch, pubSubData).Err()
}

func isFencedScriptError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "ML_SESSION_FENCED")
}

// SetOccupancyHandler registers the live occupancy handler; it must be called
// before Start. Occupancy events never reach the publication handler (B2).
func (b *redisBroker) SetOccupancyHandler(handler stream.OccupancyHandler) error {
	b.occHandler = handler
	return nil
}

// SetGapHandler registers the catch-up gap handler (C6); nil disables client
// notification while detection counters and warnings keep running.
func (b *redisBroker) SetGapHandler(handler stream.GapHandler) {
	b.gapHandlerMu.Lock()
	b.gapHandler = handler
	b.gapHandlerMu.Unlock()
}

// SetMetrics wires the shared Prometheus metrics object (D3). Nil is
// tolerated and disables counting, so an unwired broker never panics.
func (b *redisBroker) SetMetrics(metrics *metrics.Metrics) {
	b.metricsMu.Lock()
	defer b.metricsMu.Unlock()
	b.metrics = metrics
}

// getMetrics returns the wired metrics object, or nil when none was set.
func (b *redisBroker) getMetrics() *metrics.Metrics {
	b.metricsMu.RLock()
	defer b.metricsMu.RUnlock()
	return b.metrics
}

// PublishOccupancy broadcasts an occupancy event on the exact channel's
// pub/sub name. It never writes a Stream entry, so the event is never
// replayed by catch-up and never appears in History. The live envelope type
// is not "pub": the consumer routes it to the occupancy handler instead of
// the publication handler (B2 §5.2).
func (b *redisBroker) PublishOccupancy(ch string, evt occupancy.OccupancyEvent) error {
	if err := topics.ValidateTopic(ch); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	payload, err := serializeOccupancy(evt)
	if err != nil {
		return err
	}
	return b.client.Publish(ctx, b.opts.PubSubPrefix+ch, payload).Err()
}

// History returns a page of publications stored for ch with offset >=
// sinceOffset, plus gap metadata.
func (b *redisBroker) History(ch string, sinceOffset uint64, limit int) (*stream.HistoryPage, error) {
	return b.getHistory(ch, sinceOffset, limit)
}

var _ stream.Broker = (*redisBroker)(nil)

// Epoch returns the broker's epoch identifier. It is empty until Start has
// initialized it; consumers treat an empty epoch conservatively (full
// recovery).
func (b *redisBroker) Epoch() string {
	if v := b.epoch.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// epochString returns the current epoch (empty before Start initializes it).
func (b *redisBroker) epochString() string {
	if v := b.epoch.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// Ping verifies connectivity to the backing Redis instance. It is exposed
// for the node's health endpoint, which probes Redis in cluster mode.
func (b *redisBroker) Ping(ctx context.Context) error {
	return b.client.Ping(ctx).Err()
}

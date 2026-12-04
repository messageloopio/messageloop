package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lynxland/x/log"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/messageloopio/messageloop/pkg/topics"
	"github.com/messageloopio/messageloop/protocol"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

const (
	numHubShards = 64
	// broadcastParallelLimit caps the number of concurrent per-subscriber
	// sends during a publication broadcast to avoid unbounded goroutine
	// growth on channels with thousands of subscribers.
	broadcastParallelLimit = 64
)

// broadcastWriteBudget bounds how long one BroadcastPublication call waits
// for a subscriber's write confirmation (the queued frame's done signal). It
// aligns with the default transport write budgets (WS write deadline, gRPC
// send budget — both 10s and never 0, which Validate rejects), so a healthy
// write never crosses it. A subscriber that misses the budget is counted as
// a delivery failure and its last-delivered offset is not advanced, so
// recovery re-sends: over-delivery (deduped by the stable message ID, gaps
// surfaced by C6 GapNotice), never message loss. A var so tests can shrink
// it; see TestHub_BroadcastPublication_SlowWriterHitsBudget.
var broadcastWriteBudget = 10 * time.Second

// publicationID builds the stable, globally unique message ID for a
// publication: channel + offset. Realtime delivery and connect-time history
// recovery use the same rule so clients can deduplicate by ID.
func publicationID(channel string, offset uint64) string {
	return fmt.Sprintf("%s-%d", channel, offset)
}

// publicationMessageID builds the message ID delivered for a publication.
// Publications with a broker-assigned offset use the stable channel-offset
// rule (realtime and recovery agree). Transient publications (offset 0, e.g.
// presence join/leave events) fall back to a per-event UUID: every transient
// event on a channel would otherwise share the same ID "channel-0" and
// clients could not distinguish them.
func publicationMessageID(channel string, offset uint64) string {
	if offset > 0 {
		return publicationID(channel, offset)
	}
	return uuid.NewString()
}

// Hub is the connection registry. Sessions and subscriptions are sharded to
// reduce lock contention (64 session shards and 64 subscription shards; the
// node-level subscription saga additionally uses its own per-channel locks).
type Hub struct {
	mu              sync.RWMutex
	sessions        map[string]*Session
	connShards      [numHubShards]*connShard
	subShards       [numHubShards]*subShard
	maxConnsPerUser int

	// Wildcard subscription support
	matcher  topics.Matcher
	wcSubsMu sync.Mutex
	wcSubs   map[string]*topics.Subscription // key: "sessionID:channel"
}

// NewHub initializes a Hub. maxTimeLagMilli bounds how far a subscriber's
// queue may lag before it is dropped; maxConnsPerUser limits concurrent
// connections per user (0 means unlimited).
func NewHub(maxTimeLagMilli int64, maxConnsPerUser int) *Hub {
	h := &Hub{
		sessions:        map[string]*Session{},
		maxConnsPerUser: maxConnsPerUser,
		matcher:         topics.NewCSTrieMatcher(),
		wcSubs:          make(map[string]*topics.Subscription),
	}
	for i := 0; i < numHubShards; i++ {
		h.connShards[i] = newConnShard()
		h.subShards[i] = newSubShard(maxTimeLagMilli)
	}
	return h
}

// AddSub registers a subscriber on a channel. Wildcard patterns go to the
// topic matcher; exact channels are validated and stored in a sub shard.
// It reports whether the subscriber is new to the channel.
func (h *Hub) AddSub(ch string, sub Subscriber) (bool, error) {
	if topics.IsWildcard(ch) {
		return h.addWildcardSub(ch, sub)
	}
	// Exact channels never reach the matcher, so their validity is checked
	// here: channels with explicit empty segments ("a.", ".a", "a..b") and
	// the empty channel are rejected with ErrBadTopic instead of being
	// registered silently (B1).
	if err := topics.ValidateTopic(ch); err != nil {
		return false, err
	}
	return h.subShards[index(ch, numHubShards)].addSub(ch, sub)
}

func (h *Hub) addWildcardSub(ch string, sub Subscriber) (bool, error) {
	h.wcSubsMu.Lock()
	defer h.wcSubsMu.Unlock()

	key := sub.Session.SessionID() + ":" + ch
	if _, exists := h.wcSubs[key]; exists {
		return false, nil
	}
	topicSub, err := h.matcher.Subscribe(ch, sub)
	if err != nil {
		return false, err
	}
	h.wcSubs[key] = topicSub
	return true, nil
}

// removeSub removes connection from clientHub subscriptions registry.
func (h *Hub) RemoveSub(ch string, c *Session) (bool, bool) {
	if topics.IsWildcard(ch) {
		return h.removeWildcardSub(ch, c)
	}
	return h.subShards[index(ch, numHubShards)].removeSub(ch, c)
}

func (h *Hub) removeWildcardSub(ch string, c *Session) (bool, bool) {
	h.wcSubsMu.Lock()
	defer h.wcSubsMu.Unlock()

	key := c.SessionID() + ":" + ch
	topicSub, exists := h.wcSubs[key]
	if !exists {
		return true, false
	}
	h.matcher.Unsubscribe(topicSub)
	delete(h.wcSubs, key)
	return true, true
}

// index chooses bucket number in range [0, numBuckets).
// The FNV-1a hash is inlined: fnv.New64a() returns an interface, so it
// escapes to the heap on every lookup, and this runs on every
// subscribe/unsubscribe/fan-out bucket selection. Same constants as
// hash/fnv.
func index(s string, numBuckets int) int {
	if numBuckets == 1 {
		return 0
	}
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return int(h % uint64(numBuckets))
}

type connShard struct {
	mu sync.RWMutex
	// match client ID with actual client connection.
	clients map[string]*Session
	// registry to hold active client connections grouped by (namespace, user)
	// — see userKey.
	users map[string]map[string]struct{}
}

// userKey builds the connShard users-map key for a (namespace, user) pair.
// Namespacing the key makes every per-user registry namespace-scoped: the
// same user ID under two namespaces never shares connection slots or admin
// fan-out targets, and the NUL separator keeps the pair unambiguous.
func userKey(namespace, userID string) string {
	return namespace + "\x00" + userID
}

// sessionUserKey is userKey for a session's current identity.
func sessionUserKey(c *Session) string {
	return userKey(c.Namespace(), c.UserID())
}

func newConnShard() *connShard {
	return &connShard{
		clients: make(map[string]*Session),
		users:   make(map[string]map[string]struct{}),
	}
}

// addWithLimit adds a connection into the registry, enforcing per-(namespace,
// user) connection limits. Returns DisconnectConnectionLimit if maxPerUser > 0
// and the limit is reached.
func (h *connShard) addWithLimit(c *Session, maxPerUser int) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	uid := c.SessionID()
	user := sessionUserKey(c)

	if maxPerUser > 0 {
		if sessions, ok := h.users[user]; ok && len(sessions) >= maxPerUser {
			return DisconnectConnectionLimit
		}
	}

	h.clients[uid] = c

	if _, ok := h.users[user]; !ok {
		h.users[user] = make(map[string]struct{})
	}
	h.users[user][uid] = struct{}{}
	return nil
}

// remove removes a connection from the registry by session ID.
func (h *connShard) remove(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	client, ok := h.clients[sessionID]
	if !ok {
		return
	}
	delete(h.clients, sessionID)

	user := sessionUserKey(client)
	if users, ok := h.users[user]; ok {
		delete(users, sessionID)
		if len(users) == 0 {
			delete(h.users, user)
		}
	}
}

type subShard struct {
	mu sync.RWMutex
	// registry to hold active subscriptions of clients to channels with some additional info.
	subs            map[string]map[string]Subscriber
	maxTimeLagMilli int64
}

func newSubShard(maxTimeLagMilli int64) *subShard {
	return &subShard{
		subs:            make(map[string]map[string]Subscriber),
		maxTimeLagMilli: maxTimeLagMilli,
	}
}

// Subscriber represents a session subscribed to a channel.
type Subscriber struct {
	Session   *Session
	Ephemeral bool
	// DeliveredOffset is the highest offset of a publication successfully
	// delivered to Session on this exact channel. Maintained by the broadcast
	// path under the subShard lock (see recordDeliveredOffsets) and read by
	// the cluster snapshot path via LookupSubscriber; it feeds
	// ClusterSessionSnapshot.ChannelOffsets for exact cross-node resume.
	// Zero when nothing was delivered yet (transient publications carry
	// offset 0 and never update it). Wildcard subscriptions never track it.
	DeliveredOffset uint64
}

// NewSubscriber creates a new Subscriber.
func NewSubscriber(session *Session, ephemeral bool) Subscriber {
	return Subscriber{
		Session:   session,
		Ephemeral: ephemeral,
	}
}

// NumSubscribers returns number of current subscribers for a given channel.
func (h *subShard) NumSubscribers(ch string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	clients, ok := h.subs[ch]
	if !ok {
		return 0
	}
	return len(clients)
}

// addSub adds connection into clientHub subscriptions registry.
func (h *subShard) addSub(ch string, sub Subscriber) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	uid := sub.Session.SessionID()

	_, ok := h.subs[ch]
	if !ok {
		h.subs[ch] = make(map[string]Subscriber)
	}
	h.subs[ch][uid] = sub
	if !ok {
		return true, nil
	}
	return false, nil
}

//func pubToProto(pub *Publication) *clientpb.Publication {
//	if pub == nil {
//		return nil
//	}
//	return &clientpb.Publication{
//		Offset: pub.Offset,
//		Data:   pub.Data,
//		Info:   infoToProto(pub.Info),
//		Tags:   pub.Tags,
//	}
//}

// removeSub removes connection from clientHub subscriptions registry.
// Returns true if channel does not have any subscribers left in first return value.
// Returns true if found and really removed from registry in second return value.
func (h *subShard) removeSub(ch string, c *Session) (bool, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	uid := c.SessionID()

	// try to find subscription to delete, return early if not found.
	if _, ok := h.subs[ch]; !ok {
		return true, false
	}
	if _, ok := h.subs[ch][uid]; !ok {
		return true, false
	}

	// actually remove subscription from hub.
	delete(h.subs[ch], uid)

	// clean up subs map if it's needed.
	if len(h.subs[ch]) == 0 {
		delete(h.subs, ch)
		return true, true
	}

	return false, true
}

// add adds a connection into the hub, enforcing per-user connection limits.
func (h *Hub) Add(c *Session) error {
	// h.mu is taken before the connShard lock, matching RemoveSessionIfMatches
	// and PrepareSessionUser: addWithLimit checks the per-user limit and registers
	// the connection atomically under the shard lock, and the sessions map
	// update is serialized under h.mu.
	h.mu.Lock()
	defer h.mu.Unlock()
	shard := h.connShards[index(sessionUserKey(c), numHubShards)]
	if err := shard.addWithLimit(c, h.maxConnsPerUser); err != nil {
		return err
	}
	if c.SessionID() != "" {
		h.sessions[c.SessionID()] = c
	}
	return nil
}

// NumSubscribers returns number of current subscribers for a given channel.
func (h *Hub) NumSubscribers(ch string) int {
	return h.subShards[index(ch, numHubShards)].NumSubscribers(ch)
}

// BroadcastPublication fans one publication out to every subscriber of ch.
// It is the single-publication form of BroadcastPublications and shares its
// entire delivery machinery.
func (h *Hub) BroadcastPublication(ch string, pub *Publication) error {
	return h.BroadcastPublications(ch, []*Publication{pub})
}

// BroadcastPublications fans a batch of publications for one channel out to
// every subscriber in a single frame per wire encoding: the batch's messages
// ride one Publication envelope (clientpb.Publication.Messages is repeated),
// so the per-subscriber enqueue and write-confirm cost is paid once per
// batch instead of once per message. All publications must belong to ch,
// arrive in offset order, and carry an offset > 0 — the batching delivery
// path (internal/runtime publicationBatcher) guarantees all three, and
// transient (offset 0) publications always go through the single form. A
// one-element slice behaves exactly like the pre-batching fan-out.
func (h *Hub) BroadcastPublications(ch string, pubs []*Publication) error {
	if len(pubs) == 0 {
		return nil
	}
	subscribers := h.mergeMatchingSubscribers(ch)
	if len(subscribers) == 0 {
		return nil
	}

	clients := make([]*Session, 0, len(subscribers))
	for _, client := range subscribers {
		clients = append(clients, client)
	}

	// Every frame confirmation waits under one shared budget (C4-B): a
	// subscriber whose writer does not confirm in time is treated as not
	// delivered, and one slow write can no longer stall the fan-out past the
	// budget — the slow-consumer lanes and heartbeat own the cleanup.
	ctx, cancel := context.WithTimeout(context.Background(), broadcastWriteBudget)
	defer cancel()

	// One clientpb.Message per publication, preserving the original payload
	// oneof variant (Binary/Text/JSON). The message position carries the
	// broker StreamEpoch plus the channel offset, and maxOffset feeds the
	// delivered-offset bookkeeping below.
	msgs := make([]*clientpb.Message, len(pubs))
	maxOffset := uint64(0)
	for i, pub := range pubs {
		if pub.Offset > maxOffset {
			maxOffset = pub.Offset
		}
		msgs[i] = &clientpb.Message{
			Channel:  ch,
			Id:       publicationMessageID(ch, pub.Offset),
			Position: shared.PositionFrom(pub.Epoch, pub.Offset, true),
			Payload:  pub.PayloadProtoV2(),
			Metadata: func() *sharedv2.Metadata {
				if len(pub.Metadata) == 0 {
					return nil
				}
				return &sharedv2.Metadata{Entries: pub.Metadata}
			}(),
		}
	}
	// realPayloads keeps each message's constructed payload so the JSON
	// placeholder swap in the marshal loop is a pointer shuffle, not a
	// re-marshal.
	realPayloads := make([]*sharedv2.Payload, len(msgs))
	for i, msg := range msgs {
		realPayloads[i] = msg.Payload
	}

	// jsonRaws carries the original payload bytes when every publication in
	// the batch is a valid JSON object: JSON-encoding subscribers get them
	// spliced into the frame verbatim instead of a
	// json.Unmarshal→structpb→protojson round trip, which loses integer
	// precision beyond 2^53 (float64) and key order. All-or-nothing on
	// purpose: a mixed batch cannot splice per message without paying the
	// round trip for the rest anyway, and the whole-batch protojson path
	// stays correct for every payload kind. Non-object JSON (arrays,
	// scalars) cannot be represented by structpb and would degrade to text
	// regardless.
	var jsonRaws [][]byte
	if len(pubs) == 1 {
		pub := pubs[0]
		if pub.Kind == PayloadKindJSON && isJSONObject(pub.Payload) {
			jsonRaws = [][]byte{bytes.TrimSpace(pub.Payload)}
		}
	} else {
		candidates := make([][]byte, len(pubs))
		for i, pub := range pubs {
			if pub.Kind != PayloadKindJSON || !isJSONObject(pub.Payload) {
				candidates = nil
				break
			}
			candidates[i] = bytes.TrimSpace(pub.Payload)
		}
		jsonRaws = candidates
	}
	// jsonPlaceholders stand in for the payloads while the JSON frame is
	// marshaled, so protojson emits one empty-Struct splice point per
	// message. Each keeps its publication's ContentType: the spliced raw
	// bytes replace only the data site, the content type renders as-is.
	jsonPlaceholders := make([]*sharedv2.Payload, len(pubs))
	for i, pub := range pubs {
		jsonPlaceholders[i] = &sharedv2.Payload{
			ContentType: pub.ContentType,
			Data:        &sharedv2.Payload_Json{Json: &structpb.Struct{}},
		}
	}

	out := MakeOutboundMessage(nil, func(out *clientpb.OutboundMessage) {
		out.Envelope = &clientpb.OutboundMessage_Publication{Publication: &clientpb.Publication{
			Messages: msgs,
		}}
	})

	const broadcastParallelThreshold = 8

	// Serialize the publication once per distinct wire encoding: subscribers
	// sharing a marshaler receive the same frame bytes, so the fan-out pays
	// one MarshalAppend (and one heap copy) per encoding instead of per
	// subscriber. clientEncodings[i] is the marshaler of clients[i].
	clientEncodings := make([]Marshaler, len(clients))
	encodings := make(map[Marshaler]struct{}, 2)
	for i, client := range clients {
		m := client.currentMarshaler()
		clientEncodings[i] = m
		encodings[m] = struct{}{}
	}
	control := outboundFrameClass(out)
	frames := make(map[Marshaler][]byte, len(encodings))
	marshalErrs := make(map[Marshaler]error, len(encodings))
	for m := range encodings {
		buf := getBuffer()
		var b []byte
		var err error
		spliced := false
		if jsonRaws != nil && m.IsJSONWire() {
			// Swap in the empty-Struct placeholders so protojson emits the
			// splice points, then graft the raw payload bytes in. The loop
			// is sequential: the swap is restored before the next encoding
			// marshals, and sendFrame's re-marshal fallback always sees the
			// real payloads.
			for i, msg := range msgs {
				msg.Payload = jsonPlaceholders[i]
			}
			b, err = m.MarshalAppend((*buf)[:0], out)
			for i, msg := range msgs {
				msg.Payload = realPayloads[i]
			}
			if err == nil {
				var ok bool
				b, ok = spliceRawJSONPayloads(b, jsonRaws)
				if ok {
					// spliceRawJSONPayloads returns a fresh slice, so the
					// pooled buffer needs no copy below.
					spliced = true
				} else {
					// Defensive: a placeholder did not render (a protojson
					// behavior change would be the only cause). Re-marshal
					// with the real payloads and take the copying path —
					// the placeholder frame carries empty objects and must
					// not reach subscribers, and its bytes alias the pooled
					// buffer.
					b, err = m.MarshalAppend((*buf)[:0], out)
				}
			}
		} else {
			b, err = m.MarshalAppend((*buf)[:0], out)
		}
		if err != nil {
			putBuffer(buf)
			marshalErrs[m] = err
			continue
		}
		// The frame bytes are written asynchronously by each session's writer
		// goroutine, so they must outlive the pooled buffer: copy once per
		// encoding, then share the copy across that encoding's subscribers.
		if spliced {
			frames[m] = b
		} else {
			frames[m] = append([]byte(nil), b...)
		}
		putBuffer(buf)
	}

	// delivered marks the positions of clients that received the publication,
	// so the last-delivered-offset bookkeeping below only counts successful
	// sends. One slot per client: each fan-out goroutine writes only its own
	// index, so no locking is needed.
	delivered := make([]bool, len(clients))

	// sendOne delivers the pre-marshaled frame to one subscriber and records
	// the outcome; a marshal failure for the client's encoding fails all of
	// that encoding's sends with the same error.
	sendOne := func(i int, client *Session) {
		m := clientEncodings[i]
		err, failed := marshalErrs[m]
		if !failed {
			err = client.sendFrame(ctx, frames[m], control, m, out)
		}
		if err != nil {
			log.ErrorContext(ctx, "send publication error", err)
			if client.rt.Metrics() != nil {
				client.rt.Metrics().DeliveryFailures.Inc()
			}
		} else {
			delivered[i] = true
			if client.rt.Metrics() != nil {
				client.rt.Metrics().MessagesDelivered.Inc()
			}
		}
	}

	if len(clients) <= broadcastParallelThreshold {
		// Serial send for small fan-out — avoids goroutine overhead
		for i, client := range clients {
			// A panic in one send must not take down the broker handler;
			// the parallel branch below recovers too.
			func(i int) {
				defer func() {
					if r := recover(); r != nil {
						log.ErrorContext(ctx, "panic in send publication", fmt.Errorf("panic: %v, channel: %s", r, ch))
					}
				}()
				sendOne(i, client)
			}(i)
		}
	} else {
		// Parallel send for large fan-out, bounded to broadcastParallelLimit
		// concurrent goroutines.
		var wg sync.WaitGroup
		sem := make(chan struct{}, broadcastParallelLimit)
		for i, client := range clients {
			sem <- struct{}{}
			wg.Add(1)
			go func(i int, client *Session) {
				defer func() {
					if r := recover(); r != nil {
						log.ErrorContext(ctx, "panic in send publication", fmt.Errorf("panic: %v, channel: %s", r, ch))
					}
					<-sem
					wg.Done()
				}()
				sendOne(i, client)
			}(i, client)
		}
		wg.Wait()
	}

	// Record the last successfully delivered offset per exact subscription.
	// Transient publications (offset 0) never update the bookkeeping. A
	// batch shares one frame per subscriber — all its messages deliver or
	// fail together — so the batch maximum is the correct per-subscription
	// record.
	if maxOffset > 0 {
		h.recordDeliveredOffsets(ch, maxOffset, clients, delivered)
	}

	return nil
}

// isJSONObject reports whether data holds a valid JSON object. It decides
// whether a JSON-kind payload may pass through to JSON frames verbatim:
// protojson renders the Payload json oneof (a structpb.Struct) as a JSON
// object, so only objects can be spliced without changing the wire shape.
func isJSONObject(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
}

// jsonPayloadSplicePoint is the exact protojson rendering of an empty Struct
// in the Payload json oneof field. protojson escapes quotes inside string
// values, so this byte sequence can only occur at the payload site.
const jsonPayloadSplicePoint = `"json":{}`

// spliceRawJSONPayload replaces the empty-Struct placeholder in frame with
// the raw payload bytes, returning a fresh slice. ok is false when the
// placeholder is missing (defensive): the caller must then re-marshal with
// the real payload instead of using the returned frame, whose bytes alias
// the caller's buffer and carry an empty object at the payload site.
func spliceRawJSONPayload(frame, raw []byte) ([]byte, bool) {
	return spliceRawJSONPayloads(frame, [][]byte{raw})
}

// spliceRawJSONPayloads replaces each empty-Struct placeholder in frame with
// the corresponding raw payload bytes, in message order, returning a fresh
// slice. ok is false when any placeholder is missing — the frame must then
// be re-marshaled with the real payloads (defensive; a protojson behavior
// change would be the only cause). Each search resumes after the previously
// inserted raw bytes: a spliced JSON object may itself contain the literal
// splice-point sequence (a nested "json" key), which must never be
// mistaken for the next placeholder.
func spliceRawJSONPayloads(frame []byte, raws [][]byte) ([]byte, bool) {
	point := []byte(jsonPayloadSplicePoint)
	out := frame
	pos := 0
	for _, raw := range raws {
		i := bytes.Index(out[pos:], point)
		if i < 0 {
			return nil, false
		}
		i += pos
		// `"json":` is kept from the placeholder; only the `{}` is replaced.
		next := make([]byte, 0, len(out)+len(raw)-2)
		next = append(next, out[:i+len(point)-2]...)
		next = append(next, raw...)
		next = append(next, out[i+len(point):]...)
		out = next
		pos = i + len(point) - 2 + len(raw)
	}
	return out, true
}

// recordDeliveredOffsets updates the last successfully delivered offset for
// every exact subscription of ch that received the publication. The update
// runs in a single pass under one subShard write lock per publication, so the
// broadcast hot path pays one short lock acquisition regardless of fan-out
// size, never one per subscriber. Wildcard patterns are not channels and
// never receive offset tracking (their deliveries are not resumable
// per-channel); the guard keeps their records untouched.
func (h *Hub) recordDeliveredOffsets(ch string, offset uint64, clients []*Session, delivered []bool) {
	if topics.IsWildcard(ch) || len(delivered) == 0 {
		return
	}
	shard := h.subShards[index(ch, numHubShards)]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	subs, ok := shard.subs[ch]
	if !ok {
		return
	}
	for i, client := range clients {
		if !delivered[i] {
			continue
		}
		uid := client.SessionID()
		sub, ok := subs[uid]
		if !ok {
			// The subscription was removed between the fan-out and this
			// pass (e.g. concurrent unsubscribe/close): nothing to record.
			continue
		}
		// Max-guard: concurrent publications may deliver out of order, but
		// the recorded offset must never regress.
		if sub.DeliveredOffset < offset {
			sub.DeliveredOffset = offset
			subs[uid] = sub
		}
	}
}

// RemoveSession removes a session from the sessions map and connShards.
func (h *Hub) RemoveSession(sessionID string) {
	h.RemoveSessionIfMatches(sessionID, nil)
}

// RemoveSessionIfMatches removes a session from the sessions map and connShards
// only when the registered client is the given client (nil matches any client).
// On close this prevents a failed or stale connection from evicting a session
// that a newer client has taken over or is resuming. It returns true when the
// session was removed.
func (h *Hub) RemoveSessionIfMatches(sessionID string, c *Session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	// Get the client session to find the user ID before deleting
	session, ok := h.sessions[sessionID]
	if !ok {
		return false
	}
	if c != nil && session != c {
		return false
	}
	delete(h.sessions, sessionID)

	// Also remove from connShards
	userKey := sessionUserKey(session)
	h.connShards[index(userKey, numHubShards)].remove(sessionID)
	return true
}

// GetSubscribers returns a copy of all subscribers for a given channel.
func (h *Hub) GetSubscribers(ch string) []*Session {
	shard := h.subShards[index(ch, numHubShards)]
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	subscribers, ok := shard.subs[ch]
	if !ok {
		return nil
	}

	result := make([]*Session, 0, len(subscribers))
	for _, sub := range subscribers {
		result = append(result, sub.Session)
	}
	return result
}

// mergeMatchingSubscribers collects the sessions covered by ch — subscribed
// exactly (the channel's subShard) or via a matching wildcard pattern
// (matcher lookup) — deduplicated by session ID: a client subscribed both
// ways must receive the publication only once, with a single message ID.
func (h *Hub) mergeMatchingSubscribers(ch string) map[string]*Session {
	matched := make(map[string]*Session)
	for _, client := range h.GetSubscribers(ch) {
		matched[client.SessionID()] = client
	}
	for _, candidate := range h.matcher.Lookup(ch) {
		sub, ok := candidate.(Subscriber)
		if !ok || sub.Session == nil {
			continue
		}
		matched[sub.Session.SessionID()] = sub.Session
	}
	return matched
}

// NumMatchingSubscribers counts the sessions a publication on ch would reach:
// exact subscribers plus matching wildcard subscribers, deduplicated (the
// real fan-out set). NumSubscribers only reads the exact map — the batching
// threshold checked against it kept wildcard-heavy large channels permanently
// below the threshold and forever unbatched (P1-6③).
func (h *Hub) NumMatchingSubscribers(ch string) int {
	return len(h.mergeMatchingSubscribers(ch))
}

// GetMatchingSubscribers returns exact and wildcard subscribers that match the given channel.
func (h *Hub) GetMatchingSubscribers(ch string) []*Session {
	matched := h.mergeMatchingSubscribers(ch)
	result := make([]*Session, 0, len(matched))
	for _, client := range matched {
		result = append(result, client)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].SessionID() < result[j].SessionID()
	})
	return result
}

// presenceRecipient couples a subscriber client with its subscription's
// ephemeral flag. GetMatchingSubscribers loses the flag, so the presence
// delivery path collects recipients here instead.
type PresenceRecipient struct {
	Client    *Session
	Ephemeral bool
}

// presenceRecipients returns the clients covered by ch — subscribed exactly
// (read from the channel's subShard) or via a matching wildcard pattern
// (matcher lookup) — deduplicated by session ID, together with each
// subscription's ephemeral flag. It deliberately does not use
// mergeMatchingSubscribers: the ephemeral flag must survive the merge (an
// ephemeral exact sub must not hide a tracked wildcard, or the reverse), so
// the accumulation keeps a per-subscription value instead of a session.
func (h *Hub) PresenceRecipients(ch string) []PresenceRecipient {
	recipients := make(map[string]PresenceRecipient)
	add := func(client *Session, ephemeral bool) {
		if client == nil {
			return
		}
		sid := client.SessionID()
		if existing, ok := recipients[sid]; ok {
			// A session covered by any non-ephemeral subscription must
			// receive events. An ephemeral exact sub must not hide a
			// tracked wildcard (or the reverse).
			if existing.Ephemeral && !ephemeral {
				recipients[sid] = PresenceRecipient{Client: client, Ephemeral: false}
			}
			return
		}
		recipients[sid] = PresenceRecipient{Client: client, Ephemeral: ephemeral}
	}

	shard := h.subShards[index(ch, numHubShards)]
	shard.mu.RLock()
	if subs, ok := shard.subs[ch]; ok {
		for _, sub := range subs {
			add(sub.Session, sub.Ephemeral)
		}
	}
	shard.mu.RUnlock()

	for _, candidate := range h.matcher.Lookup(ch) {
		sub, ok := candidate.(Subscriber)
		if !ok {
			continue
		}
		add(sub.Session, sub.Ephemeral)
	}

	result := make([]PresenceRecipient, 0, len(recipients))
	for _, r := range recipients {
		result = append(result, r)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Client.SessionID() < result[j].Client.SessionID()
	})
	return result
}

// LookupSubscriber returns the current subscriber record for a client/channel pair.
func (h *Hub) LookupSubscriber(ch string, c *Session) (Subscriber, bool) {
	if topics.IsWildcard(ch) {
		h.wcSubsMu.Lock()
		defer h.wcSubsMu.Unlock()
		topicSub, ok := h.wcSubs[c.SessionID()+":"+ch]
		if !ok {
			return Subscriber{}, false
		}
		sub, ok := topicSub.Subscriber.(Subscriber)
		return sub, ok
	}

	shard := h.subShards[index(ch, numHubShards)]
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	subscribers, ok := shard.subs[ch]
	if !ok {
		return Subscriber{}, false
	}
	sub, ok := subscribers[c.SessionID()]
	return sub, ok
}

// LookupSession returns a client session by session ID.
// Returns nil if session not found.
func (h *Hub) LookupSession(sessionID string) *Session {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.sessions[sessionID]
}

// SessionsByUser returns a copy of all local client sessions registered under
// (namespace, userID), sorted by session ID. An empty userID always returns an
// empty slice even when the per-user registry contains anonymous connections
// under the empty key: anonymous sessions are never addressable by the
// user-based admin API.
func (h *Hub) SessionsByUser(namespace, userID string) []*Session {
	if userID == "" {
		return nil
	}
	key := userKey(namespace, userID)
	shard := h.connShards[index(key, numHubShards)]
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	sessionIDs, ok := shard.users[key]
	if !ok {
		return nil
	}
	result := make([]*Session, 0, len(sessionIDs))
	for sessionID := range sessionIDs {
		if client, ok := shard.clients[sessionID]; ok {
			result = append(result, client)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].SessionID() < result[j].SessionID()
	})
	return result
}

// DrainAll sends a disconnect to all connected clients and waits for them to close.
func (h *Hub) DrainAll(disconnect Disconnect) {
	h.mu.RLock()
	sessions := make([]*Session, 0, len(h.sessions))
	for _, c := range h.sessions {
		sessions = append(sessions, c)
	}
	h.mu.RUnlock()

	var wg sync.WaitGroup
	for _, c := range sessions {
		wg.Add(1)
		go func(c *Session) {
			defer wg.Done()
			_ = c.Close(disconnect)
		}(c)
	}
	wg.Wait()
}

// ChannelInfo holds channel name and subscriber count for admin queries.
type ChannelInfo struct {
	Name        string
	Subscribers int
}

// GetActiveChannels returns all channels with at least one subscriber, along
// with subscriber counts. Wildcard patterns are not channels (a subscription
// to "chat.*" subscribes the matcher, not a channel), so they are neither
// listed nor counted; the exact-channel counts are already unique per session
// because each shard keys subscribers by session ID.
func (h *Hub) GetActiveChannels() []ChannelInfo {
	counts := make(map[string]int)
	for i := 0; i < numHubShards; i++ {
		shard := h.subShards[i]
		shard.mu.RLock()
		for ch, subs := range shard.subs {
			if len(subs) > 0 {
				counts[ch] = len(subs)
			}
		}
		shard.mu.RUnlock()
	}

	result := make([]ChannelInfo, 0, len(counts))
	for ch, count := range counts {
		if count <= 0 {
			continue
		}
		result = append(result, ChannelInfo{Name: ch, Subscribers: count})
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// PrepareSessionUser atomically moves a session's connShard registration to a
// new (namespace, user) identity, enforcing maxConnsPerUser for the target.
// It backs the cross-user local resume: the limit check and the migration run
// under the shard lock (matching addWithLimit) so a concurrent AddClient
// cannot claim the last slot in between (TOCTOU fix). The sessions map entry
// is untouched: the session pointer stays stable. A same-key call is a no-op.
// On failure nothing is mutated, so the old session stays fully Attached.
func (h *Hub) PrepareSessionUser(sessionID string, c *Session, newNamespace, newUser string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	oldUser := sessionUserKey(c)
	newUserKey := userKey(newNamespace, newUser)
	if oldUser == newUserKey {
		return nil
	}
	oldIdx := index(oldUser, numHubShards)
	newIdx := index(newUserKey, numHubShards)
	if oldIdx == newIdx {
		shard := h.connShards[oldIdx]
		shard.mu.Lock()
		defer shard.mu.Unlock()
		if h.maxConnsPerUser > 0 && len(shard.users[newUserKey]) >= h.maxConnsPerUser {
			return DisconnectConnectionLimit
		}
		if users, ok := shard.users[oldUser]; ok {
			delete(users, sessionID)
			if len(users) == 0 {
				delete(shard.users, oldUser)
			}
		}
		shard.clients[sessionID] = c
		if _, ok := shard.users[newUserKey]; !ok {
			shard.users[newUserKey] = make(map[string]struct{})
		}
		shard.users[newUserKey][sessionID] = struct{}{}
		return nil
	}

	// Different shards: check the target limit first, then move the entry.
	newShard := h.connShards[newIdx]
	newShard.mu.Lock()
	defer newShard.mu.Unlock()
	if h.maxConnsPerUser > 0 && len(newShard.users[newUserKey]) >= h.maxConnsPerUser {
		return DisconnectConnectionLimit
	}
	oldShard := h.connShards[oldIdx]
	oldShard.mu.Lock()
	delete(oldShard.clients, sessionID)
	if users, ok := oldShard.users[oldUser]; ok {
		delete(users, sessionID)
		if len(users) == 0 {
			delete(oldShard.users, oldUser)
		}
	}
	oldShard.mu.Unlock()
	newShard.clients[sessionID] = c
	if _, ok := newShard.users[newUserKey]; !ok {
		newShard.users[newUserKey] = make(map[string]struct{})
	}
	newShard.users[newUserKey][sessionID] = struct{}{}
	return nil
}

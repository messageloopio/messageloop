package runtime

// Broadcast batching (docs/design/2026-10-20-broadcast-batching.md): the
// publicationBatcher sits between the broker handler (serial per channel)
// and the hub fan-out and merges the publications of high-occupancy exact
// channels into one multi-message frame per flush window, dividing the
// per-subscriber enqueue and write-confirm cost by the batch size.
//
// Memory safety contract: every buffer here is bounded (max_messages /
// max_batch_bytes), and "full" means "block the producer" — never drop,
// never buffer without limit. Blocking the delivery worker propagates
// backpressure along the broker's existing chain (worker queue → consumer
// loop → Redis) instead of inventing a new buffering policy; the Redis
// client-output-buffer disconnect + history catch-up remain the ultimate
// relief valve. Transient (offset 0) publications bypass batching entirely.

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/deeplooplabs/messageloop/internal/config"
)

// Batch flush triggers, used as the histogram label. "explicit" is the
// oversize bypass draining the buffer ahead of an unbatchable publication;
// "shutdown" is the final flush on Close.
const (
	batchTriggerDelay     = "delay"
	batchTriggerMessages  = "messages"
	batchTriggerExplicit  = "explicit"
	batchTriggerShutdown  = "shutdown"
	batchCloseWaitTimeout = 2 * time.Second
)

// publicationBatcher dispatches broker handler calls either straight to the
// hub fan-out or into the per-channel accumulator, depending on the
// publication kind, the channel policy, and the local subscriber count.
type publicationBatcher struct {
	settings config.BatchingSettings
	node     *Node

	// Indirection seams for tests; the production constructor wires them to
	// the node's hub. immediate is the unbatched path (today's fan-out),
	// broadcast the batched one.
	immediate func(ch string, pub *Publication) error
	broadcast func(ch string, pubs []*Publication) error
	subCount  func(ch string) int
	policyFor func(ch string) ChannelPolicy

	mu   sync.Mutex
	accs map[string]*channelAccumulator
	done chan struct{}
	wg   sync.WaitGroup
	// closeOnce keeps Close idempotent: a double Shutdown (or a test
	// cleanup after an explicit Close) must not panic on the done channel.
	closeOnce sync.Once
	// closed turns Close into a barrier: once set, Deliver stops buffering
	// (it goes straight to the immediate path) and accumulatorFor refuses to
	// create new accumulators. Without it a delivery arriving between Close
	// and the broker's own shutdown would add a fresh accumulator — and its
	// wg.Add would race the wg.Wait inside Close, which sync.WaitGroup
	// forbids (it panics once a Wait has returned).
	closed atomic.Bool
}

// newPublicationBatcher builds the batcher for a node. The node must have
// its hub set (NewNode does before any Deliver can run).
func newPublicationBatcher(node *Node, settings config.BatchingSettings) *publicationBatcher {
	b := &publicationBatcher{
		settings: settings,
		node:     node,
		accs:     make(map[string]*channelAccumulator),
		done:     make(chan struct{}),
	}
	b.immediate = node.hub.BroadcastPublication
	b.broadcast = node.hub.BroadcastPublications
	// The batching threshold must count the real fan-out set (P1-6③):
	// NumSubscribers reads only the exact-subscription map, so a channel
	// whose subscribers all arrived through a wildcard pattern never
	// reached MinSubscribers and was never batched.
	b.subCount = node.hub.NumMatchingSubscribers
	b.policyFor = node.ChannelPolicy
	return b
}

// Deliver is the broker publication handler entry point. The broker invokes
// it serially per channel, so per-channel state needs no synchronization
// beyond the accumulator's own.
func (b *publicationBatcher) Deliver(ch string, pub *Publication) error {
	// Once the batcher is closing, buffering is off: the accumulators are
	// being drained and no new ones may be created. The immediate path keeps
	// the publication (nothing is dropped); a message that crosses the
	// shutdown boundary can reach the wire ahead of a batch still being
	// broadcast, but the process is exiting and clients recover the gap
	// through history catch-up on resume.
	if b.closed.Load() {
		return b.immediate(ch, pub)
	}
	// Transient publications (presence join/leave, offset 0) keep their
	// low-latency path; they are also not resumable, so batching buys them
	// nothing. immediateOrdered still serializes them against an existing
	// channel batch (P1-6②).
	if pub.Offset == 0 {
		return b.immediateOrdered(ch, pub)
	}
	if !b.enabledFor(ch) {
		return b.immediate(ch, pub)
	}
	// Small channels pay no batching latency: below the threshold the
	// publication goes out immediately and no accumulator exists — but if
	// subscribers just dropped below the threshold while a batch is in
	// flight, the send must wait for that batch (P1-6②).
	if b.subCount(ch) < b.settings.MinSubscribers {
		return b.immediateOrdered(ch, pub)
	}
	// A single publication larger than the budget cannot enter the buffer
	// (it would block forever against the byte cap). Drain and serialize
	// against the channel batch like every other immediate send (P1-6②).
	if len(pub.Payload) > b.settings.MaxBatchBytes {
		return b.immediateOrdered(ch, pub)
	}
	acc := b.accumulatorFor(ch)
	if acc == nil {
		// Close won the race between the closed check above and the lookup.
		return b.immediate(ch, pub)
	}
	return acc.append(pub)
}

// enabledFor resolves the channel policy override; the batcher only exists
// when server.broadcast is configured, so no override means enabled.
func (b *publicationBatcher) enabledFor(ch string) bool {
	if pol := b.policyFor(ch); pol.Batching != nil {
		return *pol.Batching
	}
	return true
}

// lookup returns the channel's accumulator without creating one.
func (b *publicationBatcher) lookup(ch string) *channelAccumulator {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.accs[ch]
}

// accumulatorFor returns the channel's accumulator, creating its flusher
// goroutine on first use. Only channels above the subscriber threshold get
// this far, so the map stays small; idle accumulators reap themselves.
// It returns nil once the batcher is closed: the caller must then take the
// immediate path rather than buffer into an accumulator nobody will drain.
func (b *publicationBatcher) accumulatorFor(ch string) *channelAccumulator {
	b.mu.Lock()
	defer b.mu.Unlock()
	if acc, ok := b.accs[ch]; ok {
		return acc
	}
	// Re-check under b.mu. Close flips closed before it snapshots and waits,
	// so either this Add happens-before that Wait (the mutex orders them) or
	// closed is visible here and we refuse to create the accumulator.
	if b.closed.Load() {
		return nil
	}
	acc := newChannelAccumulator(b, ch)
	b.accs[ch] = acc
	b.wg.Add(1)
	go acc.run()
	return acc
}

// removeAccumulator drops a reaped accumulator; the identity check keeps a
// concurrently recreated entry intact.
func (b *publicationBatcher) removeAccumulator(ch string, acc *channelAccumulator) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.accs[ch] == acc {
		delete(b.accs, ch)
	}
}

// Close stops the batcher and flushes every accumulator one last time. It
// is a barrier, not just a signal: see closed for why the flag is flipped
// before the flushers are stopped.
//
// The wait is bounded: a final flush still fighting the 10s broadcast write
// budget is abandoned, and whatever it carried is recovered by clients
// through history catch-up after the restart — the same semantics as today's
// process exit. The post-wait sweep drains an append that slipped past its
// flusher's shutdown branch; it never broadcasts over an in-flight one (see
// flushAbandoned).
//
// The return value counts channels whose buffered messages were abandoned
// for that reason, so the caller can log them instead of losing the fact
// silently.
func (b *publicationBatcher) Close() int {
	// Flip the flag first: accumulatorFor re-checks it under b.mu, so no
	// wg.Add can land after the wg.Wait below.
	b.closed.Store(true)
	b.closeOnce.Do(func() { close(b.done) })

	// Barrier: the mutex is what makes closed-before-Wait airtight. Any
	// accumulatorFor that already read the old flag finishes its wg.Add
	// before this critical section ends, and every later one observes closed
	// and returns nil — so no Add can overlap the Wait below, which
	// sync.WaitGroup forbids. Snapshotting here is enough: a closed batcher
	// creates no accumulators, so the set can only shrink from now on.
	b.mu.Lock()
	accs := make([]*channelAccumulator, 0, len(b.accs))
	for _, acc := range b.accs {
		accs = append(accs, acc)
	}
	b.mu.Unlock()

	finished := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(batchCloseWaitTimeout):
	}
	abandoned := 0
	for _, acc := range accs {
		if acc.flushAbandoned() {
			abandoned++
		}
	}
	return abandoned
}

// --- metrics helpers (all nil-safe: tests build nodes without metrics) ---

func (b *publicationBatcher) observeBatch(trigger string, messages, bytes int, took time.Duration) {
	if m := b.node.metrics; m != nil {
		m.BroadcastBatchMessages.WithLabelValues(trigger).Observe(float64(messages))
		m.BroadcastBatchFlushSeconds.Observe(took.Seconds())
		m.BroadcastBatchPendingBytes.Sub(float64(bytes))
	}
}

func (b *publicationBatcher) addPending(bytes int) {
	if m := b.node.metrics; m != nil {
		m.BroadcastBatchPendingBytes.Add(float64(bytes))
	}
}

func (b *publicationBatcher) countBackpressure() {
	if m := b.node.metrics; m != nil {
		m.BroadcastBatchBackpressureTotal.Inc()
	}
}

// channelAccumulator buffers publications for one channel until a flush
// trigger fires. Appends happen on the broker's delivery worker (serial per
// channel); the flusher goroutine owns flushing. Double-buffered: the
// flusher swaps out the whole buffer, so appends continue into a fresh one
// while the in-flight batch broadcasts.
type channelAccumulator struct {
	batch *publicationBatcher
	ch    string

	mu         sync.Mutex
	cond       *sync.Cond // "space available" / "closed" / "drained" signal
	buf        []*Publication
	bytes      int
	lastAppend time.Time
	// inFlight counts broadcasts started but not yet returned. The oversize
	// bypass waits on it, not just on an empty buffer: an empty buffer alone
	// would let the immediate send race the drained batch's fan-out (they
	// run on different goroutines), reordering the channel on the wire.
	inFlight int
	closed   bool

	// notify wakes the flusher on the first buffered message (window start)
	// and on threshold crossings; flushNow requests an immediate drain
	// (oversize bypass). Both are cap-1 so append never blocks on them.
	notify   chan struct{}
	flushNow chan struct{}

	// fanoutMu serializes this channel's batched broadcasts against the
	// immediate sends that must be ordered with them (P1-6②): flush takes
	// it around the hub broadcast, immediateDrained takes it around its
	// send, so two fan-outs for one channel can never interleave on the
	// wire. Same-channel Deliver calls are serialized by the broker worker,
	// so no other contention exists on this lock.
	fanoutMu sync.Mutex
}

func newChannelAccumulator(batch *publicationBatcher, ch string) *channelAccumulator {
	a := &channelAccumulator{
		batch:    batch,
		ch:       ch,
		notify:   make(chan struct{}, 1),
		flushNow: make(chan struct{}, 1),
	}
	a.cond = sync.NewCond(&a.mu)
	return a
}

// append buffers pub, blocking while the buffer is at either cap — that
// block is the backpressure contract, not a defect. On a closed accumulator
// (reaped or shutting down) the publication falls through to the immediate
// path so nothing is dropped.
func (a *channelAccumulator) append(pub *Publication) error {
	size := len(pub.Payload)
	a.mu.Lock()
	for !a.closed && (len(a.buf) >= a.batch.settings.MaxMessages || a.bytes+size > a.batch.settings.MaxBatchBytes) {
		a.batch.countBackpressure()
		a.cond.Wait()
	}
	if a.closed {
		a.mu.Unlock()
		return a.batch.immediate(a.ch, pub)
	}
	wasEmpty := len(a.buf) == 0
	a.buf = append(a.buf, pub)
	a.bytes += size
	a.lastAppend = time.Now()
	threshold := len(a.buf) >= a.batch.settings.MaxMessages || a.bytes >= a.batch.settings.MaxBatchBytes
	a.mu.Unlock()

	// The first buffered message starts the flush window; a threshold
	// crossing flushes right away. One signal covers both via the flusher's
	// threshold re-check.
	if wasEmpty || threshold {
		select {
		case a.notify <- struct{}{}:
		default:
		}
	}
	a.batch.addPending(size)
	return nil
}

// flushAndWait requests a drain and blocks until the buffer is empty AND
// the drained batch's broadcast has returned. It backs the oversize bypass:
// the unbatchable publication must neither jump ahead of buffered ones nor
// race their fan-out. Never deadlocks: the flusher never waits on the
// appender.
func (a *channelAccumulator) flushAndWait() {
	a.mu.Lock()
	select {
	case a.flushNow <- struct{}{}:
	default:
	}
	for (len(a.buf) > 0 || a.inFlight > 0) && !a.closed {
		a.cond.Wait()
	}
	a.mu.Unlock()
}

// run is the flusher loop. The timer serves two armed states: with a
// non-empty buffer it is the max_delay flush window; with an empty buffer it
// counts down the idle-reap TTL. A trickle (messages below the threshold)
// therefore still flushes within max_delay of its first message.
func (a *channelAccumulator) run() {
	defer a.batch.wg.Done()
	timer := time.NewTimer(a.batch.settings.IdleReap)
	defer timer.Stop()
	for {
		select {
		case <-a.batch.done:
			a.flush(batchTriggerShutdown)
			a.close()
			return
		case <-a.flushNow:
			a.flush(batchTriggerExplicit)
		case <-a.notify:
			// Threshold crossing flushes now; a first-message signal only
			// starts the window (the re-arm below handles it).
			if a.thresholdReached() {
				a.flush(batchTriggerMessages)
			}
		case <-timer.C:
			a.mu.Lock()
			if len(a.buf) > 0 {
				a.mu.Unlock()
				a.flush(batchTriggerDelay)
			} else {
				// The idle TTL elapsed with nothing buffered. Close under the
				// SAME critical section that observed emptiness (P1-6①): the
				// old unlock-then-reap let a racing append slip past the
				// closed check into a buffer whose flusher then exited
				// without flushing — silent, uncounted loss (Deliver had
				// already reported success). With closed set under the lock,
				// any racing append observes it and falls through to the
				// immediate path, so nothing is dropped.
				a.closeLocked()
				a.mu.Unlock()
				a.batch.removeAccumulator(a.ch, a)
				return
			}
		}

		// Re-arm: window timer when messages are buffered, idle countdown
		// otherwise.
		a.mu.Lock()
		nonEmpty := len(a.buf) > 0
		idle := time.Since(a.lastAppend)
		a.mu.Unlock()
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if nonEmpty {
			timer.Reset(a.batch.settings.MaxDelay)
		} else {
			remain := a.batch.settings.IdleReap - idle
			if remain <= 0 {
				remain = time.Millisecond
			}
			timer.Reset(remain)
		}
	}
}

// thresholdReached reports whether the buffer is at either cap.
func (a *channelAccumulator) thresholdReached() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.buf) >= a.batch.settings.MaxMessages || a.bytes >= a.batch.settings.MaxBatchBytes
}

// flush swaps out the buffered publications and broadcasts them as one
// frame. Delivery errors are logged and counted inside the hub fan-out;
// they never fail the broker handler. inFlight brackets the broadcast so
// flushAndWait observers see the drain, not just the swap. The broadcast
// runs under fanoutMu so it can never interleave with an immediateDrained
// send on the same channel (P1-6②).
func (a *channelAccumulator) flush(trigger string) {
	a.fanoutMu.Lock()
	a.flushUnderFanoutLock(trigger)
	a.fanoutMu.Unlock()
}

// flushUnderFanoutLock is flush's body; the caller holds fanoutMu.
func (a *channelAccumulator) flushUnderFanoutLock(trigger string) {
	a.mu.Lock()
	if len(a.buf) == 0 {
		a.mu.Unlock()
		return
	}
	buf := a.buf
	a.buf = make([]*Publication, 0, 4)
	byteCount := a.bytes
	a.bytes = 0
	a.inFlight++
	a.cond.Broadcast()
	a.mu.Unlock()

	start := time.Now()
	_ = a.batch.broadcast(a.ch, buf)

	a.mu.Lock()
	a.inFlight--
	a.cond.Broadcast()
	a.mu.Unlock()
	a.batch.observeBatch(trigger, len(buf), byteCount, time.Since(start))
}

// flushAbandoned drains what a stopped flusher left buffered, and is the
// only writer Close's sweep may run. It refuses to broadcast while a
// broadcast for this channel is still in flight: two concurrent fan-outs on
// one channel would interleave on the wire — the ordering guarantee the whole
// batching layer is built on — and those messages are recoverable through
// history catch-up anyway. Reports whether messages were left behind.
func (a *channelAccumulator) flushAbandoned() bool {
	a.mu.Lock()
	if len(a.buf) == 0 {
		a.mu.Unlock()
		return false
	}
	if a.inFlight > 0 {
		pending := a.bytes
		a.bytes = 0
		a.buf = nil
		a.mu.Unlock()
		a.batch.addPending(-pending)
		return true
	}
	buf := a.buf
	a.buf = nil
	byteCount := a.bytes
	a.bytes = 0
	a.mu.Unlock()

	start := time.Now()
	_ = a.batch.broadcast(a.ch, buf)
	a.batch.observeBatch(batchTriggerShutdown, len(buf), byteCount, time.Since(start))
	return false
}

// close marks the accumulator closed and wakes everyone: blocked appends
// fall through to the immediate path, flushAndWait returns.
func (a *channelAccumulator) close() {
	a.mu.Lock()
	a.closeLocked()
	a.mu.Unlock()
}

// closeLocked sets closed and wakes waiters; the caller holds a.mu. The
// idle-reap path uses it to make "observed empty" and "closed" atomic
// against a racing append (P1-6①).
func (a *channelAccumulator) closeLocked() {
	a.closed = true
	a.cond.Broadcast()
}

// immediateDrained sends pub unbatched but ordered against this channel's
// batched fan-out (P1-6②): first wait for any in-flight batch and buffered
// messages to drain (the flusher runs freely — waiting while holding
// fanoutMu would deadlock it), then take the fan-out lock, flush any
// leftover the drain let arm ourselves, and only then broadcast. The lock
// guarantees the immediate send and the batch broadcasts never interleave
// on the wire. Same-channel Deliver is serialized by the broker worker, so
// no NEWER publication can sneak between the drain and the send. It returns
// the immediate send's error, like the unbatched path.
func (a *channelAccumulator) immediateDrained(pub *Publication) error {
	a.flushAndWait()
	a.fanoutMu.Lock()
	defer a.fanoutMu.Unlock()
	a.mu.Lock()
	leftover := len(a.buf) > 0 || a.inFlight > 0
	a.mu.Unlock()
	if leftover {
		a.flushUnderFanoutLock(batchTriggerExplicit)
	}
	return a.batch.immediate(a.ch, pub)
}

// immediateOrdered sends pub unbatched, ordered against any existing
// channel accumulator's batched fan-out (P1-6②). Without an accumulator no
// batch broadcast can exist for this channel — creation happens on the same
// serial broker worker as Deliver — so the plain immediate path is safe.
func (b *publicationBatcher) immediateOrdered(ch string, pub *Publication) error {
	if acc := b.lookup(ch); acc != nil {
		return acc.immediateDrained(pub)
	}
	return b.immediate(ch, pub)
}

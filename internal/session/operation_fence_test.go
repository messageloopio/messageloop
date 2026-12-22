package session

import (
	"context"
	"errors"
	"fmt"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/stream"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

type fenceRaceTransport struct {
	blocked    atomic.Bool
	closeCount atomic.Int32
	closeOnce  sync.Once
	writeStart chan struct{}
	closed     chan struct{}
}

func newFenceRaceTransport() *fenceRaceTransport {
	return &fenceRaceTransport{
		writeStart: make(chan struct{}, 1),
		closed:     make(chan struct{}),
	}
}

func (t *fenceRaceTransport) Write([]byte) error {
	if t.blocked.Load() {
		select {
		case t.writeStart <- struct{}{}:
		default:
		}
		<-t.closed
		return errors.New("transport closed")
	}
	select {
	case <-t.closed:
		return errors.New("transport closed")
	default:
		return nil
	}
}

func (t *fenceRaceTransport) WriteMany(data ...[]byte) error {
	for range data {
		if err := t.Write(nil); err != nil {
			return err
		}
	}
	return nil
}

func (t *fenceRaceTransport) Healthy() error {
	select {
	case <-t.closed:
		return errors.New("transport closed")
	default:
		return nil
	}
}

func (t *fenceRaceTransport) Close(Disconnect) error {
	t.closeOnce.Do(func() {
		t.closeCount.Add(1)
		close(t.closed)
	})
	return nil
}

func (t *fenceRaceTransport) RemoteAddr() string { return "127.0.0.1:0" }

func attachFenceRaceSession(t *testing.T, rt Runtime, transport *fenceRaceTransport, sessionID string) *Session {
	t.Helper()
	sess, _, err := NewClient(context.Background(), rt, transport, JSONMarshaler{})
	require.NoError(t, err)
	sess.ForceTestIDs(sessionID, "user-1", "client-1")
	require.NoError(t, rt.AddClient(sess))
	return sess
}

func TestSession_CloseAndFenceConcurrent_NoLeak(t *testing.T) {
	rt := newFakeRuntime()

	run := func(iteration int) {
		transport := newFenceRaceTransport()
		sess := attachFenceRaceSession(t, rt, transport, fmt.Sprintf("sess-close-fence-%d", iteration))
		transport.blocked.Store(true)
		sendDone := make(chan error, 1)
		go func() {
			sendDone <- sess.Send(context.Background(), &clientpb.OutboundMessage{
				Envelope: &clientpb.OutboundMessage_Pong{Pong: &clientpb.Pong{}},
			})
		}()
		select {
		case <-transport.writeStart:
		case <-time.After(2 * time.Second):
			t.Fatal("writer never entered Transport.Write")
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_ = sess.Close(Disconnect{Code: 3500, Reason: "close"})
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = sess.FenceForTakeover(DisconnectStale)
		}()
		close(start)
		wg.Wait()

		select {
		case <-sendDone:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight Send did not return after Close/Fence")
		}
		require.Equal(t, SessionClosed, sess.State())
		require.Equal(t, int32(1), transport.closeCount.Load(), "Close and Fence must close the transport exactly once")
	}

	run(-1)
	baseline := goruntime.NumGoroutine()
	for i := 0; i < 100; i++ {
		run(i)
	}
	require.Eventually(t, func() bool {
		return goruntime.NumGoroutine() <= baseline+4
	}, 3*time.Second, 10*time.Millisecond, "Close/Fence left writer goroutines behind")
}

type failingFenceRuntime struct {
	*fakeRuntime
	restoreCalls atomic.Int32
}

func (r *failingFenceRuntime) RemoveLocalSubscriptionOnly(ch string, s *Session, updateMetrics bool) (bool, error) {
	removed, err := r.fakeRuntime.RemoveLocalSubscriptionOnly(ch, s, updateMetrics)
	if removed {
		return true, errors.New("unsubscribe failed")
	}
	return removed, err
}

func (r *failingFenceRuntime) RestoreLocalSubscription(ctx context.Context, ch string, sub Subscriber) error {
	r.restoreCalls.Add(1)
	return r.fakeRuntime.RestoreLocalSubscription(ctx, ch, sub)
}

func TestSession_FenceForTakeover_CleanupFailureNeverReopens(t *testing.T) {
	rt := &failingFenceRuntime{fakeRuntime: newFakeRuntime()}
	transport := newFenceRaceTransport()
	sess := attachFenceRaceSession(t, rt, transport, "sess-fence-strict")
	require.NoError(t, rt.AddSubscription(context.Background(), "strict.ch", NewSubscriber(sess, false)))

	err := sess.FenceForTakeover(DisconnectStale)
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "unsubscribe failed")
	require.Equal(t, SessionClosed, sess.State(), "a failed ownership fence must remain closed")
	require.Zero(t, rt.restoreCalls.Load(), "ownership fencing must never restore subscriptions")
	require.Nil(t, rt.Hub().LookupSession("sess-fence-strict"))
	_, subscribed := rt.Hub().LookupSubscriber("strict.ch", sess)
	require.False(t, subscribed)
	require.Equal(t, int32(1), transport.closeCount.Load())
}

type publishAckRuntime struct {
	*fakeRuntime
	publishCalls atomic.Int32
}

func (r *publishAckRuntime) PublishForSession(context.Context, string, uint64, string, *stream.Publication) (uint64, error) {
	r.publishCalls.Add(1)
	return 7, nil
}

func (r *publishAckRuntime) PublishTransientForSession(context.Context, string, uint64, string, *stream.Publication) error {
	r.publishCalls.Add(1)
	return nil
}

func TestSession_PublishCommittedAckFailureIsUnknown(t *testing.T) {
	for _, transient := range []bool{false, true} {
		t.Run(map[bool]string{false: "persistent", true: "transient"}[transient], func(t *testing.T) {
			rt := &publishAckRuntime{fakeRuntime: newFakeRuntime()}
			transport := newScriptedTransport()
			transport.unblock()
			transport.writeErr = errors.New("ack write failed")

			sess, _, err := NewClient(context.Background(), rt, transport, JSONMarshaler{})
			require.NoError(t, err)
			sess.ForceTestIDs("sess-publish-ack", "user-1", "client-1")
			sess.SetNamespaceForTest("acme")
			require.NoError(t, rt.AddClient(sess))

			in := &clientpb.InboundMessage{
				Id: "publish-ack-lost",
				Envelope: &clientpb.InboundMessage_Publish{Publish: &clientpb.Publish{
					Channel:   "acme:chat",
					Transient: transient,
					Payload:   &sharedv2.Payload{Data: &sharedv2.Payload_Text{Text: "x"}},
				}},
			}
			err = sess.HandleMessage(context.Background(), in)
			require.ErrorIs(t, err, ErrPublishResultUnknown)
			require.Equal(t, int32(1), rt.publishCalls.Load())
		})
	}
}

package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

// gapNoticesOf decodes every gap_notice envelope captured by the transport.
func gapNoticesOf(t *testing.T, transport *capturingTransport) []*clientpb.GapNotice {
	t.Helper()
	var notices []*clientpb.GapNotice
	for i := 0; i < transport.getMessageCount(); i++ {
		var out clientpb.OutboundMessage
		require.NoError(t, JSONMarshaler{}.Unmarshal(transport.getMessage(i), &out))
		if notice := out.GetGapNotice(); notice != nil {
			notices = append(notices, notice)
		}
	}
	return notices
}

// waitForGapNotices polls until at least want gap notices were captured:
// onGap hands the fan-out to a background goroutine so it never blocks the
// broker's catch-up path.
func waitForGapNotices(t *testing.T, transport *capturingTransport, want int) []*clientpb.GapNotice {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		notices := gapNoticesOf(t, transport)
		if len(notices) >= want {
			return notices
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d gap notices (have %d)", want, len(notices))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestNode_OnGapFansOutGapNotice verifies C6: a catch-up gap on a channel is
// fanned out to every local session covered by it — exact subscribers and
// matching wildcard subscribers — as a GapNotice envelope carrying the
// channel, the wire gap reason, and the last known safe position. Unrelated
// subscribers receive nothing.
func TestNode_OnGapFansOutGapNotice(t *testing.T) {
	ctx := context.Background()
	metrics := NewMetrics(prometheus.NewRegistry())
	node := NewNode(nil)
	node.SetMetrics(metrics)
	require.NoError(t, node.Run(ctx))

	const ch = "gap.room.1"
	_, transportA := connectAndSubscribe(t, node, "client-a", &clientpb.Subscription{Channel: ch})
	_, transportW := connectAndSubscribe(t, node, "client-w", &clientpb.Subscription{Channel: "gap.**"})
	_, transportX := connectAndSubscribe(t, node, "client-x", &clientpb.Subscription{Channel: "other.ch"})
	transportA.messages = nil
	transportW.messages = nil
	transportX.messages = nil

	node.onGap(CatchUpGap{Channel: ch, Reason: HistoryGapMiddle, LastGoodSeq: 2, LastGoodOffset: 12345})

	notices := waitForGapNotices(t, transportA, 1)
	require.Len(t, notices, 1, "the exact subscriber must receive exactly one GapNotice")
	require.Equal(t, ch, notices[0].GetChannel())
	require.Equal(t, sharedv2.GapReason_GAP_REASON_MIDDLE, notices[0].GetGapReason())
	require.Equal(t, uint64(12345), notices[0].GetPosition().GetOffset())
	require.Equal(t, node.streamEpoch(), notices[0].GetPosition().GetStreamEpoch())

	require.Len(t, waitForGapNotices(t, transportW, 1), 1, "a wildcard subscriber covering the channel must receive the notice")
	require.Empty(t, gapNoticesOf(t, transportX), "an unrelated subscriber must not receive the notice")
	require.Zero(t, publicationsOf(t, transportA), "a gap notice is never a publication")
	require.Equal(t, float64(1), testutil.ToFloat64(metrics.LiveGapNoticeTotal.WithLabelValues("middle")))
}

// TestNode_OnGapReplayTruncated verifies C6: a truncated catch-up tail maps
// to GAP_REASON_REPLAY_TRUNCATED, and an unknown last-good offset leaves the
// position offset unset (never 0-means-unknown).
func TestNode_OnGapReplayTruncated(t *testing.T) {
	ctx := context.Background()
	node := NewNode(nil)
	require.NoError(t, node.Run(ctx))

	const ch = "gap.trunc"
	_, transportA := connectAndSubscribe(t, node, "client-a", &clientpb.Subscription{Channel: ch})
	transportA.messages = nil

	node.onGap(CatchUpGap{Channel: ch, Reason: HistoryGapReplayTruncated, LastGoodOffset: 777})

	notices := waitForGapNotices(t, transportA, 1)
	require.Len(t, notices, 1)
	require.Equal(t, sharedv2.GapReason_GAP_REASON_REPLAY_TRUNCATED, notices[0].GetGapReason())
	require.Equal(t, uint64(777), notices[0].GetPosition().GetOffset())

	// An unknown last-good offset stays unset on the wire.
	transportA.messages = nil
	node.onGap(CatchUpGap{Channel: ch, Reason: HistoryGapReplayTruncated})
	notices = waitForGapNotices(t, transportA, 1)
	require.Len(t, notices, 1)
	require.Nil(t, notices[0].GetPosition().Offset, "offset 0 = unknown must stay unset, not wire 0")
}

// TestNode_OnGapDoesNotBlockCaller pins P2-3: the gap handler runs on the
// broker's catch-up consumer goroutine, and Send waits for the writer's write
// confirmation. A subscriber parked in a blocked write must therefore not
// delay onGap's return — otherwise one slow client stalls live consumption
// for every channel on the node (and the Redis consumer starts dropping from
// its bounded buffer).
func TestNode_OnGapDoesNotBlockCaller(t *testing.T) {
	ctx := context.Background()
	node := NewNode(nil)
	require.NoError(t, node.Run(ctx))

	transport := &blockingTransport{release: make(chan struct{})}
	// Connect and subscribe before blocking writes: the handshake acks go
	// through the same transport.
	client, _, err := NewClient(ctx, node, transport, JSONMarshaler{})
	require.NoError(t, err)
	require.NoError(t, client.HandleMessage(ctx, &clientpb.InboundMessage{
		Id:       "connect-slow",
		Envelope: &clientpb.InboundMessage_Connect{Connect: &clientpb.Connect{Version: testProtocolVersion, ClientId: "slow"}},
	}))
	require.NoError(t, client.HandleMessage(ctx, &clientpb.InboundMessage{
		Id: "subscribe-slow",
		Envelope: &clientpb.InboundMessage_Subscribe{Subscribe: &clientpb.Subscribe{
			Subscriptions: []*clientpb.Subscription{{Channel: "gap.slow"}},
		}},
	}))

	// From here on every write parks until release.
	transport.mu.Lock()
	transport.block = true
	transport.mu.Unlock()

	returned := make(chan struct{})
	go func() {
		node.onGap(CatchUpGap{Channel: "gap.slow", Reason: HistoryGapMiddle, LastGoodOffset: 9})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		close(transport.release)
		t.Fatal("onGap blocked on a slow subscriber; it must hand the fan-out off")
	}

	close(transport.release)
}

// TestNode_OnGapNoLocalSubscribers verifies C6: with no local subscribers the
// notice is neither sent nor counted (the broker's internal gap counter is
// unaffected and already ran).
func TestNode_OnGapNoLocalSubscribers(t *testing.T) {
	ctx := context.Background()
	metrics := NewMetrics(prometheus.NewRegistry())
	node := NewNode(nil)
	node.SetMetrics(metrics)
	require.NoError(t, node.Run(ctx))

	_, transportX := connectAndSubscribe(t, node, "client-x", &clientpb.Subscription{Channel: "other.ch"})
	transportX.messages = nil

	node.onGap(CatchUpGap{Channel: "gap.nobody", Reason: HistoryGapMiddle, LastGoodSeq: 1, LastGoodOffset: 1})

	require.Empty(t, gapNoticesOf(t, transportX))
	require.Equal(t, float64(0), testutil.ToFloat64(metrics.LiveGapNoticeTotal.WithLabelValues("middle")),
		"no fan-out, no notice metric")
}

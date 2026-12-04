package runtime

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/metrics"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

// TestClient_Connect_RecoveryFromStaleEpochCursorRestarts pins the P0-3
// server fix: a non-resume connect whose cursor carries a previous
// generation's stream epoch must restart recovery from the beginning and
// report the epoch reset — not slice the new generation's re-numbered
// history at the stale offset while the wire claims a clean catch-up. The
// Server API path rejects such positions and the resume path restarts from
// scratch; this closes the client recovery path to the same contract.
func TestClient_Connect_RecoveryFromStaleEpochCursorRestarts(t *testing.T) {
	ctx := context.Background()

	node := NewNode(nil)
	node.SetBroker(&fakeEpochHistoryBroker{
		epoch: "v2",
		pubs: []*Publication{
			{Channel: "epoch-ch", Offset: 1, Payload: []byte("m1")},
			{Channel: "epoch-ch", Offset: 2, Payload: []byte("m2")},
			{Channel: "epoch-ch", Offset: 3, Payload: []byte("m3")},
			{Channel: "epoch-ch", Offset: 4, Payload: []byte("m4")},
			{Channel: "epoch-ch", Offset: 5, Payload: []byte("m5")},
		},
	})
	_ = node.Run(ctx)

	transport := &capturingTransport{}
	client, _, err := NewClient(ctx, node, transport, JSONMarshaler{})
	require.NoError(t, err)

	msg := &clientpb.InboundMessage{
		Id: "msg-1",
		Envelope: &clientpb.InboundMessage_Connect{
			Connect: &clientpb.Connect{
				Version:  testProtocolVersion,
				ClientId: "client-1",
				Subscriptions: []*clientpb.Subscription{
					// The client cached {v1, 3} from before the broker
					// restart; generation v2 renumbered its history.
					{Channel: "epoch-ch", Recover: true, Cursor: cursorOf("v1", 3)},
				},
			},
		},
	}
	require.NoError(t, client.HandleMessage(ctx, msg))

	msgs := outboundMessages(t, transport)
	replays := publicationOffsets(replayPublications(msgs))
	assert.Equal(t, []uint64{1, 2, 3, 4, 5}, replays,
		"a stale-generation cursor must restart recovery from the beginning")

	completes := recoverCompletes(msgs)
	require.Len(t, completes, 1)
	complete := completes[0]
	require.True(t, complete.GetGap(), "the epoch reset must surface as a gap")
	assert.Equal(t, sharedv2.GapReason_GAP_REASON_EPOCH_RESET, complete.GetGapReason())
	assert.False(t, complete.GetTruncated(), "a partial replay of the new generation has no further pages")
}

// TestRecovery_EpochResetFullBatchReportsTruncated pins the second P0-3
// server fix: an epoch reset that fills the recovery batch must report
// truncated (the rest of the new generation is still unreplayed) and the
// recovery metric must label the attempt epoch_reset — not truncated=false
// plus a result="ok" counter while the wire says gap=true.
func TestRecovery_EpochResetFullBatchReportsTruncated(t *testing.T) {
	ctx := context.Background()
	const total = MaxRecoveredPublications + 200

	node := NewNode(nil)
	node.SetBroker(&fakeEpochHistoryBroker{
		epoch: "v2",
		pubs:  makeOffsetPubs(1, total),
	})
	m := metrics.NewMetrics(prometheus.NewRegistry())
	node.SetMetrics(m)
	_ = node.Run(ctx)
	defer node.Shutdown()

	transport := &capturingTransport{}
	client, _, err := NewClient(ctx, node, transport, JSONMarshaler{})
	require.NoError(t, err)
	require.NoError(t, client.HandleMessage(ctx, &clientpb.InboundMessage{
		Id:       "connect",
		Envelope: &clientpb.InboundMessage_Connect{Connect: &clientpb.Connect{Version: testProtocolVersion, ClientId: "client-1"}},
	}))
	sent := transport.getMessageCount()

	// Resume whose snapshot epoch differs from the broker epoch: epochReset.
	sub := &clientpb.Subscription{Channel: "dev:epoch.reset", Recover: true, Cursor: cursorOf("stale-epoch", 5)}
	snapshot := &ClusterSessionSnapshot{
		SessionID:      client.SessionID(),
		ChannelOffsets: map[string]uint64{"dev:epoch.reset": 5},
		BrokerEpoch:    "stale-epoch",
	}
	res := node.recoverSubscription(ctx, client, &clientpb.InboundMessage{Id: "sub"}, sub, snapshot, newRecoverQuota(), "connect")

	msgs := outboundMessages(t, transport)[sent:]
	completes := recoverCompletes(msgs)
	require.Len(t, completes, 1)
	require.True(t, completes[0].GetTruncated(),
		"an epoch reset that filled the batch must report truncated so the client can page from the echoed position")
	require.True(t, completes[0].GetGap())
	assert.Equal(t, sharedv2.GapReason_GAP_REASON_EPOCH_RESET, completes[0].GetGapReason())
	assert.Len(t, replayPublications(msgs), MaxRecoveredPublications)

	assert.Equal(t, "truncated", res.Status.String())
	require.Equal(t, float64(1), testutil.ToFloat64(m.RecoveryTotal.WithLabelValues("connect", "truncated")),
		"a full-batch epoch reset counts as truncated")
	require.Equal(t, float64(0), testutil.ToFloat64(m.RecoveryTotal.WithLabelValues("connect", "ok")),
		"a full-batch epoch reset must never count as ok")
}

// TestRecovery_EpochResetPartialBatchGetsOwnLabel pins the metric side of
// P0-3: an epoch reset that serves fewer than the batch cap keeps its own
// RecoverEpochReset status and result label. Before the fix the metric
// switch had no epoch_reset branch, so these attempts incremented
// recovery_total{result="ok"} while the wire said gap=true.
func TestRecovery_EpochResetPartialBatchGetsOwnLabel(t *testing.T) {
	ctx := context.Background()

	node := NewNode(nil)
	node.SetBroker(&fakeEpochHistoryBroker{
		epoch: "v2",
		pubs:  makeOffsetPubs(1, 5),
	})
	m := metrics.NewMetrics(prometheus.NewRegistry())
	node.SetMetrics(m)
	_ = node.Run(ctx)
	defer node.Shutdown()

	transport := &capturingTransport{}
	client, _, err := NewClient(ctx, node, transport, JSONMarshaler{})
	require.NoError(t, err)
	require.NoError(t, client.HandleMessage(ctx, &clientpb.InboundMessage{
		Id:       "connect",
		Envelope: &clientpb.InboundMessage_Connect{Connect: &clientpb.Connect{Version: testProtocolVersion, ClientId: "client-1"}},
	}))
	sent := transport.getMessageCount()

	sub := &clientpb.Subscription{Channel: "dev:epoch.partial", Recover: true, Cursor: cursorOf("stale-epoch", 3)}
	snapshot := &ClusterSessionSnapshot{
		SessionID:      client.SessionID(),
		ChannelOffsets: map[string]uint64{"dev:epoch.partial": 3},
		BrokerEpoch:    "stale-epoch",
	}
	res := node.recoverSubscription(ctx, client, &clientpb.InboundMessage{Id: "sub"}, sub, snapshot, newRecoverQuota(), "connect")

	msgs := outboundMessages(t, transport)[sent:]
	completes := recoverCompletes(msgs)
	require.Len(t, completes, 1)
	require.True(t, completes[0].GetGap())
	assert.Equal(t, sharedv2.GapReason_GAP_REASON_EPOCH_RESET, completes[0].GetGapReason())
	assert.False(t, completes[0].GetTruncated(), "a partial batch has no further pages")

	assert.Equal(t, "epoch_reset", res.Status.String())
	require.Equal(t, float64(1), testutil.ToFloat64(m.RecoveryTotal.WithLabelValues("connect", "epoch_reset")),
		"the epoch-reset recovery must carry its own result label, not ok")
}

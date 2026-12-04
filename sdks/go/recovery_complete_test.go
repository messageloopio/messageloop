package messageloopgo

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

// TestSDK_OnRecoveryComplete pins the P0-3 SDK fix: the RecoverComplete
// outcome (truncated/gap/gap_reason) is surfaced to the application via
// OnRecoveryComplete while the cursor write-back keeps its existing
// semantics. Before the fix both signals were silently discarded, so a
// recovery that did not prove coverage was invisible to the application and
// the cursor advanced as if it had.
func TestSDK_OnRecoveryComplete(t *testing.T) {
	trans := newFakeTransport()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := newClient(ctx, cancel, trans, defaultOptions())

	got := make(chan RecoveryComplete, 4)
	c.OnRecoveryComplete(func(info RecoveryComplete) { got <- info })

	// Full batch: truncated, no gap.
	c.handleMessage(&clientpb.OutboundMessage{
		Envelope: &clientpb.OutboundMessage_RecoverComplete{
			RecoverComplete: &clientpb.RecoverComplete{
				Channel:   "chat.a",
				Position:  Position("ep-1", 100),
				Truncated: true,
			},
		},
	}, 0)

	select {
	case info := <-got:
		require.Equal(t, "chat.a", info.Channel)
		require.True(t, info.Truncated)
		require.False(t, info.Gap)
		require.Equal(t, uint64(100), info.Offset)
		require.True(t, info.OffsetSet)
		require.Equal(t, "ep-1", info.StreamEpoch)
	case <-time.After(2 * time.Second):
		t.Fatal("OnRecoveryComplete was not called for the truncated recovery")
	}

	// Epoch reset: gap with the wire reason, not truncated (partial batch).
	c.handleMessage(&clientpb.OutboundMessage{
		Envelope: &clientpb.OutboundMessage_RecoverComplete{
			RecoverComplete: &clientpb.RecoverComplete{
				Channel:   "chat.b",
				Position:  Position("ep-2", 5),
				Gap:       true,
				GapReason: sharedv2.GapReason_GAP_REASON_EPOCH_RESET,
			},
		},
	}, 0)

	select {
	case info := <-got:
		require.Equal(t, "chat.b", info.Channel)
		require.True(t, info.Gap)
		require.Equal(t, sharedv2.GapReason_GAP_REASON_EPOCH_RESET, info.GapReason)
		require.False(t, info.Truncated)
	case <-time.After(2 * time.Second):
		t.Fatal("OnRecoveryComplete was not called for the epoch-reset recovery")
	}

	// The cursor write-back semantics are unchanged: the echoed position
	// advances the cursor for the next reconnect.
	c.offsetMu.RLock()
	require.Equal(t, uint64(100), c.channelOffsets["chat.a"])
	require.Equal(t, uint64(5), c.channelOffsets["chat.b"])
	c.offsetMu.RUnlock()

	// An unset position never creates a cursor (existing contract).
	c.handleMessage(&clientpb.OutboundMessage{
		Envelope: &clientpb.OutboundMessage_RecoverComplete{
			RecoverComplete: &clientpb.RecoverComplete{Channel: "chat.c"},
		},
	}, 0)
	select {
	case info := <-got:
		require.Equal(t, "chat.c", info.Channel)
		require.False(t, info.OffsetSet)
	case <-time.After(2 * time.Second):
		t.Fatal("OnRecoveryComplete was not called for the unset-position recovery")
	}
	c.offsetMu.RLock()
	_, exists := c.channelOffsets["chat.c"]
	c.offsetMu.RUnlock()
	require.False(t, exists, "an unset position must not create a cursor")
}

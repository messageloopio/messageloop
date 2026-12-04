package messageloopgo

import (
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

// GapNotice is a server notification that reconnect catch-up detected a hole
// in a channel's delivery (C6): a middle hole (dense-seq discontinuity) or a
// truncated replay tail. It is a notification only — it never enters the
// message stream, never advances the per-channel cursor, and carries the
// last known safe position so the client can recover on its own.
type GapNotice struct {
	// Channel is the exact channel the gap was detected on.
	Channel string
	// GapReason is the wire gap reason (e.g. GAP_REASON_MIDDLE,
	// GAP_REASON_REPLAY_TRUNCATED).
	GapReason sharedv2.GapReason
	// StreamEpoch is the broker epoch of Position.
	StreamEpoch string
	// Offset is the last known safe position; OffsetSet reports whether the
	// server knew one (unknown positions carry no offset, never 0).
	Offset    uint64
	OffsetSet bool
}

// gapNoticeFromPB converts a protocol GapNotice to the SDK type.
func gapNoticeFromPB(n *clientpb.GapNotice) GapNotice {
	out := GapNotice{
		Channel:     n.GetChannel(),
		GapReason:   n.GetGapReason(),
		StreamEpoch: n.GetPosition().GetStreamEpoch(),
	}
	if off, set := posOffset(n.GetPosition()); set {
		out.Offset = off
		out.OffsetSet = true
	}
	return out
}

// RecoveryComplete reports the per-channel outcome the server echoed in one
// RecoverComplete envelope after replaying a channel's recovery (P0-3).
// Both SDKs previously discarded the truncated/gap/gap_reason signals,
// leaving an application no way to learn that a recovery did not prove full
// coverage — the cursor still advanced to the server-echoed position, which
// turned a discoverable gap into an invisible one.
//
// Semantics (docs/protocol.md, Recovery):
//   - Truncated: the batch hit the recovery cap — more pages may be fetched
//     with another recover request from Offset.
//   - Gap + GapReason: the replayed range is the newest contiguous run the
//     server could serve (HEAD_TRIMMED / EMPTY_EXPIRED / EPOCH_RESET); full
//     channel coverage is not proven. An epoch reset that filled the batch
//     reports both (Gap and Truncated).
type RecoveryComplete struct {
	// Channel is the recovered channel.
	Channel string
	// Truncated reports that the batch hit the recovery cap.
	Truncated bool
	// Gap reports a history gap; coverage is not proven.
	Gap bool
	// GapReason is the wire gap reason (e.g. GAP_REASON_HEAD_TRIMMED,
	// GAP_REASON_EPOCH_RESET).
	GapReason sharedv2.GapReason
	// StreamEpoch is the broker epoch of the echoed position.
	StreamEpoch string
	// Offset is the authoritative cursor the server echoed; OffsetSet
	// reports whether the server set one (a deliberately unset position is
	// never treated as 0).
	Offset    uint64
	OffsetSet bool
}

// recoveryCompleteFromPB converts a protocol RecoverComplete to the SDK type.
func recoveryCompleteFromPB(complete *clientpb.RecoverComplete) RecoveryComplete {
	out := RecoveryComplete{
		Channel:     complete.GetChannel(),
		Truncated:   complete.GetTruncated(),
		Gap:         complete.GetGap(),
		GapReason:   complete.GetGapReason(),
		StreamEpoch: complete.GetPosition().GetStreamEpoch(),
	}
	if off, set := posOffset(complete.GetPosition()); set {
		out.Offset = off
		out.OffsetSet = true
	}
	return out
}

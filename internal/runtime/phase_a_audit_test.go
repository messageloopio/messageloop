package runtime

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	clusterpkg "github.com/messageloopio/messageloop/internal/cluster"
)

type auditLeaseDirectory struct {
	noopSessionDirectory
	lease *clusterpkg.ClusterSessionLease
	calls int
}

func (d *auditLeaseDirectory) GetSessionLease(context.Context, string) (*clusterpkg.ClusterSessionLease, error) {
	d.calls++
	if d.lease == nil {
		return nil, nil
	}
	copied := *d.lease
	return &copied, nil
}

type auditOccupancyBroker struct {
	Broker
	mu     sync.Mutex
	events []OccupancyEvent
}

func (b *auditOccupancyBroker) PublishOccupancy(_ string, evt OccupancyEvent) error {
	b.mu.Lock()
	b.events = append(b.events, evt)
	b.mu.Unlock()
	return nil
}

func TestAudit_StalePresenceLeaveIgnoresNewOwnerLease(t *testing.T) {
	ctx := context.Background()
	const (
		channel   = "audit.presence.ch"
		sessionID = "sess-audit-presence"
		userID    = "user-1"
	)

	directory := &auditLeaseDirectory{lease: &clusterpkg.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-b",
		IncarnationID: "inc-b",
		LeaseVersion:  2,
	}}
	node := NewNode(nil)
	cluster, err := NewCluster(ClusterOptions{
		Enabled:       true,
		NodeID:        "node-a",
		IncarnationID: "inc-a",
		Backend:       "redis",
	}, ClusterDependencies{SessionDirectory: directory})
	require.NoError(t, err)
	node.SetCluster(cluster)

	broker := &auditOccupancyBroker{Broker: node.broker}
	node.broker = broker

	require.NoError(t, node.presence.Add(ctx, channel, &PresenceInfo{
		ClientID:  sessionID,
		SessionID: sessionID,
		UserID:    userID,
	}))

	node.presenceLeave(ctx, channel, sessionID, userID, false)

	present, err := node.presence.Get(ctx, channel)
	require.NoError(t, err)
	require.NotContains(t, present, sessionID,
		"stale presence leave removes the new owner's presence entry")
	require.Zero(t, directory.calls,
		"presence leave never consults the session ownership directory")
	require.Len(t, broker.events, 1, "stale presence leave emits an occupancy event")
	require.Equal(t, PresenceActionLeave, broker.events[0].Event.GetAction())
}

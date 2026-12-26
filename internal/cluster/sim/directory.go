package sim

import (
	"context"
	"sync"
	"time"

	"github.com/deeplooplabs/messageloop/internal/cluster"
)

// Directory is the simulator's authoritative in-memory session directory: one
// instance is shared by every node in a World, exactly like the Redis
// directory in production. It implements cluster.SessionDirectory plus
// the lease listers the repairer needs (ClusterSessionLeaseLister and
// ClusterNodeLeaseLister).
//
// CompareAndSwapSessionLease uses the production equality predicate
// (SessionID, NodeID, IncarnationID, LeaseVersion — see fakeLeaseEqual and
// the production Lua compareAndSwapSessionLeaseScript) and performs the
// check and the swap atomically under one lock, so two concurrent CAS(nil)
// claims have exactly one winner.
// There is deliberately no unconditional Put: every lease write goes through
// the CAS, like the production hot paths.
type Directory struct {
	mu sync.Mutex

	sessionLeases map[string]*cluster.ClusterSessionLease
	sessionEpochs map[string]uint64
	snapshots     map[string]*cluster.ClusterSessionSnapshot
	nodeLeases    map[nodeIncarnation]*cluster.ClusterNodeLease
	users         map[string]map[string]struct{}

	// deletedSessionLeases records every DeleteSessionLease call, in order,
	// so tests can assert that a fenced node never unbound the new owner.
	deletedSessionLeases []string
}

type nodeIncarnation struct {
	nodeID        string
	incarnationID string
}

// NewDirectory returns an empty shared Directory.
func NewDirectory() *Directory {
	return &Directory{
		sessionLeases: make(map[string]*cluster.ClusterSessionLease),
		sessionEpochs: make(map[string]uint64),
		snapshots:     make(map[string]*cluster.ClusterSessionSnapshot),
		nodeLeases:    make(map[nodeIncarnation]*cluster.ClusterNodeLease),
		users:         make(map[string]map[string]struct{}),
	}
}

func (d *Directory) Start(context.Context) error    { return nil }
func (d *Directory) Shutdown(context.Context) error { return nil }

// NextSessionEpoch reserves one persistent epoch for sessionID. Like the
// Redis directory, normal CAS operations allocate inline; the counter is not
// cleared by DeleteSessionLease.
func (d *Directory) NextSessionEpoch(_ context.Context, sessionID string) (uint64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessionEpochs[sessionID]++
	return d.sessionEpochs[sessionID], nil
}

// PutNodeLease stores the node liveness record under (NodeID, IncarnationID).
func (d *Directory) PutNodeLease(_ context.Context, lease *cluster.ClusterNodeLease, _ time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	copy := *lease
	d.nodeLeases[nodeIncarnation{nodeID: lease.NodeID, incarnationID: lease.IncarnationID}] = &copy
	return nil
}

// GetNodeLease returns the stored node lease, or nil when absent.
func (d *Directory) GetNodeLease(_ context.Context, nodeID, incarnationID string) (*cluster.ClusterNodeLease, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	lease := d.nodeLeases[nodeIncarnation{nodeID: nodeID, incarnationID: incarnationID}]
	if lease == nil {
		return nil, nil
	}
	copy := *lease
	return &copy, nil
}

// DeleteNodeLease drops a node liveness record. It is a fixture helper (the
// production SessionDirectory interface has no node-lease delete: records
// expire by TTL) used to script a dead node without waiting out the TTL.
func (d *Directory) DeleteNodeLease(nodeID, incarnationID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.nodeLeases, nodeIncarnation{nodeID: nodeID, incarnationID: incarnationID})
}

// ListNodeLeases enumerates every stored node lease (ClusterNodeLeaseLister).
func (d *Directory) ListNodeLeases(context.Context) ([]*cluster.ClusterNodeLease, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	leases := make([]*cluster.ClusterNodeLease, 0, len(d.nodeLeases))
	for _, lease := range d.nodeLeases {
		copy := *lease
		leases = append(leases, &copy)
	}
	return leases, nil
}

// CompareAndSwapSessionLease atomically swaps the session lease when the
// current record equals expected on the fencing fields (SessionID, NodeID,
// IncarnationID, LeaseVersion). expected == nil matches an absent record
// (first registration). A failed compare leaves the stored lease untouched.
func (d *Directory) CompareAndSwapSessionLease(_ context.Context, expected, desired *cluster.ClusterSessionLease, _ time.Duration) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	current := d.sessionLeases[desired.SessionID]
	if !leaseEqual(current, expected) {
		return false, nil
	}
	d.allocateEpochLocked(current, expected, desired)
	copy := *desired
	d.sessionLeases[desired.SessionID] = &copy
	return true, nil
}

// CompareAndSwapSessionState implements the optional atomic lease+snapshot
// write (SessionStateCompareAndSwapper, PR-KA-D10 §1.2): the four-field
// compare, the lease swap and the snapshot store commit under the same lock,
// so a failed compare leaves both records untouched.
func (d *Directory) CompareAndSwapSessionState(_ context.Context, expected, desired *cluster.ClusterSessionLease, snapshot *cluster.ClusterSessionSnapshot, _, _ time.Duration) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	current := d.sessionLeases[desired.SessionID]
	if !leaseEqual(current, expected) {
		return false, nil
	}
	d.allocateEpochLocked(current, expected, desired)
	leaseCopy := *desired
	d.sessionLeases[desired.SessionID] = &leaseCopy
	if snapshot != nil {
		d.snapshots[snapshot.SessionID] = copySnapshot(snapshot)
	}
	return true, nil
}

// allocateEpochLocked mirrors the Redis directory's persistent epoch
// counter: a same-fence refresh keeps the existing version, while every
// ownership change (including rollback, expiry, deletion and recreation)
// allocates a strictly larger version. sessionEpochs is intentionally not
// cleared by DeleteSessionLease.
func (d *Directory) allocateEpochLocked(current, expected, desired *cluster.ClusterSessionLease) {
	if current != nil && expected != nil &&
		current.NodeID == desired.NodeID &&
		current.IncarnationID == desired.IncarnationID &&
		desired.LeaseVersion == expected.LeaseVersion {
		return
	}
	floor := desired.LeaseVersion
	if floor < 1 {
		floor = 1
	}
	if current != nil && current.LeaseVersion+1 > floor {
		floor = current.LeaseVersion + 1
	}
	if d.sessionEpochs[desired.SessionID]+1 > floor {
		floor = d.sessionEpochs[desired.SessionID] + 1
	}
	d.sessionEpochs[desired.SessionID] = floor
	desired.LeaseVersion = floor
}

// leaseEqual mirrors the production lease comparison: only the fencing
// fields (SessionID, NodeID, IncarnationID, LeaseVersion) participate.
func leaseEqual(current, expected *cluster.ClusterSessionLease) bool {
	if current == nil || expected == nil {
		return current == nil && expected == nil
	}
	return current.SessionID == expected.SessionID &&
		current.NodeID == expected.NodeID &&
		current.IncarnationID == expected.IncarnationID &&
		current.LeaseVersion == expected.LeaseVersion
}

// GetSessionLease returns the stored session lease, or nil when absent.
func (d *Directory) GetSessionLease(_ context.Context, sessionID string) (*cluster.ClusterSessionLease, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	lease := d.sessionLeases[sessionID]
	if lease == nil {
		return nil, nil
	}
	copy := *lease
	return &copy, nil
}

// DeleteSessionLease drops the session lease and, like the Redis directory,
// syncs the user index: a lease with a UserID is removed from that user's
// session set.
func (d *Directory) DeleteSessionLease(_ context.Context, sessionID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if lease := d.sessionLeases[sessionID]; lease != nil && lease.UserID != "" {
		d.removeUserSessionLocked(lease.Namespace, lease.UserID, sessionID)
	}
	delete(d.sessionLeases, sessionID)
	d.deletedSessionLeases = append(d.deletedSessionLeases, sessionID)
	return nil
}

// DeletedSessionLeases returns the session IDs passed to DeleteSessionLease,
// in call order. Tests use it to prove a fenced node never unbound the new
// owner's lease.
func (d *Directory) DeletedSessionLeases() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.deletedSessionLeases...)
}

// DeleteSessionLeaseIfOwner implements SessionLeaseOwnerDeleter with the same
// compare-and-delete semantics as the Redis Lua script: the owner compare and
// the delete commit under the directory lock, so a lease re-owned between a
// caller's stale read and this call is never deleted, and a mismatching owner
// leaves the stored lease untouched.
func (d *Directory) DeleteSessionLeaseIfOwner(_ context.Context, sessionID, nodeID, incarnationID string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	lease := d.sessionLeases[sessionID]
	if lease == nil || lease.NodeID != nodeID || lease.IncarnationID != incarnationID {
		return false, nil
	}
	if lease.UserID != "" {
		d.removeUserSessionLocked(lease.Namespace, lease.UserID, sessionID)
	}
	delete(d.sessionLeases, sessionID)
	d.deletedSessionLeases = append(d.deletedSessionLeases, sessionID)
	return true, nil
}

// ListSessionLeases enumerates every stored session lease
// (ClusterSessionLeaseLister).
func (d *Directory) ListSessionLeases(context.Context) ([]*cluster.ClusterSessionLease, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	leases := make([]*cluster.ClusterSessionLease, 0, len(d.sessionLeases))
	for _, lease := range d.sessionLeases {
		copy := *lease
		leases = append(leases, &copy)
	}
	return leases, nil
}

// PutSessionSnapshot stores the resumable session state under SessionID.
func (d *Directory) PutSessionSnapshot(_ context.Context, snapshot *cluster.ClusterSessionSnapshot, _ time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.snapshots[snapshot.SessionID] = copySnapshot(snapshot)
	return nil
}

// GetSessionSnapshot returns the stored snapshot, or nil when absent.
func (d *Directory) GetSessionSnapshot(_ context.Context, sessionID string) (*cluster.ClusterSessionSnapshot, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	snapshot := d.snapshots[sessionID]
	if snapshot == nil {
		return nil, nil
	}
	return copySnapshot(snapshot), nil
}

// DeleteSessionSnapshot drops the stored snapshot.
func (d *Directory) DeleteSessionSnapshot(_ context.Context, sessionID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.snapshots, sessionID)
	return nil
}

// copySnapshot deep-copies the mutable slices/maps so stored state is never
// aliased with caller state.
func copySnapshot(snapshot *cluster.ClusterSessionSnapshot) *cluster.ClusterSessionSnapshot {
	copy := *snapshot
	copy.Subscriptions = append([]cluster.ClusterSubscriptionSnapshot(nil), snapshot.Subscriptions...)
	if snapshot.ChannelOffsets != nil {
		copy.ChannelOffsets = make(map[string]uint64, len(snapshot.ChannelOffsets))
		for channel, offset := range snapshot.ChannelOffsets {
			copy.ChannelOffsets[channel] = offset
		}
	}
	if snapshot.AuthContext != nil {
		copy.AuthContext = make(map[string]string, len(snapshot.AuthContext))
		for key, value := range snapshot.AuthContext {
			copy.AuthContext[key] = value
		}
	}
	return &copy
}

// AddUserSession records that sessionID currently belongs to (namespace,
// userID). Empty user IDs never enter the index.
func (d *Directory) AddUserSession(_ context.Context, namespace, userID, sessionID string, _ time.Duration) error {
	if userID == "" || sessionID == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	key := userIndexKey(namespace, userID)
	sessions := d.users[key]
	if sessions == nil {
		sessions = make(map[string]struct{})
		d.users[key] = sessions
	}
	sessions[sessionID] = struct{}{}
	return nil
}

// RemoveUserSession drops a session's membership from a (namespace, user)
// index.
func (d *Directory) RemoveUserSession(_ context.Context, namespace, userID, sessionID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removeUserSessionLocked(namespace, userID, sessionID)
	return nil
}

func (d *Directory) removeUserSessionLocked(namespace, userID, sessionID string) {
	key := userIndexKey(namespace, userID)
	sessions := d.users[key]
	if sessions == nil {
		return
	}
	delete(sessions, sessionID)
	if len(sessions) == 0 {
		delete(d.users, key)
	}
}

// ListUserSessions returns the indexed session IDs of (namespace, userID) (a
// hint, never authoritative).
func (d *Directory) ListUserSessions(_ context.Context, namespace, userID string) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sessions := d.users[userIndexKey(namespace, userID)]
	result := make([]string, 0, len(sessions))
	for sessionID := range sessions {
		result = append(result, sessionID)
	}
	return result, nil
}

// userIndexKey composes the in-memory user index key for a (namespace, user)
// pair; the NUL separator keeps the pair unambiguous.
func userIndexKey(namespace, userID string) string {
	return namespace + "\x00" + userID
}

var (
	_ cluster.SessionDirectory              = (*Directory)(nil)
	_ cluster.SessionStateCompareAndSwapper = (*Directory)(nil)
	_ cluster.SessionLeaseOwnerDeleter      = (*Directory)(nil)
	_ cluster.ClusterSessionLeaseLister     = (*Directory)(nil)
	_ cluster.ClusterNodeLeaseLister        = (*Directory)(nil)
	_ cluster.SessionLeaseVersionAllocator  = (*Directory)(nil)
)

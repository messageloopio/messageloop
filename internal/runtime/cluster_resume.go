package runtime

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lynxland/x/log"

	"github.com/messageloopio/messageloop/pkg/topics"
)

const (
	clusterCommandMetaNewNodeID        = "new_node_id"
	clusterCommandMetaNewIncarnationID = "new_incarnation_id"

	// clusterProjectionAdjustTimeout bounds each shared channel projection
	// adjustment; failures are logged but never block the eviction/restore path.
	clusterProjectionAdjustTimeout = 2 * time.Second
)

// adjustClusterChannelSubscriptionsTimeout adjusts the shared channel
// projection with a short timeout, logging failures instead of blocking.
func (n *Node) adjustClusterChannelSubscriptionsTimeout(channel string, delta int64) {
	ctx, cancel := context.WithTimeout(context.Background(), clusterProjectionAdjustTimeout)
	defer cancel()
	if err := n.adjustClusterChannelSubscriptions(ctx, channel, delta); err != nil {
		log.WarnContext(ctx, "failed to adjust cluster channel subscriptions", "channel", channel, "delta", delta, "error", err)
	}
}

func (n *Node) resumeRemoteSession(ctx context.Context, client *Client, sessionID, authUser string) (*ClusterSessionSnapshot, bool, error) {
	if !n.ClusterEnabled() || sessionID == "" {
		return nil, false, nil
	}

	directory := n.clusterSessionDirectory()
	lease, err := directory.GetSessionLease(ctx, sessionID)
	if err != nil {
		return nil, false, err
	}
	if lease == nil {
		return nil, false, nil
	}

	// A session is resumed only by its owner (same rule as the local
	// takeover): refuse before claiming the lease, so a cross-user attempt
	// never CASes, evicts or rolls back anything.
	if authUser != "" && lease.UserID != "" && authUser != lease.UserID {
		log.WarnContext(ctx, "remote session takeover denied: session belongs to another user",
			"session", sessionID, "user", authUser, "owner", lease.UserID)
		return nil, false, DisconnectInvalidToken
	}
	// The same owner rule for namespaces: the resuming connection resolved
	// its namespace at connect time (client.Namespace); a session never
	// migrates across namespaces.
	if authNs := client.Namespace(); authNs != "" && lease.Namespace != "" && authNs != lease.Namespace {
		log.WarnContext(ctx, "remote session takeover denied: session belongs to another namespace",
			"session", sessionID, "namespace", authNs, "owner_namespace", lease.Namespace)
		return nil, false, DisconnectInvalidToken
	}

	snapshot, err := directory.GetSessionSnapshot(ctx, sessionID)
	if err != nil {
		return nil, false, err
	}
	if snapshot == nil {
		return nil, false, nil
	}

	// Claim the lease atomically with CompareAndSwapSessionLease: another
	// node may have taken over the session while this resume was in flight.
	// A failed CAS aborts the resume without issuing a takeover command or
	// restoring any subscription state.
	desired := &ClusterSessionLease{
		SessionID:      lease.SessionID,
		NodeID:         n.ClusterNodeID(),
		IncarnationID:  n.ClusterIncarnationID(),
		UserID:         lease.UserID,
		Namespace:      lease.Namespace,
		ClientID:       lease.ClientID,
		LeaseVersion:   lease.LeaseVersion + 1,
		Authenticated:  lease.Authenticated,
		ConnectedAt:    lease.ConnectedAt,
		LastActivityAt: time.Now().UnixMilli(),
		ExpiresAt:      time.Now().Add(n.sessionLeaseTTL()),
	}
	if desired.Namespace == "" {
		// Pre-namespace lease (or empty-proxy session): adopt the resuming
		// connection's namespace so the record is namespaced from now on.
		desired.Namespace = client.Namespace()
	}
	// The dual-activation window starts at the claim: from the CAS below to
	// the end of the takeover branch (including the KD-K30 dead-node bypass),
	// both the old remote attachment and this one may be live.
	dualActivationStart := time.Now()
	claimed, err := directory.CompareAndSwapSessionLease(ctx, lease, desired, n.sessionLeaseTTL())
	if err != nil {
		return nil, false, err
	}
	if !claimed {
		if n.metrics != nil {
			n.metrics.BindFencedTotal.Inc()
		}
		return nil, false, DisconnectStale
	}

	if lease.NodeID != "" && lease.IncarnationID != "" && (lease.NodeID != n.ClusterNodeID() || lease.IncarnationID != n.ClusterIncarnationID()) {
		// Same nodeID with a strictly newer node epoch (PR-KA-D10 §1.3, the
		// C2 deferral): this process is a newer generation of the recorded
		// owner. INCR allocation is monotonic (KD-K27), so the old generation
		// is dead and a takeover RPC against it is doomed to fall into the
		// KD-K30 dead-node bypass — skip it and continue with the claimed
		// lease. Non-epoch incarnation IDs (test-injected "inc-a" and the
		// like) never parse as epochs and never skip: their behavior is
		// unchanged.
		skipTakeover := lease.NodeID == n.ClusterNodeID() && NodeEpochNewer(n.ClusterIncarnationID(), lease.IncarnationID)
		if !skipTakeover {
			evictStart := time.Now()
			takeoverResult, takeoverErr := n.requestSessionTakeover(ctx, lease)
			if n.metrics != nil {
				n.metrics.EvictLag.Observe(time.Since(evictStart).Seconds())
			}
			if !takeoverCommandSucceeded(takeoverResult, takeoverErr) {
				nodeLease, leaseErr := directory.GetNodeLease(ctx, lease.NodeID, lease.IncarnationID)
				if leaseErr != nil {
					// Only an explicit failure is safe to roll back; an
					// unknown outcome may already have fenced the old owner.
					if isExplicitTakeoverFailure(takeoverResult) {
						n.rollbackSessionTakeover(ctx, directory, desired, lease)
					}
					return nil, false, leaseErr
				}
				if nodeLease != nil {
					if isExplicitTakeoverFailure(takeoverResult) {
						n.rollbackSessionTakeover(ctx, directory, desired, lease)
						return nil, false, fmt.Errorf("takeover command failed: %s", takeoverResult.ErrorMessage)
					}
					// Pending / UnknownFinalState / transport error while the
					// old node is still alive: the takeover may have fenced
					// it, so rolling back would risk false re-activation.
					if takeoverErr != nil {
						return nil, false, fmt.Errorf("%w: %v", ErrSessionTakeoverUnknown, takeoverErr)
					}
					return nil, false, ErrSessionTakeoverUnknown
				}
				// nodeLease == nil: the old node is dead (KD-K30). Keep the new
				// CAS and continue the resume.
			}
		}
		if n.metrics != nil {
			n.metrics.SessionDualActivationSeconds.Observe(time.Since(dualActivationStart).Seconds())
		}
	}

	subs := make([]string, 0, len(snapshot.Subscriptions))
	for _, sub := range snapshot.Subscriptions {
		subs = append(subs, sub.Channel)
	}
	ns := snapshot.Namespace
	if ns == "" {
		ns = client.Namespace()
	}
	client.AdoptIdentity(sessionID, ns, snapshot.UserID, snapshot.ClientID, subs, desired.LeaseVersion)

	return snapshot, true, nil
}

// rollbackSessionTakeover returns ownership to the original node after an
// EXPLICIT takeover failure. Rollback is itself an ownership change, so it
// allocates a new monotonic epoch and explicitly re-activates the old owner;
// UNKNOWN/Pending outcomes never call this function.
func (n *Node) rollbackSessionTakeover(ctx context.Context, directory SessionDirectory, claimed, original *ClusterSessionLease) {
	rollback := *original
	if rollback.LeaseVersion <= claimed.LeaseVersion {
		rollback.LeaseVersion = claimed.LeaseVersion + 1
	}
	rollback.ExpiresAt = time.Now().Add(n.sessionLeaseTTL())
	ok, err := directory.CompareAndSwapSessionLease(ctx, claimed, &rollback, n.sessionLeaseTTL())
	if err != nil {
		log.ErrorContext(ctx, "failed to roll back session takeover lease", err, "session", claimed.SessionID)
		return
	}
	if !ok {
		log.WarnContext(ctx, "session takeover rollback CAS lost", "session", claimed.SessionID)
		return
	}
	if rollback.NodeID == "" || rollback.IncarnationID == "" {
		return
	}
	if _, err := n.clusterCommandBus().SendCommand(ctx, &ClusterCommand{
		CommandID:           uuid.NewString(),
		Type:                ClusterCommandReactivateLease,
		TargetNodeID:        rollback.NodeID,
		TargetIncarnationID: rollback.IncarnationID,
		SessionID:           rollback.SessionID,
		LeaseVersion:        rollback.LeaseVersion,
	}); err != nil {
		log.WarnContext(ctx, "failed to re-activate original session owner after rollback",
			err, "session", rollback.SessionID, "node_id", rollback.NodeID,
			"incarnation_id", rollback.IncarnationID, "lease_version", rollback.LeaseVersion)
	}
}

func (n *Node) requestSessionTakeover(ctx context.Context, lease *ClusterSessionLease) (*ClusterCommandResult, error) {
	result, err := n.clusterCommandBus().SendCommand(ctx, &ClusterCommand{
		CommandID:           uuid.NewString(),
		Type:                ClusterCommandTakeover,
		TargetNodeID:        lease.NodeID,
		TargetIncarnationID: lease.IncarnationID,
		SessionID:           lease.SessionID,
		LeaseVersion:        lease.LeaseVersion,
		Metadata: map[string]string{
			clusterCommandMetaNewNodeID:        n.ClusterNodeID(),
			clusterCommandMetaNewIncarnationID: n.ClusterIncarnationID(),
		},
	})
	return result, err
}

func takeoverCommandSucceeded(result *ClusterCommandResult, err error) bool {
	if err != nil || result == nil {
		return false
	}
	return result.Status == ClusterCommandStatusSucceeded ||
		(result.Status == ClusterCommandStatusFailed && result.ErrorCode == "SESSION_NOT_FOUND")
}

func isExplicitTakeoverFailure(result *ClusterCommandResult) bool {
	return result != nil && result.Status == ClusterCommandStatusFailed
}

// clusterRestoreFailure records one snapshot channel whose restore failed
// during a cross-node resume hydrate (PR-KA-D10 §1.1). The channel is not
// restored; the session stays alive with the channels that did restore, and
// the client learns about the failure from a per-channel RECOVER_FAILED
// envelope sent after Connected (finishConnect).
type clusterRestoreFailure struct {
	channel string
	err     error
}

// restoreSessionSubscriptions re-creates the snapshot's subscriptions one
// channel at a time. There is no saga and no rollback (PR-KA-D10 §1.1): a
// channel whose restore or presence registration fails is not restored — it
// is recorded in the returned failure list and the remaining channels
// continue; channels that already restored stay restored.
func (n *Node) restoreSessionSubscriptions(ctx context.Context, client *Client, subscriptions []ClusterSubscriptionSnapshot) []clusterRestoreFailure {
	var failures []clusterRestoreFailure
	for _, sub := range subscriptions {
		// Defense in depth: the remote-resume owner check already guarantees
		// the session's namespace matches, so any out-of-scope snapshot
		// channel is corrupt/stale state — skip it instead of restoring a
		// cross-namespace subscription.
		if ns := client.Namespace(); ns != "" {
			if chNs, err := topics.NamespaceOf(sub.Channel); err != nil || chNs != ns {
				log.WarnContext(ctx, "skipping cross-namespace snapshot channel",
					"channel", sub.Channel, "session", client.SessionID(), "namespace", ns)
				client.UntrackChannel(sub.Channel)
				failures = append(failures, clusterRestoreFailure{channel: sub.Channel, err: fmt.Errorf("channel is outside session namespace %q", ns)})
				continue
			}
		}
		if err := n.restoreLocalSubscription(ctx, sub.Channel, NewSubscriber(client, sub.Ephemeral)); err != nil {
			log.WarnContext(ctx, "failed to restore subscription for resumed session",
				"channel", sub.Channel, "session", client.SessionID(), "error", err)
			// resumeRemoteSession pre-seeds the session's channel set from the
			// snapshot; an unrestored channel must leave it again so the
			// session view (and Connected.Subscriptions) reflects reality.
			client.UntrackChannel(sub.Channel)
			failures = append(failures, clusterRestoreFailure{channel: sub.Channel, err: err})
			continue
		}
		// shouldTrackPresence gates the restore exactly like every other
		// presence writer: wildcard patterns, ephemeral subscriptions and
		// presence=false channels never enter the store. Restore never emits
		// join events — members already in the channel must not see a
		// duplicate join for a resumed session.
		if n.shouldTrackPresence(sub.Channel, sub.Ephemeral) {
			if err := n.SetPresenceForSession(ctx, sub.Channel, client); err != nil {
				log.WarnContext(ctx, "failed to restore presence for resumed session",
					"channel", sub.Channel, "session", client.SessionID(), "error", err)
				// The channel must end up fully unrestored: undo the
				// subscription just added (the projection +1 below never ran
				// for it, so no compensation is owed). Other restored
				// channels are untouched.
				if _, rmErr := n.removeLocalSubscriptionOnly(sub.Channel, client, true); rmErr != nil {
					log.WarnContext(ctx, "failed to undo subscription after presence restore failure",
						"channel", sub.Channel, "session", client.SessionID(), "error", rmErr)
				}
				failures = append(failures, clusterRestoreFailure{channel: sub.Channel, err: err})
				continue
			}
		}
		n.adjustClusterChannelSubscriptionsTimeout(sub.Channel, 1)
	}
	return failures
}

func (n *Node) restoreLocalSubscription(ctx context.Context, ch string, sub Subscriber) error {
	mu := n.subLock(ch)
	mu.Lock()
	defer mu.Unlock()

	if _, exists := n.hub.LookupSubscriber(ch, sub.Session); exists {
		return nil
	}

	first, err := n.hub.AddSub(ch, sub)
	if err != nil {
		return err
	}
	if first {
		if err := n.broker.Subscribe(ch); err != nil {
			n.hub.RemoveSub(ch, sub.Session)
			return err
		}
		if n.metrics != nil {
			n.metrics.ActiveChannels.Inc()
		}
	}
	sub.Session.ForceTrackChannel(ch)
	if n.metrics != nil {
		n.metrics.SubscriptionsTotal.Inc()
	}
	return nil
}

// removeLocalSubscriptionOnly removes one local subscription without touching
// the shared channel projection. The returned bool reports whether the
// subscription was removed from the hub (true even when the subsequent broker
// Unsubscribe fails, since the hub state has already been mutated).
func (n *Node) removeLocalSubscriptionOnly(ch string, session *Session, updateMetrics bool) (bool, error) {
	mu := n.subLock(ch)
	mu.Lock()
	defer mu.Unlock()

	last, removed := n.hub.RemoveSub(ch, session)
	if !removed {
		return false, nil
	}
	session.UntrackChannel(ch)
	if last {
		if err := n.broker.Unsubscribe(ch); err != nil {
			return true, err
		}
		if updateMetrics && n.metrics != nil {
			n.metrics.ActiveChannels.Dec()
		}
	}
	if updateMetrics && n.metrics != nil {
		n.metrics.SubscriptionsTotal.Dec()
	}
	return true, nil
}

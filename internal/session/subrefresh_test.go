package session

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/proxy"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

// denySubscribeACLProxy denies every subscribe ACL check and records the
// requests it received. The embedded nil Proxy satisfies the rest of the
// interface: any other method would panic, which is the intent — SubRefresh
// must only ever call SubscribeAcl.
type denySubscribeACLProxy struct {
	proxy.Proxy
	calls *[]*proxy.SubscribeAclProxyRequest
}

func (p *denySubscribeACLProxy) SubscribeAcl(_ context.Context, req *proxy.SubscribeAclProxyRequest) (*proxy.SubscribeAclProxyResponse, error) {
	*p.calls = append(*p.calls, req)
	return &proxy.SubscribeAclProxyResponse{
		Error: &sharedv2.Error{Code: "PERMISSION_DENIED", Type: "acl_error", Message: "denied by test"},
	}, nil
}

// TestSession_SubRefresh_OnlyTouchesSubscribedChannels is the regression test
// for review 2026-09-14 #4 (second half): a refresh naming a channel the
// session never subscribed must not reach the proxy and must not broadcast a
// presence leave — before the fix, RemoveSubscription was a no-op but
// PresenceLeave still fired, so any client could forge a leave event on any
// in-namespace channel and spend one backend round trip per named channel.
func TestSession_SubRefresh_OnlyTouchesSubscribedChannels(t *testing.T) {
	ctx := context.Background()
	node := newFakeRuntime()
	node.subscribeProxy = &denySubscribeACLProxy{calls: &node.subscribeACLCalls}

	transport := newScriptedTransport()
	transport.unblock()
	sess, _, err := NewClient(ctx, node, transport, JSONMarshaler{})
	require.NoError(t, err)
	sess.ForceTestIDs("sess-subrefresh", "user-1", "client-1")
	require.NoError(t, node.AddClient(sess))

	const held, foreign = "ns:held", "ns:never-subscribed"
	require.NoError(t, node.AddSubscription(ctx, held, Subscriber{Session: sess}))
	node.PresenceJoin(ctx, held, sess)

	err = sess.HandleMessage(ctx, &clientpb.InboundMessage{
		Id: "refresh-1",
		Envelope: &clientpb.InboundMessage_SubRefresh{
			SubRefresh: &clientpb.SubRefresh{Channels: []string{held, foreign}},
		},
	})
	require.NoError(t, err)

	// Only the held channel is sent to the proxy, and the request carries the
	// caller's identity so the backend can decide and audit on it.
	require.Len(t, node.subscribeACLCalls, 1, "the unsubscribed channel must not reach the proxy")
	assert.Equal(t, held, node.subscribeACLCalls[0].Channel)
	assert.Equal(t, "user-1", node.subscribeACLCalls[0].UserID)
	assert.Equal(t, "sess-subrefresh", node.subscribeACLCalls[0].SessionID)

	// A leave is emitted for the revoked subscription only.
	assert.Equal(t, []string{held}, node.presenceLeaveCalls,
		"no presence leave may be broadcast for a channel the session never held")
	assert.False(t, sess.HasSubscription(held), "the denied channel must be revoked")
	assert.False(t, sess.HasSubscription(foreign), "the untouched channel was never subscribed")

	// The refresh is still acked (connection stays up).
	ack := lastSubRefreshAck(transport)
	require.NotNil(t, ack, "SubRefresh must be acked")
}

// lastSubRefreshAck returns the last SubRefreshAck written to the transport,
// nil when the session never sent one.
func lastSubRefreshAck(transport *scriptedTransport) *clientpb.SubRefreshAck {
	var ack *clientpb.SubRefreshAck
	for i := 0; i < transport.writeCount(); i++ {
		if got := transport.writeEnvelope(i).GetSubRefreshAck(); got != nil {
			ack = got
		}
	}
	return ack
}

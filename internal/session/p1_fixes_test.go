package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/messageloopio/messageloop/internal/proxy"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

// failingAuthProxy rejects every authentication with a transport-style error.
type failingAuthProxy struct {
	proxy.Proxy
}

func (p *failingAuthProxy) Authenticate(context.Context, *proxy.AuthenticateProxyRequest) (*proxy.AuthenticateProxyResponse, error) {
	return nil, errors.New("backend unavailable")
}

// fixedAuthProxy authenticates every token as a fixed user+namespace.
type fixedAuthProxy struct {
	proxy.Proxy
	user string
	ns   string
}

func (p *fixedAuthProxy) Authenticate(_ context.Context, _ *proxy.AuthenticateProxyRequest) (*proxy.AuthenticateProxyResponse, error) {
	return &proxy.AuthenticateProxyResponse{UserInfo: &proxy.UserInfo{ID: p.user, Namespace: p.ns}}, nil
}

// recordingDisconnectProxy records every OnDisconnected session id the
// session layer forwards to the backend.
type recordingDisconnectProxy struct {
	proxy.Proxy
	mu    sync.Mutex
	calls []string
}

func (p *recordingDisconnectProxy) OnDisconnected(_ context.Context, req *proxy.OnDisconnectedProxyRequest) (*proxy.OnDisconnectedProxyResponse, error) {
	p.mu.Lock()
	p.calls = append(p.calls, req.SessionID)
	p.mu.Unlock()
	return &proxy.OnDisconnectedProxyResponse{}, nil
}

func (p *recordingDisconnectProxy) sessionIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

// TestSession_AuthFailureNeverForwardsClientSessionID pins the P1-2 fix: a
// connect that fails authentication must close with the server-generated
// session id. Before the fix the client-supplied id was staged into
// c.session before authentication, so every early failure path forwarded an
// arbitrary attacker-chosen session id to the backend's OnDisconnected —
// any connect-capable client could make the backend believe any session
// "disconnected".
func TestSession_AuthFailureNeverForwardsClientSessionID(t *testing.T) {
	ctx := context.Background()
	rt := newFakeRuntime()
	rt.requireAuth = true
	rt.serverNamespace = "ns"
	rt.authProxy = &failingAuthProxy{}
	disc := &recordingDisconnectProxy{}
	rt.disconnectProxy = disc

	transport := &mockTransport{}
	sess, _, err := NewClient(ctx, rt, transport, JSONMarshaler{})
	require.NoError(t, err)
	serverID := sess.SessionID()
	require.NotEqual(t, "victim-sess", serverID)

	err = sess.handleMessage(ctx, &clientpb.InboundMessage{
		Id: "connect-1",
		Envelope: &clientpb.InboundMessage_Connect{Connect: &clientpb.Connect{
			Version:   "2.0.0",
			ClientId:  "client-x",
			Token:     "whatever",
			SessionId: "victim-sess",
		}},
	})
	require.ErrorIs(t, err, DisconnectInvalidToken, "a failed authentication must fail the connect")

	require.NotContains(t, disc.sessionIDs(), "victim-sess",
		"the forged session id must never reach the backend's OnDisconnected")
	assert.Equal(t, serverID, sess.SessionID(), "the session keeps its server-generated id")
}

// TestSession_TakeoverDenialNeverForwardsVictimSessionID pins the P1-2
// fix's second half: an authenticated user denied a cross-user takeover
// must not hand the victim's session id to the backend either — the denial
// path closes THIS connection, not the victim's session, and the backend
// must not be told the victim session "disconnected".
func TestSession_TakeoverDenialNeverForwardsVictimSessionID(t *testing.T) {
	ctx := context.Background()
	rt := newFakeRuntime()
	rt.requireAuth = true
	rt.serverNamespace = "ns"
	rt.authProxy = &fixedAuthProxy{user: "user-attacker", ns: "ns"}
	disc := &recordingDisconnectProxy{}
	rt.disconnectProxy = disc

	// The victim's session lives in the hub, owned by another user.
	victimTransport := &mockTransport{}
	victim, _, err := NewClient(ctx, rt, victimTransport, JSONMarshaler{})
	require.NoError(t, err)
	victim.ForceTestIDs("victim-sess", "user-victim", "client-victim")
	require.NoError(t, rt.hub.Add(victim))

	transport := &mockTransport{}
	attacker, _, err := NewClient(ctx, rt, transport, JSONMarshaler{})
	require.NoError(t, err)

	err = attacker.handleMessage(ctx, &clientpb.InboundMessage{
		Id: "connect-2",
		Envelope: &clientpb.InboundMessage_Connect{Connect: &clientpb.Connect{
			Version:   "2.0.0",
			ClientId:  "client-attacker",
			Token:     "token",
			SessionId: "victim-sess",
		}},
	})
	require.ErrorIs(t, err, DisconnectInvalidToken, "a cross-user takeover must be denied")

	require.NotContains(t, disc.sessionIDs(), "victim-sess",
		"the victim's session id must never reach the backend's OnDisconnected via the denial path")
	// The victim session is untouched: still attached, still in the hub.
	assert.Equal(t, victim, rt.hub.LookupSession("victim-sess"))
	assert.False(t, victimTransport.closed, "the victim's transport must not be torn down by the denied takeover")
}

// TestSession_TakeoverDisarmsStalePingDeadline pins the P1-3 fix: Detach and
// Attach must disarm the ping deadline. Before the fix a local resume that
// completed within the old deadline's window left the stale timer standing;
// it fired against the freshly attached connection and killed it with 3511
// before any inbound frame or new ping could disarm it.
func TestSession_TakeoverDisarmsStalePingDeadline(t *testing.T) {
	ctx := context.Background()
	rt := newFakeRuntime()

	transport := &mockTransport{}
	sess, _, err := NewClient(ctx, rt, transport, JSONMarshaler{})
	require.NoError(t, err)
	sess.ForceTestIDs("sess-ping", "user-1", "client-1")

	// The old heartbeat's armed deadline (as the ping loop leaves it).
	// armPingDeadline takes c.mu itself.
	sess.armPingDeadline(80 * time.Millisecond)
	sess.mu.RLock()
	require.NotNil(t, sess.pingDeadline)
	sess.mu.RUnlock()

	// The takeover sequence: Detach (old attachment torn) then Attach (new).
	sess.Detach(Disconnect{})
	sess.mu.RLock()
	require.Nil(t, sess.pingDeadline, "Detach must disarm the ping deadline")
	sess.mu.RUnlock()

	newTransport := &mockTransport{}
	require.NoError(t, sess.Attach(&Attachment{Transport: newTransport, Marshaler: JSONMarshaler{}}))

	// The stale deadline's window elapses: the fresh connection must stay up.
	time.Sleep(150 * time.Millisecond)
	sess.mu.RLock()
	state := sess.state
	sess.mu.RUnlock()
	require.NotEqual(t, SessionClosed, state, "the stale ping deadline must not kill the resumed session")
	newTransport.mu.Lock()
	closes := newTransport.closeCount
	newTransport.mu.Unlock()
	require.Equal(t, 0, closes, "no 3511 close may reach the resumed attachment")
}

// TestSession_IdentityRaceFreeOnSurveyPresenceAndLimiter extends the
// identitySnapshot regression (P1-1): the survey and presence-query ACL
// reads went through c.user unlocked, and the publish limiter pointer was
// read unlocked — all three raced a local resume's identity rewrite. Under
// -race this fails on the pre-fix code.
func TestSession_IdentityRaceFreeOnSurveyPresenceAndLimiter(t *testing.T) {
	ctx := context.Background()
	rt := newFakeRuntime()
	transport := &mockTransport{}
	c, _, err := NewClient(ctx, rt, transport, JSONMarshaler{})
	require.NoError(t, err)
	c.ForceTestIDs("sess-race", "user-1", "client-1")
	c.MarkAuthenticated()
	require.NoError(t, rt.hub.Add(c))
	c.mu.Lock()
	c.namespace = "ns"
	c.mu.Unlock()
	_, err = rt.hub.AddSub("ns:ch", Subscriber{Session: c})
	require.NoError(t, err)

	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// The resume path's write shape: identity triple, namespace and
			// the per-user publish limiter, all under c.mu.
			c.mu.Lock()
			c.client = "client-2"
			c.session = "sess-race-2"
			c.user = "user-2"
			c.namespace = "ns"
			c.publishLimiter = rate.NewLimiter(rate.Limit(1000), 1000)
			c.mu.Unlock()
			time.Sleep(time.Microsecond)
		}
	}()

	for i := 0; i < 120; i++ {
		_ = c.HandleMessage(ctx, &clientpb.InboundMessage{
			Id: fmt.Sprintf("pub-%d", i),
			Envelope: &clientpb.InboundMessage_Publish{Publish: &clientpb.Publish{
				Channel: "ns:ch",
				Payload: &sharedv2.Payload{Data: &sharedv2.Payload_Text{Text: "x"}},
			}},
		})
		_ = c.HandleMessage(ctx, &clientpb.InboundMessage{
			Id: fmt.Sprintf("survey-%d", i),
			Envelope: &clientpb.InboundMessage_SurveyRequest{SurveyRequest: &clientpb.SurveyRequest{
				Channel: "ns:ch",
			}},
		})
		_ = c.HandleMessage(ctx, &clientpb.InboundMessage{
			Id: fmt.Sprintf("presence-%d", i),
			Envelope: &clientpb.InboundMessage_PresenceQuery{PresenceQuery: &clientpb.PresenceQuery{
				Channel: "ns:ch",
			}},
		})
	}
	close(stop)
	writer.Wait()
}

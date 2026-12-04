package proxy

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockRPCProxy is a mock implementation of RPCProxy for testing.
type mockRPCProxy struct {
	name     string
	closeErr error
}

func (m *mockRPCProxy) RPC(ctx context.Context, req *RPCProxyRequest) (*RPCProxyResponse, error) {
	return &RPCProxyResponse{
		Payload: req.Payload,
	}, nil
}

func (m *mockRPCProxy) Authenticate(ctx context.Context, req *AuthenticateProxyRequest) (*AuthenticateProxyResponse, error) {
	return &AuthenticateProxyResponse{}, nil
}

func (m *mockRPCProxy) SubscribeAcl(ctx context.Context, req *SubscribeAclProxyRequest) (*SubscribeAclProxyResponse, error) {
	return &SubscribeAclProxyResponse{}, nil
}

func (m *mockRPCProxy) PublishAcl(ctx context.Context, req *PublishAclProxyRequest) (*PublishAclProxyResponse, error) {
	return &PublishAclProxyResponse{}, nil
}

func (m *mockRPCProxy) OnConnected(ctx context.Context, req *OnConnectedProxyRequest) (*OnConnectedProxyResponse, error) {
	return &OnConnectedProxyResponse{}, nil
}

func (m *mockRPCProxy) OnSubscribed(ctx context.Context, req *OnSubscribedProxyRequest) (*OnSubscribedProxyResponse, error) {
	return &OnSubscribedProxyResponse{}, nil
}

func (m *mockRPCProxy) OnUnsubscribed(ctx context.Context, req *OnUnsubscribedProxyRequest) (*OnUnsubscribedProxyResponse, error) {
	return &OnUnsubscribedProxyResponse{}, nil
}

func (m *mockRPCProxy) OnDisconnected(ctx context.Context, req *OnDisconnectedProxyRequest) (*OnDisconnectedProxyResponse, error) {
	return &OnDisconnectedProxyResponse{}, nil
}

func (m *mockRPCProxy) Name() string {
	return m.name
}

func (m *mockRPCProxy) Close() error {
	return m.closeErr
}

func TestRouter_Add(t *testing.T) {
	r := NewRouter()
	p1 := &mockRPCProxy{name: "proxy1"}

	err := r.Add(p1, "chat.*", "*")
	require.NoError(t, err)

	// Test invalid pattern
	p2 := &mockRPCProxy{name: "proxy2"}
	err = r.Add(p2, "[invalid", "*")
	assert.Error(t, err)
}

func TestRouter_Match(t *testing.T) {
	r := NewRouter()
	p1 := &mockRPCProxy{name: "user-service"}
	p2 := &mockRPCProxy{name: "chat-service"}
	p3 := &mockRPCProxy{name: "default-service"}

	// Add routes
	require.NoError(t, r.Add(p1, "user.*", "*"))
	require.NoError(t, r.Add(p2, "chat.*", "send*"))
	require.NoError(t, r.Add(p3, "*", "*"))

	tests := []struct {
		name          string
		channel       string
		method        string
		expectedProxy string
		shouldMatch   bool
	}{
		{
			name:          "user service get",
			channel:       "user.profile",
			method:        "get",
			expectedProxy: "user-service",
			shouldMatch:   true,
		},
		{
			name:          "user service set",
			channel:       "user.settings",
			method:        "set",
			expectedProxy: "user-service",
			shouldMatch:   true,
		},
		{
			name:          "chat service send message",
			channel:       "chat.messages",
			method:        "sendMessage",
			expectedProxy: "chat-service",
			shouldMatch:   true,
		},
		{
			name:          "chat service other method",
			channel:       "chat.messages",
			method:        "getHistory",
			expectedProxy: "default-service",
			shouldMatch:   true,
		},
		{
			name:          "default service fallback",
			channel:       "other.channel",
			method:        "anyMethod",
			expectedProxy: "default-service",
			shouldMatch:   true,
		},
		{
			name:        "no match when router empty",
			channel:     "any.channel",
			method:      "anyMethod",
			shouldMatch: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.shouldMatch {
				p := r.Match(tt.channel, tt.method)
				require.NotNil(t, p)
				assert.Equal(t, tt.expectedProxy, p.Name())
			} else {
				// Create empty router for this test
				emptyRouter := NewRouter()
				p := emptyRouter.Match(tt.channel, tt.method)
				assert.Nil(t, p)
			}
		})
	}
}

func TestRouter_MatchOrder(t *testing.T) {
	r := NewRouter()
	p1 := &mockRPCProxy{name: "first"}
	p2 := &mockRPCProxy{name: "second"}

	// Add routes - first matching route should win
	require.NoError(t, r.Add(p1, "chat.*", "*"))
	require.NoError(t, r.Add(p2, "*", "*"))

	// Should match first route (more specific)
	p := r.Match("chat.messages", "anyMethod")
	assert.Equal(t, "first", p.Name())

	// Should match second route
	p = r.Match("other.channel", "anyMethod")
	assert.Equal(t, "second", p.Name())
}

func TestRouter_WildcardPatterns(t *testing.T) {
	p := &mockRPCProxy{name: "wildcard-proxy"}

	tests := []struct {
		name        string
		pattern     string
		channel     string
		shouldMatch bool
	}{
		{
			name:        "single star matches all",
			pattern:     "*",
			channel:     "anything",
			shouldMatch: true,
		},
		{
			name:        "dot star matches nested",
			pattern:     "chat.*",
			channel:     "chat.messages",
			shouldMatch: true,
		},
		{
			name:        "dot star matches multiple levels",
			pattern:     "chat.*",
			channel:     "chat.presence.online",
			shouldMatch: true,
		},
		{
			name:        "specific prefix",
			pattern:     "user.profile",
			channel:     "user.profile",
			shouldMatch: true,
		},
		{
			name:        "specific prefix no match",
			pattern:     "user.profile",
			channel:     "user.settings",
			shouldMatch: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testRouter := NewRouter()
			require.NoError(t, testRouter.Add(p, tt.pattern, "*"))

			result := testRouter.Match(tt.channel, "anyMethod")
			if tt.shouldMatch {
				assert.NotNil(t, result)
			} else {
				assert.Nil(t, result)
			}
		})
	}
}

// TestRouter_Match_AuthenticateEmptyChannel locks the routing semantics that
// handleConnect relies on when it looks up the authentication proxy with an
// empty channel: c.rt.FindProxy("", SystemMethodAuthenticate). Config samples
// (including _examples/chatroom) declare the auth route as
// {channel: "*", method: "$authenticate"}, so the bare "*" channel pattern
// must keep matching the empty string. gobwas/glob compiles "*" without any
// separator, and its "*" then matches any sequence of characters including
// the empty one — verified here as regression protection: if a router change
// (e.g. adding separators like "." or ":") made "*" stop matching "", auth
// would silently fail closed with require_auth enabled.
func TestRouter_Match_AuthenticateEmptyChannel(t *testing.T) {
	r := NewRouter()
	authProxy := &mockRPCProxy{name: "auth-proxy"}
	defaultProxy := &mockRPCProxy{name: "default-proxy"}

	require.NoError(t, r.Add(authProxy, "*", "$authenticate"))
	require.NoError(t, r.Add(defaultProxy, "*", "*"))

	// The exact lookup handleConnect performs: empty channel, system method.
	p := r.Match("", "$authenticate")
	require.NotNil(t, p, "channel \"*\" must match the empty channel or authentication routing breaks")
	assert.Equal(t, "auth-proxy", p.Name())

	// A concrete channel must hit the auth route as well.
	p = r.Match("chat.room1", "$authenticate")
	require.NotNil(t, p)
	assert.Equal(t, "auth-proxy", p.Name())

	// An empty channel with a regular method falls through to the wildcard
	// route instead of the auth-only route.
	p = r.Match("", "subscribe")
	require.NotNil(t, p)
	assert.Equal(t, "default-proxy", p.Name())

	// Regular routing on a concrete channel is unaffected.
	p = r.Match("chat.room1", "send")
	require.NotNil(t, p)
	assert.Equal(t, "default-proxy", p.Name())
}

// TestRouter_Match_ScopedPatternNeverMatchesEmptyChannel documents the flip
// side of the empty-channel semantics: only a bare "*" channel pattern
// reaches the empty-channel auth lookup. A scoped pattern such as "chat.*"
// does not match "", so an auth route declared under a concrete channel
// prefix stays unreachable for authentication (and is therefore not a valid
// way to configure the auth proxy).
func TestRouter_Match_ScopedPatternNeverMatchesEmptyChannel(t *testing.T) {
	r := NewRouter()
	chatProxy := &mockRPCProxy{name: "chat-proxy"}

	require.NoError(t, r.Add(chatProxy, "chat.*", "$authenticate"))

	assert.Nil(t, r.Match("", "$authenticate"),
		"chat.* must not match the empty channel")
	assert.NotNil(t, r.Match("chat.room1", "$authenticate"),
		"chat.* still matches concrete channels")
}

func TestRouter_AddFromConfig(t *testing.T) {
	r := NewRouter()
	p := &mockRPCProxy{name: "config-proxy"}

	cfg := &ProxyConfig{
		Name:     "test-proxy",
		Endpoint: "http://localhost:8001",
		Routes: []RouteConfig{
			{Channel: "user.*", Method: "*"},
			{Channel: "chat.*", Method: "send*"},
		},
	}

	err := r.AddFromConfig(p, cfg)
	require.NoError(t, err)

	// Test matches
	assert.Equal(t, "config-proxy", r.Match("user.profile", "get").Name())
	assert.Equal(t, "config-proxy", r.Match("chat.messages", "sendMessage").Name())
	assert.Nil(t, r.Match("other.channel", "anyMethod"))
}

func TestRouter_Close(t *testing.T) {
	r := NewRouter()
	p1 := &mockRPCProxy{name: "proxy1"}
	p2 := &mockRPCProxy{name: "proxy2"}

	require.NoError(t, r.Add(p1, "channel1", "*"))
	require.NoError(t, r.Add(p2, "channel2", "*"))

	err := r.Close()
	assert.NoError(t, err)

	// After close, routes should be cleared
	assert.Nil(t, r.Match("channel1", "method1"))
}

// TestRouter_Close_JoinsErrors verifies that Close aggregates every proxy
// close error instead of keeping only the last one (P2-7).
func TestRouter_Close_JoinsErrors(t *testing.T) {
	r := NewRouter()
	p1 := &mockRPCProxy{name: "proxy1", closeErr: errors.New("proxy1 close failed")}
	p2 := &mockRPCProxy{name: "proxy2"}
	p3 := &mockRPCProxy{name: "proxy3", closeErr: errors.New("proxy3 close failed")}

	require.NoError(t, r.Add(p1, "channel1", "*"))
	require.NoError(t, r.Add(p2, "channel2", "*"))
	require.NoError(t, r.Add(p3, "channel3", "*"))

	err := r.Close()
	require.Error(t, err)
	assert.ErrorContains(t, err, "proxy1 close failed")
	assert.ErrorContains(t, err, "proxy3 close failed")
	assert.Nil(t, r.Match("channel1", "method1"), "routes must be cleared even when close fails")
}

// TestRouter_AddFromConfig_RollsBackOnFailure verifies that a failed
// AddFromConfig leaves the router unchanged instead of half-initialized
// (P2-8): the valid first route must not survive a later compile failure.
func TestRouter_AddFromConfig_RollsBackOnFailure(t *testing.T) {
	r := NewRouter()
	p := &mockRPCProxy{name: "config-proxy"}

	cfg := &ProxyConfig{
		Name: "test-proxy",
		Routes: []RouteConfig{
			{Channel: "user.*", Method: "*"},
			{Channel: "[invalid", Method: "*"}, // fails to compile
		},
	}

	err := r.AddFromConfig(p, cfg)
	require.Error(t, err)

	// Nothing may have been committed, not even the valid first route.
	assert.Nil(t, r.Match("user.profile", "get"), "router must stay unchanged when AddFromConfig fails")

	// A subsequent valid call still works.
	valid := &ProxyConfig{
		Name:   "test-proxy",
		Routes: []RouteConfig{{Channel: "user.*", Method: "*"}},
	}
	require.NoError(t, r.AddFromConfig(p, valid))
	assert.Equal(t, "config-proxy", r.Match("user.profile", "get").Name())
}

// TestRouter_ByName resolves proxies by their registered name: unknown and
// empty names return nil, and the first registration under a name wins.
func TestRouter_ByName(t *testing.T) {
	r := NewRouter()
	p1 := &mockRPCProxy{name: "named"}
	p2 := &mockRPCProxy{name: "other"}

	require.NoError(t, r.Add(p1, "chat.*", "*"))
	require.NoError(t, r.Add(p2, "user.*", "*"))

	assert.Same(t, p1, r.ByName("named"))
	assert.Same(t, p2, r.ByName("other"))
	assert.Nil(t, r.ByName("missing"))
	assert.Nil(t, r.ByName(""))
}

// TestRouter_ByName_RoutelessEntryStaysReachable pins the api_auth shape: an
// explicitly assigned proxy that carries no channel routes cannot be reached
// through Match, but ByName still resolves it — key verification does not
// silently disappear just because the entry routes nothing.
func TestRouter_ByName_RoutelessEntryStaysReachable(t *testing.T) {
	r := NewRouter()
	p := &mockRPCProxy{name: "key-verifier"}

	require.NoError(t, r.AddFromConfig(p, &ProxyConfig{Name: "key-verifier"}))

	assert.Nil(t, r.Match("chat.room1", "publish"), "no routes means no glob routing")
	assert.Same(t, p, r.ByName("key-verifier"))
}

// TestRouter_MatchSpecificityBeatsBroadPattern pins the P1-15 fix, and the
// reason api_auth resolution ALSO keeps the ByName path as defense in
// depth: a broad `channel: "*", method: "*"` route registered ahead of the
// specific ones used to shadow every later probe (Match was first-match),
// so $authenticate and each subscribe/publish ACL landed on the broad
// backend. Match now prefers the most specific pattern; equally specific
// routes keep first-registered-wins.
func TestRouter_MatchSpecificityBeatsBroadPattern(t *testing.T) {
	r := NewRouter()
	broad := &mockRPCProxy{name: "broad-first"}
	assigned := &mockRPCProxy{name: "assigned"}

	require.NoError(t, r.Add(broad, "*", "*"))
	require.NoError(t, r.Add(assigned, "acme.*", "$authenticate"))

	// The specific route wins regardless of registration order...
	assert.Equal(t, "assigned", r.Match("acme.chat", "$authenticate").Name())
	// ...and a channel the broad route alone covers still routes there.
	assert.Equal(t, "broad-first", r.Match("other.chat", "rpc").Name())
	// ByName keeps returning the assigned entry itself (defense in depth
	// for api_auth, whose route text nobody re-probes).
	assert.Same(t, assigned, r.ByName("assigned"))
}

// TestRouter_CloseClearsByName verifies the name index is torn down with the
// routes: a closed router resolves nothing.
func TestRouter_CloseClearsByName(t *testing.T) {
	r := NewRouter()
	p := &mockRPCProxy{name: "named"}
	require.NoError(t, r.Add(p, "chat.*", "*"))

	require.NoError(t, r.Close())
	assert.Nil(t, r.ByName("named"))
}

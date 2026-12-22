package config

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/lynxland/x/log"

	"github.com/messageloopio/messageloop/internal/proxy"
	"github.com/messageloopio/messageloop/pkg/topics"
)

// CapabilityNames is the closed set of Server API capability names accepted
// under server.api.capabilities. It mirrors internal/authz's
// ClosedCapabilityNames (internal/authz cannot import config, so the two
// lists cannot be merged; TestCapabilityNameCensus in internal/authz pins
// their key sets together).
var CapabilityNames = map[string]struct{}{
	"presence.large_snapshot": {},
	"survey.bypass_gate":      {},
	"history.read":            {},
	"presence.read":           {},
	"channels.list":           {},
	"session.act":             {},
	"user.fanout":             {},
	"subscribe.any":           {},
	"pattern.global":          {},
}

// minAPIAuthTokenChars is the minimum accepted length of one static Server
// API auth token (design D28). The floor keeps the proxy-path credential
// length gate (≥20 characters, G9) from ever rejecting a configured static
// token.
const minAPIAuthTokenChars = 20

// DefaultAuthCacheTTL is used when server.api.auth_cache_ttl
// is omitted: proxy-verified Server API identities are reused for this long
// (design D15 — the revocation upper bound).
const DefaultAuthCacheTTL = "30s"

type Config struct {
	Server    Server         `yaml:"server" json:"server" mapstructure:"server"`
	Transport Transport      `yaml:"transport" json:"transport" mapstructure:"transport"`
	Broker    BrokerConfig   `yaml:"broker" json:"broker" mapstructure:"broker"`
	Cluster   ClusterConfig  `yaml:"cluster" json:"cluster" mapstructure:"cluster"`
	Registry  RegistryConfig `yaml:"registry" json:"registry" mapstructure:"registry"`
	Proxy     []ProxyConfig  `yaml:"proxy" json:"proxy" mapstructure:"proxy"`
}

// ClusterConfig configures distributed control-plane wiring.
type ClusterConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled" mapstructure:"enabled"`
	NodeID  string `yaml:"node_id" json:"node_id" mapstructure:"node_id"`
	Backend string `yaml:"backend" json:"backend" mapstructure:"backend"`
	// HMACKey is the inline HMAC-SHA256 key for the cluster command bus
	// (at least 32 bytes). Exactly one of HMACKey / HMACKeyFile must be set
	// when the cluster is enabled. The key never enters Redis, logs, or
	// metrics labels.
	HMACKey string `yaml:"hmac_key" json:"hmac_key" mapstructure:"hmac_key"`
	// HMACKeyFile points to a file holding the HMAC key; a single trailing
	// newline is trimmed when the file is read at startup.
	HMACKeyFile string `yaml:"hmac_key_file" json:"hmac_key_file" mapstructure:"hmac_key_file"`
}

// minClusterHMACKeyBytes is the minimum accepted length of the cluster
// command-bus HMAC key.
const minClusterHMACKeyBytes = 32

// ResolveHMACKey returns the cluster command-bus HMAC key bytes from
// HMACKey or HMACKeyFile. A key file's single trailing newline (LF or CRLF)
// is trimmed. It fails when no key is configured, the file cannot be read,
// or the resolved key is shorter than 32 bytes — the process must refuse to
// start rather than run an unprotected command bus.
func (c ClusterConfig) ResolveHMACKey() ([]byte, error) {
	if c.HMACKey != "" && c.HMACKeyFile != "" {
		return nil, fmt.Errorf("only one of hmac_key or hmac_key_file may be set")
	}
	var key []byte
	switch {
	case c.HMACKey != "":
		key = []byte(c.HMACKey)
	case c.HMACKeyFile != "":
		data, err := os.ReadFile(c.HMACKeyFile)
		if err != nil {
			return nil, fmt.Errorf("read cluster.hmac_key_file: %w", err)
		}
		key = bytes.TrimSuffix(data, []byte("\n"))
		key = bytes.TrimSuffix(key, []byte("\r"))
	default:
		return nil, fmt.Errorf("cluster.hmac_key is required when cluster is enabled (or set cluster.hmac_key_file)")
	}
	if len(key) < minClusterHMACKeyBytes {
		return nil, fmt.Errorf("cluster hmac key must be at least 32 bytes")
	}
	return key, nil
}

type Server struct {
	Http        HttpServer `yaml:"http" json:"http" mapstructure:"http"`
	API         ServerAPI  `yaml:"api" json:"api" mapstructure:"api"`
	Heartbeat   Heartbeat  `yaml:"heartbeat" json:"heartbeat" mapstructure:"heartbeat"`
	RPCTimeout  string     `yaml:"rpc_timeout" json:"rpc_timeout" mapstructure:"rpc_timeout"` // default: "30s"
	Limits      Limits     `yaml:"limits" json:"limits" mapstructure:"limits"`
	RequireAuth bool       `yaml:"require_auth" json:"require_auth" mapstructure:"require_auth"` // Reject connections with empty token
	// Namespace is the static namespace fallback for sessions whose auth
	// proxy does not return one (proxy.UserInfo.namespace). Multi-tenant
	// isolation is enforced at the session boundary: every client-visible
	// channel must live under the session's namespace ("ns:topic"). When
	// require_auth is disabled there is no auth proxy to supply a namespace,
	// so a non-empty server.namespace is required.
	Namespace string   `yaml:"namespace" json:"namespace" mapstructure:"namespace"`
	Presence  Presence `yaml:"presence" json:"presence" mapstructure:"presence"`
	// Authorizer is the single authorization table (PR-KA-A4 §6): pattern →
	// allow lists / deny_all / Effects. It replaces the old server.acl and
	// server.channels blocks.
	Authorizer AuthorizerConfig `yaml:"authorizer" json:"authorizer" mapstructure:"authorizer"`
	// Broadcast configures broadcast delivery batching. Nil (the default)
	// disables batching entirely: every publication fans out immediately,
	// one frame per subscriber. When set, channels with at least
	// BatchingDefaults.MinSubscribers local subscribers batch their
	// publications into one multi-message frame per flush window; a channel
	// policy (server.authorizer effects batching) overrides per pattern.
	Broadcast *BatchingConfig `yaml:"broadcast" json:"broadcast" mapstructure:"broadcast"`
	// ACL and Channels are removed in PR-KA-A4 (KD-K31: no compatibility
	// period). The fields stay declared so YAML still parses and Validate can
	// reject them explicitly — nothing else may read them.
	ACL      ACLConfig     `yaml:"acl" json:"acl" mapstructure:"acl"`
	Channels ChannelConfig `yaml:"channels" json:"channels" mapstructure:"channels"`
}

// Presence is the process-wide presence control-plane switch.
// It is not a channel policy (those stay under server.channels).
type Presence struct {
	// ClusterEmit is removed in PR-KA-B2: occupancy always crosses nodes
	// over the LiveBus (exact channels + compiled Interest), so the old
	// dual-path switch is gone. The field stays declared so YAML still
	// parses and Validate can reject it; nothing may read it.
	ClusterEmit *bool `yaml:"cluster_emit" json:"cluster_emit" mapstructure:"cluster_emit"`
}

// ChannelConfig is the removed server.channels block (PR-KA-A4 / KD-K31: no
// compatibility period). It exists only so Validate can reject YAML that
// still spells it; nothing may read it.
type ChannelConfig struct {
	Default  ChannelPolicySpec   `yaml:"default" json:"default" mapstructure:"default"`
	Policies []ChannelPolicyRule `yaml:"policies" json:"policies" mapstructure:"policies"`
}

// AuthorizerConfig is the single authorization table (PR-KA-A4 §6): a default
// Effects spec plus rules in table order. A zero AuthorizerConfig is valid:
// no rules, default Effects = DefaultChannelPolicy() (subscribe/publish open,
// survey off).
type AuthorizerConfig struct {
	Default ChannelPolicySpec `yaml:"default" json:"default" mapstructure:"default"`
	Rules   []AuthorizerRule  `yaml:"rules" json:"rules" mapstructure:"rules"`
}

// AuthorizerRule is one row of the authorizer table. Pattern uses the
// subscription key language (`*` single segment, `**` only as the final
// segment; the literal prefix must not be empty). A nil allow list does not
// constrain the action; an empty list denies it; "*" allows any
// authenticated user. deny_all denies every action on the pattern.
type AuthorizerRule struct {
	Pattern           string   `yaml:"pattern" json:"pattern" mapstructure:"pattern"`
	DenyAll           bool     `yaml:"deny_all" json:"deny_all" mapstructure:"deny_all"`
	AllowSubscribe    []string `yaml:"allow_subscribe" json:"allow_subscribe" mapstructure:"allow_subscribe"`
	AllowPublish      []string `yaml:"allow_publish" json:"allow_publish" mapstructure:"allow_publish"`
	AllowSurvey       []string `yaml:"allow_survey" json:"allow_survey" mapstructure:"allow_survey"`
	ChannelPolicySpec `yaml:",inline" mapstructure:",squash"`
}

// ChannelPolicyRule is one policy rule: every rule whose pattern matches a
// channel contributes its Effects, in table order (later overrides earlier,
// PR-KA-A4 §5.5 — not first-match).
type ChannelPolicyRule struct {
	Pattern           string `yaml:"pattern" json:"pattern" mapstructure:"pattern"`
	ChannelPolicySpec `yaml:",inline" mapstructure:",squash"`
}

// ChannelPolicySpec is one policy overlay. Pointer fields mean "not
// overridden" (nil leaves the compiled default untouched). HistoryTTL and
// MaxSurveyTimeout use strings to distinguish "unset" from an explicit "0s".
type ChannelPolicySpec struct {
	History               *bool  `yaml:"history" json:"history" mapstructure:"history"`
	HistorySize           *int   `yaml:"history_size" json:"history_size" mapstructure:"history_size"`
	HistoryTTL            string `yaml:"history_ttl" json:"history_ttl" mapstructure:"history_ttl"`
	Presence              *bool  `yaml:"presence" json:"presence" mapstructure:"presence"`
	Recover               *bool  `yaml:"recover" json:"recover" mapstructure:"recover"`
	Survey                *bool  `yaml:"survey" json:"survey" mapstructure:"survey"`
	TransientOnly         *bool  `yaml:"transient_only" json:"transient_only" mapstructure:"transient_only"`
	RecoverLimit          *int   `yaml:"recover_limit" json:"recover_limit" mapstructure:"recover_limit"`
	MaxSurveySubscribers  *int   `yaml:"max_survey_subscribers" json:"max_survey_subscribers" mapstructure:"max_survey_subscribers"`
	MaxSurveyTimeout      string `yaml:"max_survey_timeout" json:"max_survey_timeout" mapstructure:"max_survey_timeout"`
	LegacyPresenceChannel *bool  `yaml:"legacy_presence_channel" json:"legacy_presence_channel" mapstructure:"legacy_presence_channel"`
	PresenceSnapshotLimit *int   `yaml:"presence_snapshot_limit" json:"presence_snapshot_limit" mapstructure:"presence_snapshot_limit"`
	// Batching overrides the server.broadcast switch for matching channels:
	// true forces batching on (subject to the subscriber threshold), false
	// keeps the channel unbatched even when server.broadcast is enabled.
	// nil inherits the global setting.
	Batching *bool `yaml:"batching" json:"batching" mapstructure:"batching"`
}

// ACLConfig is the removed server.acl block (PR-KA-A4 / KD-K31: no
// compatibility period). It exists only so Validate can reject YAML that
// still spells it; nothing may read it.
type ACLConfig struct {
	Rules []ACLRule `yaml:"rules" json:"rules" mapstructure:"rules"`
}

// ACLRule is the removed server.acl rule shape (moved to AuthorizerRule
// under server.authorizer).
type ACLRule struct {
	ChannelPattern string   `yaml:"channel_pattern" json:"channel_pattern" mapstructure:"channel_pattern"`
	AllowSubscribe []string `yaml:"allow_subscribe" json:"allow_subscribe" mapstructure:"allow_subscribe"`
	AllowPublish   []string `yaml:"allow_publish" json:"allow_publish" mapstructure:"allow_publish"`
	AllowSurvey    []string `yaml:"allow_survey" json:"allow_survey" mapstructure:"allow_survey"`
	DenyAll        bool     `yaml:"deny_all" json:"deny_all" mapstructure:"deny_all"`
}

type Limits struct {
	MaxConnectionsPerUser     int `yaml:"max_connections_per_user" json:"max_connections_per_user" mapstructure:"max_connections_per_user"`             // 0 = unlimited
	MaxSubscriptionsPerClient int `yaml:"max_subscriptions_per_client" json:"max_subscriptions_per_client" mapstructure:"max_subscriptions_per_client"` // 0 = unlimited
	MaxPublishesPerSecond     int `yaml:"max_publishes_per_second" json:"max_publishes_per_second" mapstructure:"max_publishes_per_second"`             // 0 = unlimited
	MaxMessageSize            int `yaml:"max_message_size" json:"max_message_size" mapstructure:"max_message_size"`                                     // bytes, 0 = default (64KB), applies uniformly to WebSocket, gRPC, QUIC, and KCP transports
}

// defaultMaxMessageSize mirrors runtime.DefaultMaxMessageSize (internal
// packages cannot import each other's cycle side; config cannot import
// runtime). Validate pins the batching frame budget against it.
const defaultMaxMessageSize = 64 * 1024

// Batching defaults applied by BatchingConfig.Resolve for zero fields.
const (
	DefaultBatchMaxDelay       = 8 * time.Millisecond
	DefaultBatchMaxMessages    = 32
	DefaultBatchMaxBytes       = 16 * 1024
	DefaultBatchMinSubscribers = 256
	DefaultBatchIdleReap       = 30 * time.Second
	// batchFrameInflationFactor is the JSON-wire size safety factor applied
	// to the accumulated raw payload bytes: binary payloads inflate through
	// base64 (~×1.37) plus protojson escaping and envelope overhead. The
	// Validate gate (2 × max_batch_bytes ≤ effective max_message_size) keeps
	// a full batch under the outbound frame cap for every wire encoding.
	batchFrameInflationFactor = 2
	// minBatchMaxBytes and maxBatchMaxDelay bound sane batching parameters.
	minBatchMaxBytes = 1024
	maxBatchMaxDelay = 500 * time.Millisecond
)

// BatchingConfig is the server.broadcast block. A nil block disables
// broadcast batching; presence enables it with these parameters (zero fields
// take the documented defaults at Resolve time).
type BatchingConfig struct {
	// MaxDelay is the collection window: a buffered publication waits at
	// most this long before its batch is flushed. Duration string;
	// default 8ms, must be in (0, 500ms].
	MaxDelay string `yaml:"max_delay" json:"max_delay" mapstructure:"max_delay"`
	// MaxMessages caps the batch size in publications; default 32, must be ≥ 2.
	MaxMessages int `yaml:"max_messages" json:"max_messages" mapstructure:"max_messages"`
	// MaxBatchBytes caps the accumulated raw payload bytes per batch;
	// default 16KiB, must be ≥ 1KiB. A single publication larger than the
	// budget bypasses the buffer (sent unbatched, after draining any pending
	// messages to preserve order).
	MaxBatchBytes int `yaml:"max_batch_bytes" json:"max_batch_bytes" mapstructure:"max_batch_bytes"`
	// MinSubscribers is the activation threshold: a channel batches only
	// while its local subscriber count is at or above this. Below it the
	// publication goes out immediately (small channels pay no added
	// latency). Default 256.
	MinSubscribers int `yaml:"min_subscribers" json:"min_subscribers" mapstructure:"min_subscribers"`
	// IdleReap is how long an idle channel accumulator (no publications)
	// stays allocated before it is reaped. Duration string; default 30s.
	IdleReap string `yaml:"idle_reap" json:"idle_reap" mapstructure:"idle_reap"`
}

// BatchingSettings is the resolved form of BatchingConfig: durations parsed,
// defaults applied. Produced by Resolve after config.Validate has rejected
// invalid values.
type BatchingSettings struct {
	MaxDelay       time.Duration
	MaxMessages    int
	MaxBatchBytes  int
	MinSubscribers int
	IdleReap       time.Duration
}

// EffectiveMaxMessageSize returns server.limits.max_message_size with the
// 64KB default applied (the value every outbound frame is capped at).
func (c *Config) EffectiveMaxMessageSize() int {
	if c.Server.Limits.MaxMessageSize > 0 {
		return c.Server.Limits.MaxMessageSize
	}
	return defaultMaxMessageSize
}

// Resolve parses duration strings and applies defaults. It returns an error
// for values config.Validate would have rejected; callers before Validate
// (NewNode) log and fall back to the zero-value disabled state instead of
// failing startup.
func (b *BatchingConfig) Resolve() (BatchingSettings, error) {
	s := BatchingSettings{
		MaxDelay:       DefaultBatchMaxDelay,
		MaxMessages:    DefaultBatchMaxMessages,
		MaxBatchBytes:  DefaultBatchMaxBytes,
		MinSubscribers: DefaultBatchMinSubscribers,
		IdleReap:       DefaultBatchIdleReap,
	}
	if b.MaxDelay != "" {
		d, err := time.ParseDuration(b.MaxDelay)
		if err != nil {
			return s, fmt.Errorf("invalid duration for broadcast.batching.max_delay: %w", err)
		}
		s.MaxDelay = d
	}
	if b.IdleReap != "" {
		d, err := time.ParseDuration(b.IdleReap)
		if err != nil {
			return s, fmt.Errorf("invalid duration for broadcast.batching.idle_reap: %w", err)
		}
		s.IdleReap = d
	}
	if b.MaxMessages > 0 {
		s.MaxMessages = b.MaxMessages
	}
	if b.MaxBatchBytes > 0 {
		s.MaxBatchBytes = b.MaxBatchBytes
	}
	if b.MinSubscribers > 0 {
		s.MinSubscribers = b.MinSubscribers
	}
	if s.MaxDelay <= 0 || s.MaxDelay > maxBatchMaxDelay {
		return s, fmt.Errorf("broadcast.batching.max_delay must be in (0, %s], got %s", maxBatchMaxDelay, s.MaxDelay)
	}
	if s.MaxMessages < 2 {
		return s, fmt.Errorf("broadcast.batching.max_messages must be >= 2, got %d", s.MaxMessages)
	}
	if s.MaxBatchBytes < minBatchMaxBytes {
		return s, fmt.Errorf("broadcast.batching.max_batch_bytes must be >= %d, got %d", minBatchMaxBytes, s.MaxBatchBytes)
	}
	return s, nil
}

type HttpServer struct {
	Addr string `yaml:"addr" json:"addr" mapstructure:"addr"`
	// AuthToken, when set, requires `Authorization: Bearer <token>` on every
	// admin HTTP endpoint (/health, /metrics). Without it the server is
	// unauthenticated — safe only on a loopback or otherwise private
	// listener; a non-loopback bind without a token logs a startup WARN.
	AuthToken string `yaml:"auth_token" json:"auth_token" mapstructure:"auth_token"`
}

// ServerAPI configures the server-side gRPC API listener (Server API, the
// APIService surface served on server.api.addr).
type ServerAPI struct {
	Addr string    `yaml:"addr" json:"addr" mapstructure:"addr"`
	TLS  TLSConfig `yaml:"tls" json:"tls" mapstructure:"tls"`
	// AuthTokens is the static Server API bearer token list (design D28):
	// any match grants the superadmin identity. The list form makes rotation
	// window-free (add new → rolling restart → drop old). Every token must
	// be at least minAPIAuthTokenChars characters (Validate enforces it).
	AuthTokens []string `yaml:"auth_tokens" json:"auth_tokens" mapstructure:"auth_tokens"`
	// AuthCacheTTL is the positive cache TTL for Server API keys verified
	// through the api_auth-assigned proxy (design D15: the revocation
	// upper bound). Empty → DefaultAuthCacheTTL; Validate rejects
	// unparsable and non-positive values, and the resolver floors at 1s.
	AuthCacheTTL string `yaml:"auth_cache_ttl" json:"auth_cache_ttl" mapstructure:"auth_cache_ttl"`
	// AllowInsecure explicitly opts out of the mandatory auth_token: the
	// Server API is served without authentication and a WARN is logged at
	// startup. Only for controlled environments. On a non-loopback bind it
	// is a Validate error (G5 fail-closed startup gate).
	AllowInsecure bool `yaml:"allow_insecure" json:"allow_insecure" mapstructure:"allow_insecure"`
	// Capabilities is the Server API capability ceiling (PR-KA-A4 §7).
	// Omitted (nil) → DefaultCapabilityCeiling (every closed bit except
	// pattern.global); explicitly empty ([]) → zero bits, locking the Server
	// API data plane. Unknown names are a Validate error.
	Capabilities []string `yaml:"capabilities" json:"capabilities" mapstructure:"capabilities"`
}

type Heartbeat struct {
	IdleTimeout  string `yaml:"idle_timeout" json:"idle_timeout" mapstructure:"idle_timeout"`    // default: "300s"
	PingInterval string `yaml:"ping_interval" json:"ping_interval" mapstructure:"ping_interval"` // default: "0s" (no server-initiated ping)
	PingTimeout  string `yaml:"ping_timeout" json:"ping_timeout" mapstructure:"ping_timeout"`    // default: ping_interval
}

type Transport struct {
	WebSocket WebSocketTransport `yaml:"websocket" json:"websocket" mapstructure:"websocket"`
	GRPC      GRPCTransport      `yaml:"grpc" json:"grpc" mapstructure:"grpc"`
	QUIC      QUICTransport      `yaml:"quic" json:"quic" mapstructure:"quic"`
	KCP       KCPTransport       `yaml:"kcp" json:"kcp" mapstructure:"kcp"`
}

type TLSConfig struct {
	CertFile string `yaml:"cert_file" json:"cert_file" mapstructure:"cert_file"`
	KeyFile  string `yaml:"key_file" json:"key_file" mapstructure:"key_file"`
}

type WebSocketTransport struct {
	Addr            string    `yaml:"addr" json:"addr" mapstructure:"addr"`
	Path            string    `yaml:"path" json:"path" mapstructure:"path"`
	ReadTimeout     string    `yaml:"read_timeout" json:"read_timeout" mapstructure:"read_timeout"`                // duration string
	WriteTimeout    string    `yaml:"write_timeout" json:"write_timeout" mapstructure:"write_timeout"`             // duration string, e.g. "10s"
	AllowAllOrigins bool      `yaml:"allow_all_origins" json:"allow_all_origins" mapstructure:"allow_all_origins"` // Allow any origin (development only)
	AllowedOrigins  []string  `yaml:"allowed_origins" json:"allowed_origins" mapstructure:"allowed_origins"`       // Whitelist of allowed origins
	TLS             TLSConfig `yaml:"tls" json:"tls" mapstructure:"tls"`
	Compression     bool      `yaml:"compression" json:"compression" mapstructure:"compression"` // Enable permessage-deflate

	// Deprecated: Use AllowAllOrigins instead.
	CheckOrigin bool `yaml:"check_origin" json:"check_origin" mapstructure:"check_origin"`
}

type GRPCTransport struct {
	Addr         string    `yaml:"addr" json:"addr" mapstructure:"addr"`
	WriteTimeout string    `yaml:"write_timeout" json:"write_timeout" mapstructure:"write_timeout"` // duration string, e.g. "10s"
	TLS          TLSConfig `yaml:"tls" json:"tls" mapstructure:"tls"`
}

// QUICTransport configures the optional QUIC client listener. An empty Addr
// disables the listener. QUIC always requires TLS 1.3: provide cert/key or
// set Insecure to generate an ephemeral self-signed certificate (dev only).
type QUICTransport struct {
	Addr         string    `yaml:"addr" json:"addr" mapstructure:"addr"`
	WriteTimeout string    `yaml:"write_timeout" json:"write_timeout" mapstructure:"write_timeout"`
	ReadTimeout  string    `yaml:"read_timeout" json:"read_timeout" mapstructure:"read_timeout"`
	Insecure     bool      `yaml:"insecure" json:"insecure" mapstructure:"insecure"`
	TLS          TLSConfig `yaml:"tls" json:"tls" mapstructure:"tls"`
}

// KCPTransport configures the optional KCP client listener (UDP with the
// KCP reliability layer and a TLS overlay; the frame format matches QUIC).
// An empty Addr disables the listener. KCP provides no encryption of its
// own, so TLS is mandatory: provide cert/key or set Insecure to generate an
// ephemeral self-signed certificate (dev only).
type KCPTransport struct {
	Addr         string `yaml:"addr" json:"addr" mapstructure:"addr"`
	WriteTimeout string `yaml:"write_timeout" json:"write_timeout" mapstructure:"write_timeout"`
	ReadTimeout  string `yaml:"read_timeout" json:"read_timeout" mapstructure:"read_timeout"`
	// DataShards / ParityShards configure forward error correction (Reed
	// Solomon). 0/0 (the default) disables FEC. Clients must dial with the
	// same shard counts.
	DataShards   int       `yaml:"data_shards" json:"data_shards" mapstructure:"data_shards"`
	ParityShards int       `yaml:"parity_shards" json:"parity_shards" mapstructure:"parity_shards"`
	Insecure     bool      `yaml:"insecure" json:"insecure" mapstructure:"insecure"`
	TLS          TLSConfig `yaml:"tls" json:"tls" mapstructure:"tls"`
}

// ProxyConfig wraps the proxy.ProxyConfig for YAML unmarshaling.
type ProxyConfig struct {
	Name     string `yaml:"name" json:"name" mapstructure:"name"`
	Endpoint string `yaml:"endpoint" json:"endpoint" mapstructure:"endpoint"`
	// Service selects a discovery-based backend (v1.1 PR-B): the registry
	// service name whose healthy instances are resolved at request time.
	// Mutually exclusive with endpoint — exactly one of the two must be set
	// (proxy.ProxyConfig.Validate enforces it when the proxies are wired).
	Service string `yaml:"service" json:"service" mapstructure:"service"`
	// Routing configures instance selection for a service backend
	// (proxy.RoutingConfig semantics); it is ignored for static endpoints.
	Routing proxy.RoutingConfig `yaml:"routing" json:"routing" mapstructure:"routing"`
	// APIAuth assigns this proxy as the Server API key verifier (design
	// G3/D18′): explicit activation instead of glob routing, and exactly one
	// entry may claim it — a second assignment is a Validate error. It stays
	// config-layer only: proxy.ProxyConfig deliberately does not carry it,
	// the Server API auth wiring reads the assignment from here.
	APIAuth bool                   `yaml:"api_auth" json:"api_auth" mapstructure:"api_auth"`
	Timeout string                 `yaml:"timeout" json:"timeout" mapstructure:"timeout"` // duration string
	HTTP    *proxy.HTTPProxyConfig `yaml:"http" json:"http" mapstructure:"http"`
	GRPC    *proxy.GRPCProxyConfig `yaml:"grpc" json:"grpc" mapstructure:"grpc"`
	Routes  []proxy.RouteConfig    `yaml:"routes" json:"routes" mapstructure:"routes"`
}

// ToProxyConfig converts the config YAML struct to proxy.ProxyConfig.
// The timeout duration string is parsed here so callers do not need to
// re-parse it.
func (c *ProxyConfig) ToProxyConfig() (*proxy.ProxyConfig, error) {
	pc := &proxy.ProxyConfig{
		Name:     c.Name,
		Endpoint: c.Endpoint,
		Service:  c.Service,
		Routing:  c.Routing,
		HTTP:     c.HTTP,
		GRPC:     c.GRPC,
		Routes:   c.Routes,
	}
	if c.Timeout != "" {
		timeout, err := time.ParseDuration(c.Timeout)
		if err != nil {
			return nil, fmt.Errorf("invalid timeout: %w", err)
		}
		pc.Timeout = timeout
	}
	return pc, nil
}

type BrokerConfig struct {
	Type  string      `yaml:"type" json:"type" mapstructure:"type"` // "memory" or "redis"
	Redis RedisConfig `yaml:"redis" json:"redis" mapstructure:"redis"`
}

type RedisConfig struct {
	// Cluster enables Redis Cluster mode. Addrs also implies cluster mode;
	// Addr remains the standalone address and may contain a comma-separated
	// seed list only when Cluster is explicitly enabled.
	Cluster           bool     `yaml:"cluster" json:"cluster" mapstructure:"cluster"`
	Addrs             []string `yaml:"addrs" json:"addrs" mapstructure:"addrs"`
	Addr              string   `yaml:"addr" json:"addr" mapstructure:"addr"`
	Password          string   `yaml:"password" json:"password" mapstructure:"password"`
	DB                int      `yaml:"db" json:"db" mapstructure:"db"`
	PoolSize          int      `yaml:"pool_size" json:"pool_size" mapstructure:"pool_size"`
	MinIdleConns      int      `yaml:"min_idle_conns" json:"min_idle_conns" mapstructure:"min_idle_conns"`
	MaxRetries        int      `yaml:"max_retries" json:"max_retries" mapstructure:"max_retries"`
	DialTimeout       string   `yaml:"dial_timeout" json:"dial_timeout" mapstructure:"dial_timeout"`
	ReadTimeout       string   `yaml:"read_timeout" json:"read_timeout" mapstructure:"read_timeout"`
	WriteTimeout      string   `yaml:"write_timeout" json:"write_timeout" mapstructure:"write_timeout"`
	StreamMaxLength   int64    `yaml:"stream_max_length" json:"stream_max_length" mapstructure:"stream_max_length"`
	StreamApproximate bool     `yaml:"stream_approximate" json:"stream_approximate" mapstructure:"stream_approximate"`
	HistoryTTL        string   `yaml:"history_ttl" json:"history_ttl" mapstructure:"history_ttl"`
	ConsumerGroup     string   `yaml:"consumer_group" json:"consumer_group" mapstructure:"consumer_group"`
}

// ClusterMode reports whether this Redis configuration targets Redis Cluster.
// A non-empty Addrs list is sufficient: the field exists only for cluster
// seed discovery. Explicit Cluster=true also supports a single seed in Addr.
func (c RedisConfig) ClusterMode() bool {
	return c.Cluster || len(c.Addrs) > 0
}

// EffectiveAddrs returns the normalized Redis seed addresses. Standalone mode
// returns the single Addr unchanged; cluster mode accepts either Addrs or a
// comma-separated Addr seed list.
func (c RedisConfig) EffectiveAddrs() []string {
	return normalizeRedisAddrs(c.Addrs, c.Addr, c.Cluster)
}

func normalizeRedisAddrs(configured []string, addr string, cluster bool) []string {
	if len(configured) > 0 {
		addrs := make([]string, 0, len(configured))
		for _, candidate := range configured {
			if trimmed := strings.TrimSpace(candidate); trimmed != "" {
				addrs = append(addrs, trimmed)
			}
		}
		return addrs
	}
	if addr == "" {
		return nil
	}
	if !cluster {
		return []string{addr}
	}
	parts := strings.Split(addr, ",")
	addrs := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			addrs = append(addrs, trimmed)
		}
	}
	return addrs
}

// DefaultRegistryKeyPrefix is the key/channel prefix used by the registry
// redis backend when registry.redis.key_prefix is omitted (design v1.1 §4.4).
const DefaultRegistryKeyPrefix = "ml2:registry/"

// RegistryConfig configures the service registry used to discover service-type
// (registry-based) proxy backends (v1.1 PR-A, design §4.4). Enabling it only
// builds the discovery stack at startup; routing behavior arrives with
// service-type proxies and is decoupled from cluster.enabled.
type RegistryConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled" mapstructure:"enabled"`
	// Backend selects the registry implementation: "redis" today; "consul"
	// is planned but rejected by Validate in this phase.
	Backend string              `yaml:"backend" json:"backend" mapstructure:"backend"`
	Redis   RegistryRedisConfig `yaml:"redis" json:"redis" mapstructure:"redis"`
}

// RegistryRedisConfig is the registry.redis block. Unset connection fields
// inherit the corresponding broker.redis values at Validate time (design
// §4.4 rule 4: explicit values win, unset means inherit). The registry always
// uses an independent Redis client, so its pool does not compete with the
// data-plane broker.
type RegistryRedisConfig struct {
	Cluster      bool     `yaml:"cluster" json:"cluster" mapstructure:"cluster"`
	Addrs        []string `yaml:"addrs" json:"addrs" mapstructure:"addrs"`
	Addr         string   `yaml:"addr" json:"addr" mapstructure:"addr"`
	Password     string   `yaml:"password" json:"password" mapstructure:"password"`
	DB           int      `yaml:"db" json:"db" mapstructure:"db"`
	PoolSize     int      `yaml:"pool_size" json:"pool_size" mapstructure:"pool_size"`
	MinIdleConns int      `yaml:"min_idle_conns" json:"min_idle_conns" mapstructure:"min_idle_conns"`
	DialTimeout  string   `yaml:"dial_timeout" json:"dial_timeout" mapstructure:"dial_timeout"`    // duration string
	ReadTimeout  string   `yaml:"read_timeout" json:"read_timeout" mapstructure:"read_timeout"`    // duration string
	WriteTimeout string   `yaml:"write_timeout" json:"write_timeout" mapstructure:"write_timeout"` // duration string
	// KeyPrefix is the prefix for registry keys and event channels. Empty →
	// DefaultRegistryKeyPrefix (filled in by Validate).
	KeyPrefix string `yaml:"key_prefix" json:"key_prefix" mapstructure:"key_prefix"`
}

// ClusterMode reports whether the registry uses Redis Cluster. Addrs implies
// cluster mode, matching broker.redis.
func (c RegistryRedisConfig) ClusterMode() bool {
	return c.Cluster || len(c.Addrs) > 0
}

// EffectiveAddrs returns normalized registry Redis seed addresses.
func (c RegistryRedisConfig) EffectiveAddrs() []string {
	return normalizeRedisAddrs(c.Addrs, c.Addr, c.Cluster)
}

// Validate checks the configuration for common errors and returns a descriptive error if any are found.
func (c *Config) Validate() error {
	// The startup wiring always constructs the WebSocket listener
	// (newWebSocketServer) and the client gRPC listener (prepareGRPCServers).
	// QUIC is optional: an empty transport.quic.addr leaves it disabled.
	// Validate the required addresses here so a configuration that would
	// mis-bind or panic at startup is rejected up front.
	if c.Transport.WebSocket.Addr == "" {
		return fmt.Errorf("transport.websocket.addr is required")
	}
	if c.Transport.WebSocket.Path == "" {
		return fmt.Errorf("transport.websocket.path is required when websocket transport is enabled")
	}
	if c.Transport.GRPC.Addr == "" {
		return fmt.Errorf("transport.grpc.addr is required")
	}
	if c.Transport.QUIC.Addr != "" {
		hasCert := c.Transport.QUIC.TLS.CertFile != "" || c.Transport.QUIC.TLS.KeyFile != ""
		if !c.Transport.QUIC.Insecure && !hasCert {
			return fmt.Errorf("transport.quic requires tls cert_file and key_file, or set insecure: true to use a self-signed certificate")
		}
	}
	if c.Transport.KCP.Addr != "" {
		hasCert := c.Transport.KCP.TLS.CertFile != "" || c.Transport.KCP.TLS.KeyFile != ""
		if !c.Transport.KCP.Insecure && !hasCert {
			return fmt.Errorf("transport.kcp requires tls cert_file and key_file, or set insecure: true to use a self-signed certificate")
		}
		if c.Transport.KCP.DataShards < 0 || c.Transport.KCP.ParityShards < 0 {
			return fmt.Errorf("transport.kcp.data_shards and transport.kcp.parity_shards must be >= 0")
		}
		if c.Transport.KCP.ParityShards > 0 && c.Transport.KCP.DataShards <= 0 {
			return fmt.Errorf("transport.kcp.parity_shards requires transport.kcp.data_shards > 0")
		}
	}

	// Validate duration fields.
	for _, entry := range []struct {
		name  string
		value string
	}{
		{"server.heartbeat.idle_timeout", c.Server.Heartbeat.IdleTimeout},
		{"server.heartbeat.ping_interval", c.Server.Heartbeat.PingInterval},
		{"server.heartbeat.ping_timeout", c.Server.Heartbeat.PingTimeout},
		{"server.rpc_timeout", c.Server.RPCTimeout},
		{"transport.websocket.read_timeout", c.Transport.WebSocket.ReadTimeout},
		{"transport.websocket.write_timeout", c.Transport.WebSocket.WriteTimeout},
		{"transport.grpc.write_timeout", c.Transport.GRPC.WriteTimeout},
		{"transport.quic.write_timeout", c.Transport.QUIC.WriteTimeout},
		{"transport.quic.read_timeout", c.Transport.QUIC.ReadTimeout},
		{"transport.kcp.write_timeout", c.Transport.KCP.WriteTimeout},
		{"transport.kcp.read_timeout", c.Transport.KCP.ReadTimeout},
	} {
		if entry.value != "" {
			if _, err := time.ParseDuration(entry.value); err != nil {
				return fmt.Errorf("invalid duration for %s: %w", entry.name, err)
			}
		}
	}

	// A zero write timeout removes the only bound on the synchronous
	// broadcast wait: one stuck peer could hold delivery workers, Close and
	// DrainAll paths indefinitely (the C4 appendix recommendation). Omit the
	// field to use the 10s default instead of zeroing it.
	for _, entry := range []struct {
		name  string
		value string
	}{
		{"transport.websocket.write_timeout", c.Transport.WebSocket.WriteTimeout},
		{"transport.grpc.write_timeout", c.Transport.GRPC.WriteTimeout},
		{"transport.quic.write_timeout", c.Transport.QUIC.WriteTimeout},
		{"transport.kcp.write_timeout", c.Transport.KCP.WriteTimeout},
	} {
		if d, err := time.ParseDuration(entry.value); err == nil && d <= 0 {
			return fmt.Errorf("%s must be positive (omit the field to use the default; 0 would let one stuck peer stall delivery indefinitely)", entry.name)
		}
	}

	// Heartbeat durations must be second-scale when enabled: a non-zero
	// idle_timeout / ping_interval / ping_timeout below 1s is rejected.
	// "0s" keeps its existing meaning (disable that probe).
	hb := c.Server.Heartbeat
	parsed := map[string]time.Duration{}
	for _, entry := range []struct {
		name  string
		value string
	}{
		{"server.heartbeat.idle_timeout", hb.IdleTimeout},
		{"server.heartbeat.ping_interval", hb.PingInterval},
		{"server.heartbeat.ping_timeout", hb.PingTimeout},
	} {
		if entry.value == "" {
			continue
		}
		d, err := time.ParseDuration(entry.value)
		if err != nil {
			return fmt.Errorf("invalid duration for %s: %w", entry.name, err)
		}
		parsed[entry.name] = d
		if d != 0 && d < time.Second {
			return fmt.Errorf("%s must be at least 1s (or 0s to disable), got %q", entry.name, entry.value)
		}
	}

	// ping_timeout=0s is only meaningful when server pings are disabled:
	// enabling ping_interval with an explicit zero timeout would arm a
	// deadline that fires instantly. An empty ping_timeout falls back to
	// ping_interval at NewNode time, so it is not an error here.
	if interval, ok := parsed["server.heartbeat.ping_interval"]; ok && interval > 0 {
		// An empty ping_timeout falls back to ping_interval at NewNode time.
		effectiveTimeout := interval
		if timeout, ok := parsed["server.heartbeat.ping_timeout"]; ok {
			effectiveTimeout = timeout
		}
		if timeout, ok := parsed["server.heartbeat.ping_timeout"]; ok && timeout == 0 {
			return fmt.Errorf("server.heartbeat.ping_timeout: 0s is not allowed when server.heartbeat.ping_interval is enabled")
		}
		if idle, ok := parsed["server.heartbeat.idle_timeout"]; ok && idle > 0 && idle < interval+effectiveTimeout {
			log.WarnContext(context.Background(),
				"server.heartbeat.idle_timeout is shorter than ping_interval+ping_timeout; unresponded pings will disconnect clients before the idle check",
				"idle_timeout", hb.IdleTimeout,
				"ping_interval", hb.PingInterval,
				"ping_timeout", hb.PingTimeout)
		}
	}

	// Validate TLS pair completeness.
	for _, entry := range []struct {
		name string
		tls  TLSConfig
	}{
		{"server.api.tls", c.Server.API.TLS},
		{"transport.websocket.tls", c.Transport.WebSocket.TLS},
		{"transport.grpc.tls", c.Transport.GRPC.TLS},
		{"transport.quic.tls", c.Transport.QUIC.TLS},
		{"transport.kcp.tls", c.Transport.KCP.TLS},
	} {
		if (entry.tls.CertFile == "") != (entry.tls.KeyFile == "") {
			return fmt.Errorf("%s: cert_file and key_file must both be set or both be empty", entry.name)
		}
	}

	// Server API gRPC authentication (design §2.7): static token list
	// integrity, positive cache TTL, the api_auth assignment uniqueness (G3),
	// the fail-closed G5 startup gates, and the three-way auth requirement.
	if err := c.validateAPIAuth(); err != nil {
		return err
	}

	// Validate broker config.
	switch c.Broker.Type {
	case "", "memory":
		// ok
	case "redis":
		redisCfg := &c.Broker.Redis
		if redisCfg.ClusterMode() {
			if redisCfg.Addr != "" && len(redisCfg.Addrs) > 0 {
				return fmt.Errorf("broker.redis.addr and broker.redis.addrs cannot both be set when Redis Cluster mode is enabled")
			}
			if len(redisCfg.EffectiveAddrs()) == 0 {
				return fmt.Errorf("broker.redis.addrs is required when broker.redis.cluster is enabled (or set broker.redis.addr to one seed)")
			}
			// Redis Cluster has no SELECT: only database 0 exists.
			if redisCfg.DB != 0 {
				return fmt.Errorf("broker.redis.db must be 0 in Redis Cluster mode")
			}
		} else if redisCfg.Addr == "" {
			return fmt.Errorf("broker.redis.addr is required when broker.type is redis")
		}
		// consumer_group is declared but never consumed by the Redis broker;
		// reject it instead of silently accepting a configuration that
		// appears to do something.
		if redisCfg.ConsumerGroup != "" {
			return fmt.Errorf("broker.redis.consumer_group is not implemented; remove it from the configuration")
		}
		// stream_approximate=false is silently ignored by the broker (only
		// approximate trimming is implemented, so it always behaves as true).
		// An unset field is indistinguishable from an explicit false after
		// parsing, so the field must be set to true explicitly — omitting it
		// is rejected as well.
		if !redisCfg.StreamApproximate {
			return fmt.Errorf("broker.redis.stream_approximate must be set to true explicitly (only approximate trimming is implemented; an omitted field parses as false)")
		}
	default:
		return fmt.Errorf("unknown broker.type: %q (expected \"memory\" or \"redis\")", c.Broker.Type)
	}

	// Validate the registry config (v1.1 PR-A, design §4.4). Runs after the
	// broker block because registry.redis inherits unset fields from
	// broker.redis.
	if err := c.validateRegistry(); err != nil {
		return err
	}

	// Validate cluster requires redis broker.
	if c.Cluster.Enabled && c.Broker.Type != "redis" {
		return fmt.Errorf("cluster requires broker.type=redis")
	}

	// An enabled cluster must carry an HMAC key for the command bus: writing
	// to Redis must not be enough to inject cluster commands (KD-K31).
	if c.Cluster.Enabled {
		key, keyFile := c.Cluster.HMACKey, c.Cluster.HMACKeyFile
		switch {
		case key == "" && keyFile == "":
			return fmt.Errorf("cluster.hmac_key is required when cluster is enabled (or set cluster.hmac_key_file)")
		case key != "" && keyFile != "":
			return fmt.Errorf("only one of hmac_key or hmac_key_file may be set")
		case key != "" && len([]byte(key)) < minClusterHMACKeyBytes:
			return fmt.Errorf("cluster.hmac_key must be at least 32 bytes")
		}
	}

	// Validate the Server API capability names: the set is closed, unknown
	// names are rejected up front (PR-KA-A4 §7).
	for i, name := range c.Server.API.Capabilities {
		if _, ok := CapabilityNames[name]; !ok {
			return fmt.Errorf("server.api.capabilities[%d]: unknown capability %q", i, name)
		}
	}

	// Validate broadcast batching (server.broadcast). The frame-budget gate
	// keeps a full batch under the outbound frame cap for every wire
	// encoding: accumulated raw payload bytes inflate on the JSON wire
	// (base64 for binary payloads, protojson escaping), so the budget times
	// the inflation factor must fit max_message_size.
	if c.Server.Broadcast != nil {
		s, err := c.Server.Broadcast.Resolve()
		if err != nil {
			return err
		}
		if budget := batchFrameInflationFactor * s.MaxBatchBytes; budget > c.EffectiveMaxMessageSize() {
			return fmt.Errorf(
				"broadcast.batching.max_batch_bytes (%d) × %d exceeds server.limits.max_message_size (%d effective); lower max_batch_bytes or raise max_message_size",
				s.MaxBatchBytes, batchFrameInflationFactor, c.EffectiveMaxMessageSize())
		}
	}

	// The removed authorization blocks must not reappear (KD-K31: no
	// compatibility period). The fields stay declared so YAML still parses
	// and this explicit check can reject them.
	if len(c.Server.ACL.Rules) > 0 {
		return fmt.Errorf("server.acl is removed; move rules to server.authorizer.rules")
	}
	if len(c.Server.Channels.Policies) > 0 || channelPolicySpecSet(c.Server.Channels.Default) {
		return fmt.Errorf("server.channels is removed; move policy to server.authorizer")
	}
	if c.Server.Presence.ClusterEmit != nil {
		return fmt.Errorf("server.presence.cluster_emit is removed; occupancy always crosses nodes over the live bus (exact channel + compiled Interest)")
	}

	// Validate the authorizer table: the default Effects spec and every rule.
	// Rule patterns must be part of the subscription key language (§5.1) and
	// every inline Effects spec follows the channel policy constraints.
	if err := validateChannelPolicySpec("server.authorizer.default", c.Server.Authorizer.Default); err != nil {
		return err
	}
	for i, rule := range c.Server.Authorizer.Rules {
		prefix := fmt.Sprintf("server.authorizer.rules[%d]", i)
		if rule.Pattern == "" {
			return fmt.Errorf("%s.pattern is required", prefix)
		}
		if err := validateAuthorizerPattern(rule.Pattern); err != nil {
			return fmt.Errorf("%s.pattern %q: %w", prefix, rule.Pattern, err)
		}
		if err := validateChannelPolicySpec(prefix, rule.ChannelPolicySpec); err != nil {
			return err
		}
	}

	// Namespace isolation: the static fallback namespace must be a valid
	// namespace identifier, and a deployment without require_auth has no auth
	// proxy to return one per connection — so the static namespace is
	// mandatory there (fail-closed: no namespace, no channels).
	if c.Server.Namespace != "" {
		if err := topics.ValidateNamespace(c.Server.Namespace); err != nil {
			return fmt.Errorf("server.namespace %q: %w", c.Server.Namespace, err)
		}
	} else if !c.Server.RequireAuth {
		return fmt.Errorf("server.namespace is required when server.require_auth is disabled (no auth proxy to supply a namespace)")
	}

	// The Server API gRPC listener is always constructed (prepareGRPCServers);
	// an empty address would only fail late in startup, after the cluster and
	// broker have already been wired. The check runs last so the more
	// specific field errors above are reported first.
	if c.Server.API.Addr == "" {
		return fmt.Errorf("server.api.addr is required")
	}
	return nil
}

// validateRegistry validates the registry block (v1.1 PR-A, design §4.4).
// When registry is disabled every check is skipped, except the PR-B coupling
// (design §4.4 rule 2): a service-type proxy has no discovery stack to
// resolve instances from without the registry, so that combination is
// rejected at startup. When enabled with the redis backend it also
// normalizes the redis section in place — Validate otherwise never mutates
// the config, but the inheritance contract (unset registry.redis fields
// adopt broker.redis values, key_prefix defaults to ml2:registry/) is
// defined to happen exactly at this stage so the assembly in cmd/server can
// consume the resolved values directly.
func (c *Config) validateRegistry() error {
	reg := &c.Registry
	if !reg.Enabled {
		for i := range c.Proxy {
			if c.Proxy[i].Service != "" {
				return fmt.Errorf("proxy[%d] (%s) uses service discovery; registry must be enabled (set registry.enabled=true)", i, c.Proxy[i].Name)
			}
		}
		return nil
	}
	switch reg.Backend {
	case "":
		return fmt.Errorf("registry.backend is required when registry is enabled")
	case "redis":
		// ok; inherit broker.redis below
	case "consul":
		return fmt.Errorf("registry.backend=consul is not supported in this phase (planned for the next release); use redis")
	default:
		return fmt.Errorf("unknown registry.backend: %q (expected \"redis\")", reg.Backend)
	}

	// Inherit unset connection fields from broker.redis field-by-field;
	// explicit registry values win. Zero means unset for scalar fields
	// (the same convention the broker config itself uses).
	r := &reg.Redis
	b := &c.Broker.Redis
	// Connection mode/address are inherited as one unit: an explicitly
	// configured registry address selects its own topology, while an unset
	// registry connection follows the broker (including Redis Cluster seeds).
	explicitRegistryAddress := r.Addr != "" || len(r.Addrs) > 0 || r.Cluster
	if !explicitRegistryAddress {
		if b.ClusterMode() {
			r.Cluster = true
			if len(b.Addrs) > 0 {
				r.Addrs = append([]string(nil), b.EffectiveAddrs()...)
			} else {
				r.Addr = b.Addr
			}
		} else {
			r.Addr = b.Addr
		}
	} else if r.ClusterMode() && len(r.EffectiveAddrs()) == 0 && b.ClusterMode() {
		// A bare registry.redis.cluster=true inherits the broker's seed list.
		r.Addrs = append([]string(nil), b.EffectiveAddrs()...)
		r.Addr = ""
	}
	if r.Password == "" {
		r.Password = b.Password
	}
	if !r.ClusterMode() && r.DB == 0 {
		r.DB = b.DB
	}
	if r.PoolSize == 0 {
		r.PoolSize = b.PoolSize
	}
	if r.MinIdleConns == 0 {
		r.MinIdleConns = b.MinIdleConns
	}
	if r.DialTimeout == "" {
		r.DialTimeout = b.DialTimeout
	}
	if r.ReadTimeout == "" {
		r.ReadTimeout = b.ReadTimeout
	}
	if r.WriteTimeout == "" {
		r.WriteTimeout = b.WriteTimeout
	}

	if r.ClusterMode() {
		if r.Addr != "" && len(r.Addrs) > 0 {
			return fmt.Errorf("registry.redis.addr and registry.redis.addrs cannot both be set when Redis Cluster mode is enabled")
		}
		if len(r.EffectiveAddrs()) == 0 {
			return fmt.Errorf("registry.redis.addrs is required when registry.redis.cluster is enabled (set registry.redis.addrs or broker.redis.addrs)")
		}
		if r.DB != 0 {
			return fmt.Errorf("registry.redis.db must be 0 in Redis Cluster mode")
		}
	} else if r.Addr == "" {
		return fmt.Errorf("registry.redis.addr is required when registry.backend is redis (set registry.redis.addr or broker.redis.addr)")
	}

	// Duration fields must parse (the assembly parses them into the redis
	// client options; reject garbage here instead of silently defaulting).
	for _, entry := range []struct {
		name  string
		value string
	}{
		{"registry.redis.dial_timeout", r.DialTimeout},
		{"registry.redis.read_timeout", r.ReadTimeout},
		{"registry.redis.write_timeout", r.WriteTimeout},
	} {
		if entry.value != "" {
			if _, err := time.ParseDuration(entry.value); err != nil {
				return fmt.Errorf("invalid duration for %s: %w", entry.name, err)
			}
		}
	}

	if r.KeyPrefix == "" {
		r.KeyPrefix = DefaultRegistryKeyPrefix
	}
	return nil
}

// isLoopbackAddr reports whether the host part of addr is an explicit
// loopback address. Same implementation as the former cmd/server copy; the
// G5 startup gates need it at Validate time, so it lives here.
//
// An empty host ("addr: \":9091\"") is NOT loopback: it is a wildcard bind
// that listens on every interface. Treating it as loopback let
// allow_insecure pair with a bind that exposed the unauthenticated
// superadmin Server API (and the tokenless admin HTTP listener) on every
// interface while Validate passed — fail-closed means an ambiguous host
// counts as exposed (P0-4).
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "" {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateAPIAuth validates the Server API gRPC authentication configuration
// (design §2.7): every static token meets the minimum length, the positive
// cache TTL parses and is positive, at most one proxy entry claims
// api_auth (G3), allow_insecure never combines with a non-loopback bind
// (G5, mirrored for the admin HTTP listener), and at least one of the three
// auth paths (auth_tokens / api_auth assignment / allow_insecure) is
// configured when the listener is enabled.
func (c *Config) validateAPIAuth() error {
	ga := c.Server.API

	// Token length gate (D28): a configured static token shorter than the
	// floor would be rejected by the proxy-path length gate at request time
	// and keeps too small a brute-force space.
	for i, token := range ga.AuthTokens {
		if len(token) < minAPIAuthTokenChars {
			return fmt.Errorf("server.api.auth_tokens[%d] must be at least %d characters (got %d)", i, minAPIAuthTokenChars, len(token))
		}
	}

	// Positive cache TTL: empty falls back to DefaultAuthCacheTTL at
	// resolve time; an explicit value must parse and be positive (the
	// resolver additionally floors the effective TTL at 1s).
	if ga.AuthCacheTTL != "" {
		d, err := time.ParseDuration(ga.AuthCacheTTL)
		if err != nil {
			return fmt.Errorf("invalid duration for server.api.auth_cache_ttl: %w", err)
		}
		if d <= 0 {
			return fmt.Errorf("server.api.auth_cache_ttl must be positive, got %q (omit the field for the %s default)", ga.AuthCacheTTL, DefaultAuthCacheTTL)
		}
	}

	// api_auth assignment (G3): explicit, unique, and nameable — the fill
	// point resolves the proxy instance by entry name.
	assigned := 0
	for i := range c.Proxy {
		if !c.Proxy[i].APIAuth {
			continue
		}
		assigned++
		if c.Proxy[i].Name == "" {
			return fmt.Errorf("proxy[%d].api_auth requires proxy[%d].name so the proxy can be resolved", i, i)
		}
	}
	if assigned > 1 {
		return fmt.Errorf("proxy.api_auth must be assigned to exactly one proxy entry (got %d)", assigned)
	}

	// G5 fail-closed startup gate: allow_insecure plus a non-loopback Server
	// API listener used to be a startup WARN (silent fail-open); it is now a
	// Validate error. The admin HTTP listener follows the same rule with its
	// auth_token standing in for allow_insecure.
	if ga.Addr != "" && ga.AllowInsecure && !isLoopbackAddr(ga.Addr) {
		return fmt.Errorf("server.api.allow_insecure requires a loopback server.api.addr (got %q); configure auth_tokens instead", ga.Addr)
	}
	if c.Server.Http.Addr != "" && !isLoopbackAddr(c.Server.Http.Addr) && c.Server.Http.AuthToken == "" {
		return fmt.Errorf("server.http.addr %q is a non-loopback bind and requires server.http.auth_token (or a loopback address)", c.Server.Http.Addr)
	}

	// Three-way requirement: the Server API listener must have static tokens,
	// an api_auth proxy assignment, or an explicit allow_insecure — serving
	// it with no credential path at all would expose session takeover,
	// publish, and disconnect capabilities to anyone on the wire.
	if ga.Addr != "" && len(ga.AuthTokens) == 0 && assigned == 0 && !ga.AllowInsecure {
		return fmt.Errorf("server.api requires auth_tokens, a proxy entry with api_auth: true, or allow_insecure: true to explicitly run without authentication")
	}
	return nil
}

// validateAuthorizerPattern checks that a rule pattern is part of the
// subscription key language: a valid topic whose wildcard (if any) is a final
// single "*" or "**" preceded by a non-empty literal prefix. "a.**.b",
// "*.room", "im.*.tick" and bare "*" / "**" are all rejected.
func validateAuthorizerPattern(pattern string) error {
	if err := topics.ValidateTopic(pattern); err != nil {
		return err
	}
	if !strings.Contains(pattern, "*") {
		return nil
	}
	segments := topics.SplitSegments(pattern)
	last := segments[len(segments)-1]
	if last != "*" && last != "**" {
		return fmt.Errorf("wildcard must be the final segment (last segment must be * or **)")
	}
	for _, seg := range segments[:len(segments)-1] {
		if strings.Contains(seg, "*") {
			return fmt.Errorf("only the final segment may be a wildcard")
		}
	}
	if len(segments) == 1 {
		return fmt.Errorf("empty literal prefix is not allowed")
	}
	return nil
}

// channelPolicySpecSet reports whether the spec carries any explicit value
// (used to detect a non-empty server.channels.default).
func channelPolicySpecSet(spec ChannelPolicySpec) bool {
	return spec.History != nil ||
		spec.HistorySize != nil ||
		spec.HistoryTTL != "" ||
		spec.Presence != nil ||
		spec.Recover != nil ||
		spec.Survey != nil ||
		spec.TransientOnly != nil ||
		spec.RecoverLimit != nil ||
		spec.MaxSurveySubscribers != nil ||
		spec.MaxSurveyTimeout != "" ||
		spec.LegacyPresenceChannel != nil ||
		spec.PresenceSnapshotLimit != nil ||
		spec.Batching != nil
}

// validateChannelPolicySpec validates the scalar constraints shared by the
// default spec and each policy rule.
func validateChannelPolicySpec(prefix string, spec ChannelPolicySpec) error {
	if spec.HistorySize != nil && *spec.HistorySize < 0 {
		return fmt.Errorf("%s.history_size must be >= 0", prefix)
	}
	if spec.HistoryTTL != "" {
		if _, err := time.ParseDuration(spec.HistoryTTL); err != nil {
			return fmt.Errorf("invalid duration for %s.history_ttl: %w", prefix, err)
		}
	}
	if spec.MaxSurveyTimeout != "" {
		if _, err := time.ParseDuration(spec.MaxSurveyTimeout); err != nil {
			return fmt.Errorf("invalid duration for %s.max_survey_timeout: %w", prefix, err)
		}
	}
	return nil
}

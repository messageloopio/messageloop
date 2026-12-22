package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/lynxland/lynx"
	"github.com/lynxland/lynx/contrib/registry"
	"github.com/lynxland/lynx/contrib/registry-redis"
	"github.com/lynxland/lynx/contrib/zap"
	lynxhttp "github.com/lynxland/lynx/server/http"
	"github.com/lynxland/x/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"

	"github.com/messageloopio/messageloop/internal/cluster"
	"github.com/messageloopio/messageloop/internal/config"
	mlmetrics "github.com/messageloopio/messageloop/internal/metrics"
	proxyproxy "github.com/messageloopio/messageloop/internal/proxy"
	"github.com/messageloopio/messageloop/internal/registryhttp"
	"github.com/messageloopio/messageloop/internal/runtime"
	"github.com/messageloopio/messageloop/internal/stream"
	"github.com/messageloopio/messageloop/pkg/redisbroker"
	"github.com/messageloopio/messageloop/pkg/transport/kcp"
	"github.com/messageloopio/messageloop/pkg/transport/quic"
	"github.com/messageloopio/messageloop/pkg/transport/ws"
)

func main() {
	runner := lynx.NewRunner(func(app lynx.App) error {
		cfg := &config.Config{}
		if err := app.Config().Unmarshal(cfg); err != nil {
			return err
		}
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid config: %w", err)
		}
		warnPlaceholderCredentials(cfg)

		node := runtime.NewNode(&cfg.Server)
		reg := prometheus.NewRegistry()
		reg.MustRegister(
			collectors.NewGoCollector(),
			collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		)
		metricsRegisterer := prometheus.Registerer(reg)
		if cfg.Cluster.Enabled && cfg.Cluster.NodeID != "" {
			// Tag every messageloop metric with the configured node_id so
			// multi-node deployments can be aggregated per node.
			metricsRegisterer = prometheus.WrapRegistererWith(prometheus.Labels{"node_id": cfg.Cluster.NodeID}, reg)
		}
		metrics := mlmetrics.NewMetrics(metricsRegisterer)
		node.SetMetrics(metrics)

		cluster, err := setupCluster(cfg, node, metrics)
		if err != nil {
			return err
		}
		node.SetCluster(cluster)
		if cluster.Enabled() && cluster.Backend() == "redis" {
			// Presence state lives in Redis; wire the store explicitly at
			// assembly time so the setupCluster side effect is visible here.
			node.SetPresenceStore(redisbroker.NewPresenceStore(cfg.Broker.Redis))
		}

		broker, err := newBroker(cfg)
		if err != nil {
			return err
		}
		node.SetBroker(broker)
		// Wire the shared metrics into the broker when it supports them (the
		// Redis broker counts live-drop seq gaps, D3); the memory broker does
		// not implement SetMetrics and stays unwired.
		if metricsAware, ok := broker.(interface{ SetMetrics(*mlmetrics.Metrics) }); ok {
			metricsAware.SetMetrics(metrics)
		}

		// The health endpoint probes Redis connectivity whenever the broker
		// can ping — including the non-cluster Redis-broker topology (P1-19):
		// a Redis outage must turn /health 503 instead of serving 200.
		if pinger, ok := broker.(interface{ Ping(context.Context) error }); ok {
			node.SetHealthCheck(pinger.Ping)
		}

		// Service registry discovery stack (v1.1 PR-A, design §4.7). The
		// Resolver is held by main and closed on shutdown; the proxies hand
		// it to ServiceProxy instances via SetupProxy, which reject a
		// service-type config when it is nil (registry disabled).
		registryResolver, registryDisc, registryRedisClient, err := newRegistryResolver(cfg)
		if err != nil {
			return err
		}

		if err = setupProxy(cfg, node, registryResolver); err != nil {
			return err
		}

		grpcServers, err := prepareGRPCServers(cfg, node, metrics.ServerAPIAuthRequests, metrics.ServerAPIRPCs)
		if err != nil {
			return err
		}

		wsServer := newWebSocketServer(cfg, node, app.Logger())
		adminServer := newAdminServer(cfg, node, reg, registryDisc)
		quicServer, err := newQUICServer(cfg, node)
		if err != nil {
			return err
		}
		kcpServer, err := newKCPServer(cfg, node)
		if err != nil {
			return err
		}

		app.OnPreStart(node.Run)
		components := []lynx.Service{wsServer, adminServer}
		components = append(components, grpcServers.Components()...)
		if quicServer != nil {
			components = append(components, quicServer)
		}
		if kcpServer != nil {
			components = append(components, kcpServer)
		}
		app.Register(components...)
		app.OnPreStop(func(ctx context.Context) error {
			// Drain all client connections before shutting down.
			node.Shutdown()
			// Release the pre-bound gRPC / QUIC / KCP listeners as a defensive measure.
			grpcServers.Close()
			if quicServer != nil {
				_ = quicServer.Close()
			}
			if kcpServer != nil {
				_ = kcpServer.Close()
			}
			// Stop the registry last: resolver watch goroutines, then the
			// backend's Pub/Sub watchers, then the dedicated client pool.
			// registryredis.New received a caller-built client, so its Close
			// does not close it — each layer is torn down explicitly (design
			// §4.7).
			if registryResolver != nil {
				_ = registryResolver.Close()
			}
			if registryDisc != nil {
				_ = registryDisc.Close()
			}
			if registryRedisClient != nil {
				_ = registryRedisClient.Close()
			}
			return nil
		})

		return nil
	},
		lynx.WithName("MessageLoop"),
		lynx.WithBindFlagsFunc(lynx.DefaultBindFlagsFunc),
		lynx.WithBindConfigFunc(bindConfigWithEnv),
		lynx.WithShutdownTimeout(30*time.Second),
		lynx.WithLoggerProvider(zap.NewLogger),
	)

	runner.Run()
}

// normalizeClusterOptions validates and normalizes cluster options from the
// config, mirroring cluster.ClusterOptions.Normalize() so the
// control-plane dependencies can be wired before the single NewCluster
// construction (the normalization result is passed back into NewCluster).
// The IncarnationID is left empty here: setupCluster allocates the monotonic
// node_epoch (KD-K27) before wiring the bus / lease manager, which need the
// final ID.
func normalizeClusterOptions(cfg *config.Config) (cluster.ClusterOptions, error) {
	if !cfg.Cluster.Enabled {
		return cluster.ClusterOptions{}, nil
	}
	nodeID := strings.TrimSpace(cfg.Cluster.NodeID)
	if nodeID == "" {
		return cluster.ClusterOptions{}, errors.New("cluster node_id is required when cluster is enabled")
	}
	backend := strings.TrimSpace(cfg.Cluster.Backend)
	if backend == "" {
		backend = "redis"
	}
	return cluster.ClusterOptions{
		Enabled: true,
		NodeID:  nodeID,
		Backend: backend,
	}, nil
}

// setupCluster creates and wires the cluster based on the provided config.
// For Redis-backed clusters it also configures the session directory, command bus,
// query store, node lease manager, projection repairer, and presence store.
func setupCluster(cfg *config.Config, node *runtime.Node, metrics *mlmetrics.Metrics) (*runtime.Cluster, error) {
	opts, err := normalizeClusterOptions(cfg)
	if err != nil {
		return nil, fmt.Errorf("invalid cluster config: %w", err)
	}

	if !opts.Enabled || opts.Backend != "redis" {
		cluster, err := runtime.NewCluster(opts, runtime.ClusterDependencies{})
		if err != nil {
			return nil, fmt.Errorf("invalid cluster config: %w", err)
		}
		return cluster, nil
	}

	deps := runtime.ClusterDependencies{}
	deps.SessionDirectory = redisbroker.NewSessionDirectory(cfg.Broker.Redis)

	// Allocate this process's generation BEFORE wiring anything that carries
	// the incarnation (bus channels, lease manager): the node_epoch INCR is
	// the only production source of IncarnationID (KD-K27). If the INCR is
	// impossible, startup is refused — never fall back to a random ID.
	epochAllocator, ok := deps.SessionDirectory.(cluster.NodeEpochAllocator)
	if !ok {
		return nil, errors.New("cluster node_epoch: redis session directory cannot allocate node epochs")
	}
	epoch, err := epochAllocator.NextNodeEpoch(context.Background(), opts.NodeID)
	if err != nil {
		return nil, fmt.Errorf("allocate cluster node_epoch: %w", err)
	}
	opts.IncarnationID = cluster.FormatNodeEpoch(epoch)
	log.InfoContext(context.Background(), "allocated cluster node epoch",
		"node_id", opts.NodeID, "incarnation_id", opts.IncarnationID, "node_epoch", epoch)

	// The command-bus HMAC key comes only from node configuration; a
	// misconfigured or unreadable key must refuse startup rather than run an
	// unprotected bus.
	hmacKey, err := cfg.Cluster.ResolveHMACKey()
	if err != nil {
		return nil, fmt.Errorf("invalid cluster config: %w", err)
	}
	deps.CommandBus = redisbroker.NewClusterCommandBus(cfg.Broker.Redis, opts.NodeID, opts.IncarnationID, hmacKey)
	deps.QueryStore = redisbroker.NewClusterQueryStore(cfg.Broker.Redis, opts.NodeID, opts.IncarnationID)
	deps.NodeLeaseManager = runtime.NewClusterNodeLeaseManager(
		deps.SessionDirectory,
		runtime.ClusterNodeLeaseManagerConfig{
			NodeID:        opts.NodeID,
			IncarnationID: opts.IncarnationID,
		},
	)
	// One repairer drives projection republish, dead-projection reaping,
	// user-index rebuild, and membership OnLeave (PR-KA-B4).
	deps.Repairer = runtime.NewClusterRepairer(node, deps.SessionDirectory, deps.QueryStore, runtime.ClusterRepairerConfig{})
	deps.CommandBus.SetHandler(node.ClusterCommandHandler())
	if metricsAware, ok := deps.CommandBus.(interface{ SetMetrics(*mlmetrics.Metrics) }); ok {
		metricsAware.SetMetrics(metrics)
	}

	cluster, err := runtime.NewCluster(opts, deps)
	if err != nil {
		return nil, fmt.Errorf("wire cluster: %w", err)
	}
	return cluster, nil
}

// newBroker creates a Broker instance based on the broker type in config.
func newBroker(cfg *config.Config) (stream.Broker, error) {
	brokerType := cfg.Broker.Type
	if brokerType == "" {
		brokerType = "memory" // default
	}
	switch brokerType {
	case "redis":
		return redisbroker.New(cfg.Broker.Redis), nil
	case "memory":
		return stream.NewMemoryBroker(stream.MemoryBrokerOptions{}), nil
	default:
		return nil, fmt.Errorf("unknown broker type: %s", brokerType)
	}
}

// newRegistryResolver builds the service-registry discovery stack (v1.1 PR-A,
// design §4.7): an independent Redis client (connection-pool isolation from
// the data-plane broker, design §4.4 rule 4; standalone or Cluster according
// to registry.redis), the registry-redis backend on
// top of it, and the node-level registry.Resolver. It returns nils when
// registry is disabled. The redis parameters are the ones config.Validate
// resolved (unset fields already inherited from broker.redis); the durations
// are known to parse, so a parse failure here falls back to the go-redis
// default rather than erroring. Ownership follows the "whoever builds it
// closes it" convention: registryredis.New does not close a caller-provided
// client, so the caller must close the Resolver, the backend, and the client.
func newRegistryResolver(cfg *config.Config) (*registry.Resolver, *registryredis.Client, redis.UniversalClient, error) {
	if !cfg.Registry.Enabled {
		return nil, nil, nil, nil
	}
	if cfg.Registry.Backend != "redis" {
		// Defensive: config.Validate already rejects any other backend.
		return nil, nil, nil, fmt.Errorf("unsupported registry.backend: %q", cfg.Registry.Backend)
	}
	rcfg := cfg.Registry.Redis
	var (
		client       redis.UniversalClient
		dialTimeout  time.Duration
		readTimeout  time.Duration
		writeTimeout time.Duration
	)
	if d, err := time.ParseDuration(rcfg.DialTimeout); err == nil {
		dialTimeout = d
	}
	if d, err := time.ParseDuration(rcfg.ReadTimeout); err == nil {
		readTimeout = d
	}
	if d, err := time.ParseDuration(rcfg.WriteTimeout); err == nil {
		writeTimeout = d
	}
	if rcfg.ClusterMode() {
		client = redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:        rcfg.EffectiveAddrs(),
			Password:     rcfg.Password,
			PoolSize:     rcfg.PoolSize,
			MinIdleConns: rcfg.MinIdleConns,
			DialTimeout:  dialTimeout,
			ReadTimeout:  readTimeout,
			WriteTimeout: writeTimeout,
		})
	} else {
		client = redis.NewClient(&redis.Options{
			Addr:         rcfg.Addr,
			Password:     rcfg.Password,
			DB:           rcfg.DB,
			PoolSize:     rcfg.PoolSize,
			MinIdleConns: rcfg.MinIdleConns,
			DialTimeout:  dialTimeout,
			ReadTimeout:  readTimeout,
			WriteTimeout: writeTimeout,
		})
	}
	disc := registryredis.New(client, registryredis.WithKeyPrefix(rcfg.KeyPrefix))
	return registry.NewResolver(disc), disc, client, nil
}

// setupProxy configures and registers backend proxy routes on node from the
// given config. The registry resolver (nil when the registry is disabled) is
// passed through for service-type proxies; SetupProxy rejects a service-type
// config without one.
func setupProxy(cfg *config.Config, node *runtime.Node, resolver *registry.Resolver) error {
	if len(cfg.Proxy) == 0 {
		return nil
	}
	proxyConfigs := make([]*proxyproxy.ProxyConfig, 0, len(cfg.Proxy))
	for _, p := range cfg.Proxy {
		pc, err := p.ToProxyConfig()
		if err != nil {
			return fmt.Errorf("invalid proxy config %s: %w", p.Name, err)
		}
		proxyConfigs = append(proxyConfigs, pc)
	}
	if err := node.SetupProxy(proxyConfigs, resolver); err != nil {
		return fmt.Errorf("failed to setup proxies: %w", err)
	}
	return nil
}

// buildWebSocketOptions translates the WebSocket transport config into
// ws.Options.
func buildWebSocketOptions(cfg *config.Config, logger *slog.Logger) ws.Options {
	wsOpts := ws.Options{
		Addr:        cfg.Transport.WebSocket.Addr,
		WsPath:      cfg.Transport.WebSocket.Path,
		TLSCertFile: cfg.Transport.WebSocket.TLS.CertFile,
		TLSKeyFile:  cfg.Transport.WebSocket.TLS.KeyFile,
		Compression: cfg.Transport.WebSocket.Compression,
	}
	if cfg.Transport.WebSocket.WriteTimeout == "" {
		// Unconfigured: keep the default 10s write timeout so slow consumers
		// cannot block broadcasts indefinitely.
		wsOpts.WriteTimeout = ws.DefaultWSWriteTimeout
	} else if d, err := time.ParseDuration(cfg.Transport.WebSocket.WriteTimeout); err == nil {
		// Explicitly configured (including "0" to disable the timeout).
		wsOpts.WriteTimeout = d
	}
	if cfg.Transport.WebSocket.ReadTimeout != "" {
		// Explicitly configured read deadline; otherwise the handler falls
		// back to its heartbeat-based default. Invalid durations are already
		// rejected by config.Validate, so parse errors are ignored here.
		if d, err := time.ParseDuration(cfg.Transport.WebSocket.ReadTimeout); err == nil {
			wsOpts.ReadTimeout = d
		}
	}
	if cfg.Transport.WebSocket.AllowAllOrigins || cfg.Transport.WebSocket.CheckOrigin { //nolint:staticcheck // backward compat
		logger.Info("setting websocket CheckOrigin to allow all origins")
		wsOpts.CheckOrigin = func(r *http.Request) bool { return true }
	} else if len(cfg.Transport.WebSocket.AllowedOrigins) > 0 {
		allowed := make(map[string]bool, len(cfg.Transport.WebSocket.AllowedOrigins))
		for _, o := range cfg.Transport.WebSocket.AllowedOrigins {
			allowed[o] = true
		}
		wsOpts.CheckOrigin = func(r *http.Request) bool {
			return allowed[r.Header.Get("Origin")]
		}
	}
	return wsOpts
}

// newWebSocketServer builds the WebSocket server component from config.
func newWebSocketServer(cfg *config.Config, node *runtime.Node, logger *slog.Logger) *ws.Server {
	return ws.NewServer(buildWebSocketOptions(cfg, logger), node)
}

// newQUICServer builds the optional QUIC client listener. A nil server is
// returned (without error) when transport.quic.addr is empty.
func newQUICServer(cfg *config.Config, node *runtime.Node) (*quic.Server, error) {
	if cfg.Transport.QUIC.Addr == "" {
		return nil, nil
	}
	opts := quic.Options{
		Addr:        cfg.Transport.QUIC.Addr,
		TLSCertFile: cfg.Transport.QUIC.TLS.CertFile,
		TLSKeyFile:  cfg.Transport.QUIC.TLS.KeyFile,
		Insecure:    cfg.Transport.QUIC.Insecure,
	}
	if cfg.Transport.QUIC.WriteTimeout == "" {
		opts.WriteTimeout = quic.DefaultWriteTimeout
	} else if d, err := time.ParseDuration(cfg.Transport.QUIC.WriteTimeout); err == nil {
		opts.WriteTimeout = d
	}
	if cfg.Transport.QUIC.ReadTimeout != "" {
		if d, err := time.ParseDuration(cfg.Transport.QUIC.ReadTimeout); err == nil {
			opts.ReadTimeout = d
		}
	}
	hb := node.GetHeartbeatConfig()
	if hb.IdleTimeout > 0 {
		// Keep the QUIC idle timeout above the application heartbeat so the
		// protocol-level idle check (3511) fires first.
		opts.MaxIdleTimeout = 2 * hb.IdleTimeout
		if opts.MaxIdleTimeout < quic.DefaultMaxIdleTimeout {
			opts.MaxIdleTimeout = quic.DefaultMaxIdleTimeout
		}
	}
	if hb.PingInterval > 0 {
		opts.KeepAlivePeriod = hb.PingInterval
	}
	return quic.NewServer(opts, node)
}

// newKCPServer builds the optional KCP client listener. A nil server is
// returned (without error) when transport.kcp.addr is empty.
func newKCPServer(cfg *config.Config, node *runtime.Node) (*kcp.Server, error) {
	if cfg.Transport.KCP.Addr == "" {
		return nil, nil
	}
	opts := kcp.Options{
		Addr:         cfg.Transport.KCP.Addr,
		TLSCertFile:  cfg.Transport.KCP.TLS.CertFile,
		TLSKeyFile:   cfg.Transport.KCP.TLS.KeyFile,
		Insecure:     cfg.Transport.KCP.Insecure,
		DataShards:   cfg.Transport.KCP.DataShards,
		ParityShards: cfg.Transport.KCP.ParityShards,
	}
	if cfg.Transport.KCP.WriteTimeout == "" {
		opts.WriteTimeout = kcp.DefaultWriteTimeout
	} else if d, err := time.ParseDuration(cfg.Transport.KCP.WriteTimeout); err == nil {
		opts.WriteTimeout = d
	}
	if cfg.Transport.KCP.ReadTimeout != "" {
		if d, err := time.ParseDuration(cfg.Transport.KCP.ReadTimeout); err == nil {
			opts.ReadTimeout = d
		}
	}
	return kcp.NewServer(opts, node)
}

// newAdminServer builds the HTTP admin server component (health + metrics,
// plus the registry directory API when registry discovery is enabled). When
// server.http.auth_token is set, every endpoint except /health requires a
// matching Bearer token. A non-loopback bind without a token is a
// config.Validate error (G5 fail-closed startup gate), so no
// unauthenticated non-loopback bind can reach runtime — the registry
// mutation endpoints lean on that same guard.
func newAdminServer(cfg *config.Config, node *runtime.Node, reg *prometheus.Registry, registryDisc *registryredis.Client) *lynxhttp.Server {
	adminAddr := cfg.Server.Http.Addr
	if adminAddr == "" {
		adminAddr = "127.0.0.1:8080"
	}
	var handler http.Handler
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/health", node.HealthHandler())
	if registryDisc != nil {
		// The registry-redis client is both the write side (Registry) and
		// the read side (Discovery) of the same directory the Resolver
		// consumes.
		mux.Handle("/registry/", registryhttp.New(registryDisc, registryDisc))
	}
	handler = mux
	if token := cfg.Server.Http.AuthToken; token != "" {
		handler = bearerAuthHandler(token, handler)
	}
	return lynxhttp.NewServer(handler, lynxhttp.WithAddr(adminAddr))
}

// warnPlaceholderCredentials logs a startup warning when a shipped
// repository-public placeholder credential is still configured (P0-5). The
// stock docker image boots with placeholders by design (an empty or missing
// credential would fail Validate's fail-closed gates), so the deployment
// must override them before the listeners are reachable; the warning makes
// a forgotten override visible instead of silently shipping a superadmin
// credential that is public in the repository.
func warnPlaceholderCredentials(cfg *config.Config) {
	for i, token := range cfg.Server.API.AuthTokens {
		if strings.HasPrefix(token, "change-me") {
			log.WarnContext(context.Background(),
				"server.api.auth_tokens contains the repository placeholder token: anyone who can reach the Server API listener acts as superadmin — override it (MESSAGELOOP_SERVER_API_AUTH_TOKENS) before exposing the port",
				"auth_tokens_index", i)
		}
	}
	if strings.HasPrefix(cfg.Server.Http.AuthToken, "change-me") {
		log.WarnContext(context.Background(),
			"server.http.auth_token is the repository placeholder: anyone who can reach the admin HTTP listener can read metrics and mutate the registry — override it (MESSAGELOOP_SERVER_HTTP_AUTH_TOKEN)")
	}
}

// bearerAuthHandler rejects requests without the exact Bearer token with
// 401. The comparison is constant-time.
//
// Exactly /health is exempt: platform health probes and the image
// HEALTHCHECK carry no credential, and the baked-in probe made every stock
// container permanently unhealthy (P0-5). The endpoint reveals only the
// broker/redis readiness booleans; /metrics and the /registry/ endpoints
// stay behind the gate.
func bearerAuthHandler(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		const prefix = "Bearer "
		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, prefix) || subtle.ConstantTimeCompare([]byte(header[len(prefix):]), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="messageloop-admin"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

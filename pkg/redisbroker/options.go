package redisbroker

import (
	"time"

	"github.com/messageloopio/messageloop/internal/config"
)

const (
	defaultStreamPrefix                   = "ml2:stream:"
	defaultPubSubPrefix                   = "ml2:pubsub:"
	defaultPresencePrefix                 = "ml2:presence:"
	defaultClusterPrefix                  = "ml2:cluster:"
	defaultClusterNodePrefix              = "ml2:cluster:node:"
	defaultClusterSessionLeasePrefix      = "ml2:cluster:session:lease:"
	defaultClusterSessionSnapshotPrefix   = "ml2:cluster:session:snapshot:"
	defaultClusterChannelPrefix           = "ml2:cluster:channel:"
	defaultEpochKey                       = "ml2:broker:epoch"
	clusterKeyTag                         = "{messageloop}"
	clusterModeStreamPrefix               = "ml2:" + clusterKeyTag + ":stream:"
	clusterModePubSubPrefix               = "ml2:" + clusterKeyTag + ":pubsub:"
	clusterModePresencePrefix             = "ml2:" + clusterKeyTag + ":presence:"
	clusterModePrefix                     = "ml2:" + clusterKeyTag + ":cluster:"
	clusterModeNodePrefix                 = "ml2:" + clusterKeyTag + ":cluster:node:"
	clusterModeSessionLeasePrefix         = "ml2:" + clusterKeyTag + ":cluster:session:lease:"
	clusterModeSessionSnapshotPrefix      = "ml2:" + clusterKeyTag + ":cluster:session:snapshot:"
	clusterModeChannelPrefix              = "ml2:" + clusterKeyTag + ":cluster:channel:"
	clusterModeEpochKey                   = "ml2:" + clusterKeyTag + ":broker:epoch"
	clusterModeCommandStreamDefaultPrefix = "ml2:" + clusterKeyTag + ":cluster:cmd:stream:"
	clusterModeCommandReplyDefaultPrefix  = "ml2:" + clusterKeyTag + ":cluster:cmd:reply:"
	clusterModeCommandStateDefaultPrefix  = "ml2:" + clusterKeyTag + ":cluster:cmd:state:"
	defaultStreamMaxLength                = 10000
	defaultHistoryTTL                     = 24 * time.Hour
	defaultPresenceTTL                    = 60 * time.Second
	defaultPoolSize                       = 10
	defaultMinIdleConns                   = 5
	defaultMaxRetries                     = 3
	defaultDialTimeout                    = 5 * time.Second
	defaultReadTimeout                    = 3 * time.Second
	defaultWriteTimeout                   = 3 * time.Second
)

// Options contains the configuration for the Redis broker.
type Options struct {
	// Cluster selects redis.ClusterClient and the hash-tagged key namespace.
	// Every MessageLoop key in cluster mode shares one hash tag so multi-key
	// Lua scripts and TxPipelines retain the same atomicity as standalone.
	// This is a single-slot compatibility mode, not shard scaling: preserving
	// atomic lease+stream fencing requires those keys to stay in one slot.
	Cluster                      bool
	Addrs                        []string
	Addr                         string
	Password                     string
	DB                           int
	PoolSize                     int
	MinIdleConns                 int
	MaxRetries                   int
	DialTimeout                  time.Duration
	ReadTimeout                  time.Duration
	WriteTimeout                 time.Duration
	StreamMaxLength              int64
	StreamApproximate            bool
	HistoryTTL                   time.Duration
	PresenceTTL                  time.Duration
	StreamPrefix                 string
	PubSubPrefix                 string
	PresencePrefix               string
	ClusterPrefix                string
	ClusterNodePrefix            string
	ClusterSessionLeasePrefix    string
	ClusterSessionSnapshotPrefix string
	ClusterChannelPrefix         string
	ClusterCommandStreamPrefix   string
	ClusterCommandReplyPrefix    string
	ClusterCommandStatePrefix    string
	// EpochKey is the Redis key holding the cluster-wide broker epoch.
	EpochKey string
}

// NewOptions creates Options from config.RedisConfig.
func NewOptions(cfg config.RedisConfig) *Options {
	clusterMode := cfg.ClusterMode()
	opts := &Options{
		Cluster:                      clusterMode,
		Addrs:                        cfg.EffectiveAddrs(),
		Addr:                         cfg.Addr,
		Password:                     cfg.Password,
		DB:                           cfg.DB,
		PoolSize:                     defaultPoolSize,
		MinIdleConns:                 defaultMinIdleConns,
		MaxRetries:                   defaultMaxRetries,
		DialTimeout:                  defaultDialTimeout,
		ReadTimeout:                  defaultReadTimeout,
		WriteTimeout:                 defaultWriteTimeout,
		StreamMaxLength:              defaultStreamMaxLength,
		StreamApproximate:            true,
		HistoryTTL:                   defaultHistoryTTL,
		PresenceTTL:                  defaultPresenceTTL,
		StreamPrefix:                 defaultStreamPrefix,
		PubSubPrefix:                 defaultPubSubPrefix,
		PresencePrefix:               defaultPresencePrefix,
		ClusterPrefix:                defaultClusterPrefix,
		ClusterNodePrefix:            defaultClusterNodePrefix,
		ClusterSessionLeasePrefix:    defaultClusterSessionLeasePrefix,
		ClusterSessionSnapshotPrefix: defaultClusterSessionSnapshotPrefix,
		ClusterChannelPrefix:         defaultClusterChannelPrefix,
		ClusterCommandStreamPrefix:   clusterCommandStreamPrefix,
		ClusterCommandReplyPrefix:    clusterCommandReplyPrefix,
		ClusterCommandStatePrefix:    clusterCommandStatePrefix,
		EpochKey:                     defaultEpochKey,
	}
	if clusterMode {
		opts.StreamPrefix = clusterModeStreamPrefix
		opts.PubSubPrefix = clusterModePubSubPrefix
		opts.PresencePrefix = clusterModePresencePrefix
		opts.ClusterPrefix = clusterModePrefix
		opts.ClusterNodePrefix = clusterModeNodePrefix
		opts.ClusterSessionLeasePrefix = clusterModeSessionLeasePrefix
		opts.ClusterSessionSnapshotPrefix = clusterModeSessionSnapshotPrefix
		opts.ClusterChannelPrefix = clusterModeChannelPrefix
		opts.ClusterCommandStreamPrefix = clusterModeCommandStreamDefaultPrefix
		opts.ClusterCommandReplyPrefix = clusterModeCommandReplyDefaultPrefix
		opts.ClusterCommandStatePrefix = clusterModeCommandStateDefaultPrefix
		opts.EpochKey = clusterModeEpochKey
	}

	if cfg.PoolSize > 0 {
		opts.PoolSize = cfg.PoolSize
	}
	if cfg.MinIdleConns > 0 {
		opts.MinIdleConns = cfg.MinIdleConns
	}
	if cfg.MaxRetries > 0 {
		opts.MaxRetries = cfg.MaxRetries
	}
	if cfg.DialTimeout != "" {
		if d, err := time.ParseDuration(cfg.DialTimeout); err == nil {
			opts.DialTimeout = d
		}
	}
	if cfg.ReadTimeout != "" {
		if d, err := time.ParseDuration(cfg.ReadTimeout); err == nil {
			opts.ReadTimeout = d
		}
	}
	if cfg.WriteTimeout != "" {
		if d, err := time.ParseDuration(cfg.WriteTimeout); err == nil {
			opts.WriteTimeout = d
		}
	}
	if cfg.StreamMaxLength > 0 {
		opts.StreamMaxLength = cfg.StreamMaxLength
	}
	if cfg.StreamApproximate {
		opts.StreamApproximate = cfg.StreamApproximate
	}
	if cfg.HistoryTTL != "" {
		if d, err := time.ParseDuration(cfg.HistoryTTL); err == nil {
			opts.HistoryTTL = d
		}
	}

	return opts
}

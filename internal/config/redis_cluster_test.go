package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedisConfig_ClusterModeAndEffectiveAddrs(t *testing.T) {
	standalone := RedisConfig{Addr: "127.0.0.1:6379"}
	assert.False(t, standalone.ClusterMode())
	assert.Equal(t, []string{"127.0.0.1:6379"}, standalone.EffectiveAddrs())

	listCluster := RedisConfig{Addrs: []string{" 127.0.0.1:7000 ", "", "127.0.0.1:7001"}}
	assert.True(t, listCluster.ClusterMode(), "addrs implies cluster mode")
	assert.Equal(t, []string{"127.0.0.1:7000", "127.0.0.1:7001"}, listCluster.EffectiveAddrs())

	explicitCluster := RedisConfig{
		Cluster: true,
		Addr:    "127.0.0.1:7000, 127.0.0.1:7001",
	}
	assert.True(t, explicitCluster.ClusterMode())
	assert.Equal(t, []string{"127.0.0.1:7000", "127.0.0.1:7001"}, explicitCluster.EffectiveAddrs())
}

func TestValidate_RedisCluster(t *testing.T) {
	base := func(redis RedisConfig) *Config {
		redis.StreamApproximate = true
		return &Config{
			Transport: validTransport(),
			Server:    validServer(),
			Broker: BrokerConfig{
				Type:  "redis",
				Redis: redis,
			},
		}
	}

	require.NoError(t, base(RedisConfig{
		Cluster: true,
		Addrs:   []string{"127.0.0.1:7000", "127.0.0.1:7001", "127.0.0.1:7002"},
	}).Validate())
	require.NoError(t, base(RedisConfig{
		Cluster: true,
		Addr:    "127.0.0.1:7000",
	}).Validate())
	require.NoError(t, base(RedisConfig{
		Cluster: true,
		Addr:    "127.0.0.1:7000,127.0.0.1:7001",
	}).Validate())
	require.NoError(t, base(RedisConfig{
		Addrs: []string{"127.0.0.1:7000", "127.0.0.1:7001"},
	}).Validate(), "addrs implies cluster mode without requiring the boolean")

	assert.ErrorContains(t, base(RedisConfig{
		Cluster: true,
	}).Validate(), "broker.redis.addrs is required")

	assert.ErrorContains(t, base(RedisConfig{
		Cluster: true,
		Addrs:   []string{"127.0.0.1:7000"},
		Addr:    "127.0.0.1:7001",
	}).Validate(), "addr and broker.redis.addrs cannot both be set")

	assert.ErrorContains(t, base(RedisConfig{
		Cluster: true,
		Addrs:   []string{"127.0.0.1:7000"},
		DB:      10,
	}).Validate(), "broker.redis.db must be 0")
}

func TestValidate_RegistryRedisClusterInheritance(t *testing.T) {
	base := func(reg RegistryConfig) *Config {
		return &Config{
			Transport: validTransport(),
			Server:    validServer(),
			Broker: BrokerConfig{
				Type: "redis",
				Redis: RedisConfig{
					Cluster:           true,
					Addrs:             []string{"127.0.0.1:7000", "127.0.0.1:7001"},
					Password:          "cluster-secret",
					StreamApproximate: true,
				},
			},
			Registry: reg,
		}
	}

	inherited := base(RegistryConfig{Enabled: true, Backend: "redis"})
	require.NoError(t, inherited.Validate())
	assert.True(t, inherited.Registry.Redis.ClusterMode())
	assert.Equal(t, []string{"127.0.0.1:7000", "127.0.0.1:7001"}, inherited.Registry.Redis.EffectiveAddrs())
	assert.Equal(t, "cluster-secret", inherited.Registry.Redis.Password)
	assert.Zero(t, inherited.Registry.Redis.DB)

	explicitStandalone := base(RegistryConfig{
		Enabled: true,
		Backend: "redis",
		Redis:   RegistryRedisConfig{Addr: "127.0.0.1:6380", DB: 3},
	})
	require.NoError(t, explicitStandalone.Validate())
	assert.False(t, explicitStandalone.Registry.Redis.ClusterMode(),
		"an explicit registry addr selects standalone even when the broker uses Redis Cluster")
	assert.Equal(t, "127.0.0.1:6380", explicitStandalone.Registry.Redis.Addr)
	assert.Equal(t, 3, explicitStandalone.Registry.Redis.DB)

	explicitCluster := base(RegistryConfig{
		Enabled: true,
		Backend: "redis",
		Redis:   RegistryRedisConfig{Cluster: true},
	})
	require.NoError(t, explicitCluster.Validate())
	assert.Equal(t, []string{"127.0.0.1:7000", "127.0.0.1:7001"}, explicitCluster.Registry.Redis.EffectiveAddrs())
}

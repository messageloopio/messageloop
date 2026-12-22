package runtime_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/config"
	"github.com/messageloopio/messageloop/internal/redistest"
	"github.com/messageloopio/messageloop/internal/stream"
)

func TestRedisCluster_NodeStartsAndPublishes(t *testing.T) {
	cfg := requireRuntimeRedisCluster(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	nodeID := "runtime-cluster-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	node := newClusterRedisTestNode(t, ctx, cfg, nodeID)
	channel := "dev:runtime-cluster-" + uuid.NewString()
	offset, err := node.Publish(channel, &stream.Publication{
		Payload: []byte("runtime-cluster"),
		Kind:    stream.PayloadKindText,
	})
	require.NoError(t, err)
	require.NotZero(t, offset)

	page, err := node.Broker().History(channel, 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Publications, 1)
	require.Equal(t, offset, page.Publications[0].Offset)
}

func requireRuntimeRedisCluster(t *testing.T) config.RedisConfig {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(redistest.ClusterAddrsEnv))
	if raw == "" {
		t.Skipf("Redis Cluster runtime integration test skipped: set %s", redistest.ClusterAddrsEnv)
	}
	addrs := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			addrs = append(addrs, trimmed)
		}
	}
	require.NotEmpty(t, addrs)
	return config.RedisConfig{
		Cluster:           true,
		Addrs:             addrs,
		Password:          firstNonEmptyForRuntime(os.Getenv("MESSAGELOOP_TEST_REDIS_PASSWORD"), os.Getenv("REDIS_PASSWORD")),
		StreamApproximate: true,
		DialTimeout:       "2s",
		ReadTimeout:       "2s",
		WriteTimeout:      "2s",
	}
}

func firstNonEmptyForRuntime(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

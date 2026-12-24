package redisbroker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/cluster"
	"github.com/messageloopio/messageloop/internal/config"
	"github.com/messageloopio/messageloop/internal/stream"
)

func TestAudit_DelayedSameOwnerDeleteDeletesNewerLease(t *testing.T) {
	cfg := requireCommandBusRedis(t)
	ctx := context.Background()
	directory := NewSessionDirectory(cfg)
	t.Cleanup(func() { _ = directory.Shutdown(ctx) })

	sessionID := "sess-audit-same-owner"
	first := &cluster.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-a",
		IncarnationID: "inc-a",
		LeaseVersion:  10,
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	ok, err := directory.CompareAndSwapSessionLease(ctx, nil, first, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)

	newer := &cluster.ClusterSessionLease{
		SessionID:     sessionID,
		NodeID:        "node-a",
		IncarnationID: "inc-a",
		LeaseVersion:  11,
		ExpiresAt:     time.Now().Add(time.Hour),
	}
	ok, err = directory.CompareAndSwapSessionLease(ctx, first, newer, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)

	deleter, ok := directory.(cluster.SessionLeaseOwnerDeleter)
	require.True(t, ok)
	deleted, err := deleter.DeleteSessionLeaseIfOwner(ctx, sessionID, "node-a", "inc-a")
	require.NoError(t, err)
	require.True(t, deleted, "current implementation deletes the newer same-owner lease")

	stored, err := directory.GetSessionLease(ctx, sessionID)
	require.NoError(t, err)
	require.Nil(t, stored, "current implementation does not compare lease version")
}

func newPhaseAAuditBroker(t *testing.T, redisCfg config.RedisConfig, denied ...string) *redisBroker {
	t.Helper()
	admin := redis.NewClient(&redis.Options{Addr: redisCfg.Addr, Password: redisCfg.Password, DB: redisCfg.DB})
	t.Cleanup(func() { _ = admin.Close() })

	user := "phasea-audit-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	password := "phasea-audit-pass"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	args := []any{"ACL", "SETUSER", user, "on", ">" + password, "~*", "+@all"}
	for _, command := range denied {
		args = append(args, "-"+command)
	}
	require.NoError(t, admin.Do(ctx, args...).Err())
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = admin.Do(cleanupCtx, "ACL", "DELUSER", user).Err()
	})

	broker := New(redisCfg).(*redisBroker)
	_ = broker.client.Close()
	broker.client = redis.NewClient(&redis.Options{
		Addr:     redisCfg.Addr,
		Username: user,
		Password: password,
		DB:       redisCfg.DB,
	})
	t.Cleanup(func() { _ = broker.client.Close() })
	return broker
}

func TestAudit_PublishCompensationFailureLeavesSeqIncremented(t *testing.T) {
	redisCfg := requireCommandBusRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for name, seqExists := range map[string]bool{"existing seq": true, "absent seq": false} {
		t.Run(name, func(t *testing.T) {
			broker := newPhaseAAuditBroker(t, redisCfg, "xadd", "set", "del")
			admin := redis.NewClient(&redis.Options{Addr: redisCfg.Addr, Password: redisCfg.Password, DB: redisCfg.DB})
			t.Cleanup(func() { _ = admin.Close() })

			channel := "dev:audit-compensation-" + uuid.NewString()
			streamKey := "ml2:stream:" + channel
			seqKey := "ml2:stream:seq:" + channel
			if seqExists {
				require.NoError(t, admin.Set(ctx, seqKey, 1, 0).Err())
			} else {
				require.NoError(t, admin.Del(ctx, seqKey).Err())
			}

			_, err := broker.Publish(channel, &stream.Publication{
				Payload: []byte("audit-compensation-failure"),
				Kind:    stream.PayloadKindText,
			})
			require.Error(t, err, "XADD must fail")

			seq, getErr := admin.Get(ctx, seqKey).Int64()
			require.NoError(t, getErr)
			if seqExists {
				require.Equal(t, int64(2), seq, "compensation failure must leave the incremented seq visible")
			} else {
				require.Equal(t, int64(1), seq, "compensation failure must leave the newly created seq visible")
			}
			require.EqualValues(t, 0, admin.XLen(ctx, streamKey).Val(), "no stream entry may be written")
		})
	}
}

package runtime_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/runtime"
	"github.com/messageloopio/messageloop/internal/session"
	"github.com/messageloopio/messageloop/internal/survey"
	shared "github.com/messageloopio/messageloop/protocol"
)

// TestClusterRedis_SurveyDefaultTimeoutReturnsRemoteResults pins the P0-1
// fix against a real two-node cluster. The broadcast now runs concurrently
// with the local collection, so a survey at the default timeout (5s, the
// ceiling is 10s) receives real remote answers instead of the
// UNKNOWN_FINAL_STATE error entry the serial broadcast produced: the remote
// node only starts its own localSurvey after the command arrives, which the
// old wait-then-broadcast ordering pushed past the sender's fixed command
// budget.
func TestClusterRedis_SurveyDefaultTimeoutReturnsRemoteResults(t *testing.T) {
	redisCfg := requireClusterRedis(t, clusterRedisIntegrationDB)
	ctx := context.Background()

	nodeA := newClusterRedisTestNode(t, ctx, redisCfg, "node-a")
	nodeB := newClusterRedisTestNode(t, ctx, redisCfg, "node-b")

	transportA := &integrationCapturingTransport{}
	clientA, _, err := runtime.NewClient(ctx, nodeA, transportA, shared.JSONMarshaler{})
	require.NoError(t, err)
	clientA.ForceTestIDs("sess-survey-to-a", "user-survey-to-a", "client-survey-to-a")
	require.NoError(t, nodeA.AddClient(clientA))

	transportB := &integrationCapturingTransport{}
	clientB, _, err := runtime.NewClient(ctx, nodeB, transportB, shared.JSONMarshaler{})
	require.NoError(t, err)
	clientB.ForceTestIDs("sess-survey-to-b", "user-survey-to-b", "client-survey-to-b")
	require.NoError(t, nodeB.AddClient(clientB))

	channel := "cluster-survey-timeout-" + uuid.NewString()
	require.NoError(t, nodeA.AddSubscription(ctx, channel, session.NewSubscriber(clientA, false)))
	require.NoError(t, nodeB.AddSubscription(ctx, channel, session.NewSubscriber(clientB, false)))
	transportA.clearMessages()
	transportB.clearMessages()

	var (
		results   []*survey.SurveyResult
		surveyErr error
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		results, surveyErr = nodeA.Survey(ctx, channel, []byte("cluster survey"), 5*time.Second)
	}()

	respondToSurvey(t, ctx, clientA, transportA, []byte("reply-a"))
	respondToSurvey(t, ctx, clientB, transportB, []byte("reply-b"))

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the cluster survey results")
	}

	require.NoError(t, surveyErr)
	require.Len(t, results, 2, "both nodes must report real answers at the default timeout")
	resultsBySession := make(map[string]*survey.SurveyResult, len(results))
	for _, result := range results {
		resultsBySession[result.SessionID] = result
	}
	require.Contains(t, resultsBySession, "sess-survey-to-b")
	require.NoError(t, resultsBySession["sess-survey-to-b"].Error,
		"a real remote answer must not be replaced by an UNKNOWN_FINAL_STATE error entry")
	require.Equal(t, []byte("reply-b"), resultsBySession["sess-survey-to-b"].Payload)

}

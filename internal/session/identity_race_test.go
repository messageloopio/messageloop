package session

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

// TestSession_HandlerIdentityIsRaceFree pins P2-4: a resume rewrites the
// session identity under c.mu (finishConnect), while the superseded shell's
// read loop may still be dispatching handlers. Every handler must take the
// identity under the lock — a raw field read here is a data race that a
// normal functional test would never notice, so this test only proves its
// point under -race.
func TestSession_HandlerIdentityIsRaceFree(t *testing.T) {
	rt := newFakeRuntime()
	transport := &mockTransport{}
	c, _, err := NewClient(context.Background(), rt, transport, JSONMarshaler{})
	require.NoError(t, err)
	c.ForceTestIDs("sess-1", "user-1", "client-1")
	c.MarkAuthenticated()
	require.NoError(t, rt.hub.Add(c))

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
			// The resume path's write shape: three fields under c.mu.
			c.mu.Lock()
			c.client = "client-2"
			c.session = "sess-2"
			c.user = "user-2"
			c.mu.Unlock()
			time.Sleep(time.Microsecond)
		}
	}()

	for i := 0; i < 200; i++ {
		in := &clientpb.InboundMessage{
			Id: fmt.Sprintf("pub-%d", i),
			Envelope: &clientpb.InboundMessage_Publish{Publish: &clientpb.Publish{
				Channel: "chat",
				Payload: &sharedv2.Payload{Data: &sharedv2.Payload_Text{Text: "x"}},
			}},
		}
		_ = c.HandleMessage(context.Background(), in)
	}
	close(stop)
	writer.Wait()
}

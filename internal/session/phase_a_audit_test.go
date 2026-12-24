package session

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

func TestAudit_IdempotencyKeyIgnored_PublishTwice(t *testing.T) {
	for _, transient := range []bool{false, true} {
		t.Run(map[bool]string{false: "persistent", true: "transient"}[transient], func(t *testing.T) {
			runtime := &publishAckRuntime{fakeRuntime: newFakeRuntime()}
			transport := newScriptedTransport()
			transport.unblock()

			session, _, err := NewClient(context.Background(), runtime, transport, JSONMarshaler{})
			require.NoError(t, err)
			session.ForceTestIDs("sess-audit-idempotency", "user-1", "client-1")
			session.SetNamespaceForTest("acme")
			require.NoError(t, runtime.AddClient(session))

			for i := 0; i < 2; i++ {
				inbound := &clientpb.InboundMessage{
					Id: "publish-audit-idempotency",
					Envelope: &clientpb.InboundMessage_Publish{Publish: &clientpb.Publish{
						Channel:        "acme:chat",
						Transient:      transient,
						IdempotencyKey: "same-idempotency-key",
						Payload:        &sharedv2.Payload{Data: &sharedv2.Payload_Text{Text: "x"}},
					}},
				}
				require.NoError(t, session.HandleMessage(context.Background(), inbound))
			}

			require.Equal(t, int32(2), runtime.publishCalls.Load(),
				"current implementation ignores the idempotency key and publishes twice")
		})
	}
}

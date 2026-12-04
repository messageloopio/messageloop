package grpc_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	googlegrpc "google.golang.org/grpc"

	"github.com/messageloopio/messageloop/internal/runtime"
	"github.com/messageloopio/messageloop/internal/wire"
	"github.com/messageloopio/messageloop/pkg/transport/grpc"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
	sharedpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

// TestGRPC_ClientStream_PubSub verifies the full gRPC client-streaming pub/sub
// flow: client A subscribes to a channel, client B publishes, client A receives.
func TestGRPC_ClientStream_PubSub(t *testing.T) {
	ctx := t.Context()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))
	t.Cleanup(node.Shutdown)

	server, err := grpc.PrepareClientServer(grpc.Options{
		Addr:         "127.0.0.1:0",
		WriteTimeout: 5 * time.Second,
	}, node)
	require.NoError(t, err)
	startPreparedServer(t, server)

	conn := dialPreparedServer(t, server.Addr())

	// Client A: connect + subscribe
	streamA, connA := connectClientStream(t, conn, "sub-client")
	require.NotEmpty(t, connA.GetSessionId())

	err = streamA.Send(&clientpb.InboundMessage{
		Id: "sub-1",
		Envelope: &clientpb.InboundMessage_Subscribe{
			Subscribe: &clientpb.Subscribe{
				Subscriptions: []*clientpb.Subscription{{Channel: "grpc-ch"}},
			},
		},
	})
	require.NoError(t, err)
	outA, err := streamA.Recv()
	require.NoError(t, err)
	require.NotNil(t, outA.GetSubscribeAck(), "expected subscribe_ack, got: %v", outA)

	// Client B: connect + publish
	streamB, _ := connectClientStream(t, conn, "pub-client")
	err = streamB.Send(&clientpb.InboundMessage{
		Id: "pub-1",
		Envelope: &clientpb.InboundMessage_Publish{
			Publish: &clientpb.Publish{
				Channel: "grpc-ch",
				Payload: &sharedpb.Payload{Data: &sharedpb.Payload_Text{Text: "hello gRPC"}},
			},
		},
	})
	require.NoError(t, err)
	outB, err := streamB.Recv()
	require.NoError(t, err)
	require.NotNil(t, outB.GetPublishAck(), "expected publish_ack, got: %v", outB)

	// Client A: should receive the publication
	outPub, err := streamA.Recv()
	require.NoError(t, err)
	require.NotNil(t, outPub.GetPublication(), "expected publication, got: %v", outPub)

	msgs := outPub.GetPublication().GetMessages()
	require.Len(t, msgs, 1)
	require.Equal(t, "grpc-ch", msgs[0].Channel)
}

// TestGRPC_ClientStream_SubscribeUnsubscribe verifies that unsubscribing stops
// message delivery through the gRPC streaming transport.
func TestGRPC_ClientStream_SubscribeUnsubscribe(t *testing.T) {
	ctx := t.Context()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))
	t.Cleanup(node.Shutdown)

	server, err := grpc.PrepareClientServer(grpc.Options{Addr: "127.0.0.1:0"}, node)
	require.NoError(t, err)
	startPreparedServer(t, server)

	conn := dialPreparedServer(t, server.Addr())

	// Connect and subscribe
	stream, _ := connectClientStream(t, conn, "unsub-test")
	err = stream.Send(&clientpb.InboundMessage{
		Id: "sub-1",
		Envelope: &clientpb.InboundMessage_Subscribe{
			Subscribe: &clientpb.Subscribe{
				Subscriptions: []*clientpb.Subscription{{Channel: "temp-ch"}},
			},
		},
	})
	require.NoError(t, err)
	out, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, out.GetSubscribeAck())

	require.Equal(t, 1, node.Hub().NumSubscribers("temp-ch"))

	// Unsubscribe
	err = stream.Send(&clientpb.InboundMessage{
		Id: "unsub-1",
		Envelope: &clientpb.InboundMessage_Unsubscribe{
			Unsubscribe: &clientpb.Unsubscribe{
				Subscriptions: []*clientpb.Subscription{{Channel: "temp-ch"}},
			},
		},
	})
	require.NoError(t, err)
	out, err = stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, out.GetUnsubscribeAck())

	require.Equal(t, 0, node.Hub().NumSubscribers("temp-ch"))
}

// TestGRPC_ClientStream_MultipleSubscribers verifies broadcast delivery to
// multiple gRPC streaming subscribers on the same channel.
func TestGRPC_ClientStream_MultipleSubscribers(t *testing.T) {
	ctx := t.Context()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))
	t.Cleanup(node.Shutdown)

	server, err := grpc.PrepareClientServer(grpc.Options{
		Addr:         "127.0.0.1:0",
		WriteTimeout: 5 * time.Second,
	}, node)
	require.NoError(t, err)
	startPreparedServer(t, server)

	conn := dialPreparedServer(t, server.Addr())
	const numSubs = 3

	streams := make([]googlegrpc.BidiStreamingClient[clientpb.InboundMessage, clientpb.OutboundMessage], numSubs)
	for i := 0; i < numSubs; i++ {
		s, _ := connectClientStream(t, conn, "multi-sub-"+string(rune('A'+i)))
		streams[i] = s
		err = s.Send(&clientpb.InboundMessage{
			Id: "sub",
			Envelope: &clientpb.InboundMessage_Subscribe{
				Subscribe: &clientpb.Subscribe{
					Subscriptions: []*clientpb.Subscription{{Channel: "multi-ch"}},
				},
			},
		})
		require.NoError(t, err)
		out, err := s.Recv()
		require.NoError(t, err)
		require.NotNil(t, out.GetSubscribeAck())
	}

	// Publish from a separate client
	pub, _ := connectClientStream(t, conn, "multi-publisher")
	err = pub.Send(&clientpb.InboundMessage{
		Id: "pub",
		Envelope: &clientpb.InboundMessage_Publish{
			Publish: &clientpb.Publish{
				Channel: "multi-ch",
				Payload: &sharedpb.Payload{Data: &sharedpb.Payload_Text{Text: "broadcast"}},
			},
		},
	})
	require.NoError(t, err)
	_, err = pub.Recv() // publish_ack
	require.NoError(t, err)

	// All subscribers should receive the publication. Fellow subscribers'
	// presence events may arrive first (PR-04a first-class presence), so
	// skip every non-publication envelope.
	for i := 0; i < numSubs; i++ {
		var out *clientpb.OutboundMessage
		for out == nil || out.GetPublication() == nil {
			got, err := streams[i].Recv()
			require.NoError(t, err)
			out = got
		}
		require.NotNil(t, out.GetPublication(), "subscriber %d did not receive publication", i)
	}
}

// TestGRPC_ClientStream_DisconnectCleansUp verifies that closing a gRPC stream
// removes the client's subscriptions from the hub.
func TestGRPC_ClientStream_DisconnectCleansUp(t *testing.T) {
	ctx := t.Context()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))
	t.Cleanup(node.Shutdown)

	server, err := grpc.PrepareClientServer(grpc.Options{Addr: "127.0.0.1:0"}, node)
	require.NoError(t, err)
	startPreparedServer(t, server)

	conn := dialPreparedServer(t, server.Addr())

	// Create a separate dial so we can close it independently.
	conn2 := dialPreparedServer(t, server.Addr())

	stream, err := clientpb.NewMessageLoopServiceClient(conn2).MessageLoop(context.Background())
	require.NoError(t, err)

	// Connect
	err = stream.Send(&clientpb.InboundMessage{
		Id:       "conn",
		Envelope: &clientpb.InboundMessage_Connect{Connect: &clientpb.Connect{Version: "2.0.0", ClientId: "cleanup-grpc"}},
	})
	require.NoError(t, err)
	out, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, out.GetConnected())

	// Subscribe
	err = stream.Send(&clientpb.InboundMessage{
		Id: "sub",
		Envelope: &clientpb.InboundMessage_Subscribe{
			Subscribe: &clientpb.Subscribe{
				Subscriptions: []*clientpb.Subscription{{Channel: "cleanup-ch"}},
			},
		},
	})
	require.NoError(t, err)
	out, err = stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, out.GetSubscribeAck())

	require.Equal(t, 1, node.Hub().NumSubscribers("cleanup-ch"))

	// Close the stream
	require.NoError(t, stream.CloseSend())

	// Wait for the hub to be cleaned up
	require.Eventually(t, func() bool {
		return node.Hub().NumSubscribers("cleanup-ch") == 0
	}, 3*time.Second, 50*time.Millisecond)

	// Verify we can still connect from conn (original dial)
	_, connected := connectClientStream(t, conn, "still-alive")
	require.NotEmpty(t, connected.GetSessionId())
}

// TestGRPC_ClientStream_ServerDisconnectEndsStream pins the P0-6 fix: a
// server-initiated disconnect (fencing, takeover, slow consumer, idle
// heartbeat) writes the disconnect envelope and must END the stream, not
// just park the client in Recv until the peer hangs up. Before the fix the
// client received the envelope and then blocked forever on the next Recv,
// leaking the server handler goroutine and never entering the SDK reconnect
// path.
func TestGRPC_ClientStream_ServerDisconnectEndsStream(t *testing.T) {
	ctx := context.Background()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))
	t.Cleanup(node.Shutdown)

	server, err := grpc.PrepareClientServer(grpc.Options{Addr: "127.0.0.1:0"}, node)
	require.NoError(t, err)
	startPreparedServer(t, server)
	conn := dialPreparedServer(t, server.Addr())

	stream, err := clientpb.NewMessageLoopServiceClient(conn).MessageLoop(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.CloseSend() })

	require.NoError(t, stream.Send(&clientpb.InboundMessage{
		Id:       "conn",
		Envelope: &clientpb.InboundMessage_Connect{Connect: &clientpb.Connect{Version: "2.0.0", ClientId: "server-disconnect-p06"}},
	}))
	out, err := stream.Recv()
	require.NoError(t, err)
	sessionID := out.GetConnected().GetSessionId()
	require.NotEmpty(t, sessionID)

	ok, err := node.DisconnectSession(ctx, sessionID, protocol.Disconnect{Code: 3505, Reason: "test: server-initiated disconnect"})
	require.NoError(t, err)
	require.True(t, ok)

	// The disconnect envelope must arrive with the code in its metadata.
	envelope, err := stream.Recv()
	require.NoError(t, err, "the disconnect envelope must reach the client")
	disconnect := envelope.GetError()
	require.NotNil(t, disconnect)
	require.Equal(t, "DISCONNECT_ERROR", disconnect.GetCode())

	// And the server must finish the stream: Recv returns promptly with no
	// client-side cancel.
	type recvOutcome struct {
		err error
	}
	recvCh := make(chan recvOutcome, 1)
	go func() {
		_, err := stream.Recv()
		recvCh <- recvOutcome{err: err}
	}()
	select {
	case outcome := <-recvCh:
		require.Error(t, outcome.err, "the server must terminate the stream after the disconnect envelope")
		require.True(t, node.Hub().LookupSession(sessionID) == nil, "the disconnected session must leave the hub")
	case <-time.After(3 * time.Second):
		t.Fatal("Recv still blocked 3s after the disconnect envelope: the server did not finish the stream (P0-6 regression)")
	}
}

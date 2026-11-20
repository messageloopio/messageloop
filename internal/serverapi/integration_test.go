package serverapi_test

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/messageloopio/messageloop/internal/authz"
	"github.com/messageloopio/messageloop/internal/runtime"
	"github.com/messageloopio/messageloop/internal/serverapi"
	"github.com/messageloopio/messageloop/internal/session"
	"github.com/messageloopio/messageloop/internal/stream"
	"github.com/messageloopio/messageloop/internal/wire"
	"github.com/messageloopio/messageloop/protocol"
	serverv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/server/v2"
	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

const bufSize = 1024 * 1024

func startTestGRPCServer(t *testing.T, node *runtime.Node) serverv2.APIServiceClient {
	t.Helper()

	lis := bufconn.Listen(bufSize)
	s := grpc.NewServer(
		// The production Server API listener authenticates via the auth chain;
		// this bufconn fixture attaches the static superadmin identity
		// directly (design §2.1: ["*"] scope, node ceiling caps).
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			return handler(serverapi.WithAPIIdentity(ctx, authz.APIIdentity{
				KeyID:      "static-token",
				Namespaces: []string{"*"},
				Caps:       node.APICapabilities(),
			}), req)
		}),
	)
	serverv2.RegisterAPIServiceServer(s, serverapi.NewAPIServiceHandler(node))
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.GracefulStop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return serverv2.NewAPIServiceClient(conn)
}

// mockTransport is a minimal no-op transport for test clients.
type mockTransport struct{ closed bool }

func (m *mockTransport) Write([]byte) error              { return nil }
func (m *mockTransport) WriteMany(...[]byte) error       { return nil }
func (m *mockTransport) Healthy() error                  { return nil }
func (m *mockTransport) Close(protocol.Disconnect) error { m.closed = true; return nil }
func (m *mockTransport) RemoteAddr() string              { return "127.0.0.1:0" }

func addTestClient(t *testing.T, node *runtime.Node, sessionID, userID string) *session.Client {
	t.Helper()
	ctx := context.Background()
	transport := &mockTransport{}
	client, _, err := runtime.NewClient(ctx, node, transport, shared.ProtobufMarshaler{})
	require.NoError(t, err)
	// Force deterministic IDs for testing
	client.ForceTestIDs(sessionID, userID, "client-"+sessionID)
	require.NoError(t, node.AddClient(client))
	return client
}

func TestGRPC_ServerAPI_PublishAndDisconnect(t *testing.T) {
	ctx := t.Context()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))

	api := startTestGRPCServer(t, node)

	// Add a test client and subscribe
	client := addTestClient(t, node, "sess-1", "user-1")
	require.NoError(t, node.AddSubscription(ctx, "chat", session.NewSubscriber(client, false)))

	// Publish via API
	_, err := api.Publish(ctx, &serverv2.PublishRequest{
		RequestId: "req-1",
		Publications: []*serverv2.Publication{{
			Id:          "pub-1",
			Destination: &serverv2.Publication_Destination{Channels: []string{"dev:chat"}},
			Payload:     &sharedv2.Payload{Data: &sharedv2.Payload_Text{Text: "hello"}},
		}},
	})
	require.NoError(t, err)

	// Disconnect via API
	resp, err := api.Disconnect(ctx, &serverv2.DisconnectRequest{
		Sessions: []string{"sess-1"},
		Code:     3000,
		Reason:   "test disconnect",
	})
	require.NoError(t, err)
	require.True(t, resp.Results["sess-1"])
}

func TestGRPC_ServerAPI_SubscribeUnsubscribe(t *testing.T) {
	ctx := t.Context()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))

	api := startTestGRPCServer(t, node)
	_ = addTestClient(t, node, "sess-2", "user-2")

	// Subscribe via API
	subResp, err := api.Subscribe(ctx, &serverv2.SubscribeRequest{
		SessionId: "sess-2",
		Channels:  []string{"dev:news", "dev:sports"},
	})
	require.NoError(t, err)
	require.True(t, subResp.Results["dev:news"])
	require.True(t, subResp.Results["dev:sports"])

	// GetChannels — should show the subscribed channels
	chResp, err := api.GetChannels(ctx, &serverv2.GetChannelsRequest{})
	require.NoError(t, err)
	channelNames := make(map[string]int32)
	for _, ch := range chResp.Channels {
		channelNames[ch.Name] = ch.Subscribers
	}
	require.Equal(t, int32(1), channelNames["dev:news"])
	require.Equal(t, int32(1), channelNames["dev:sports"])

	// Unsubscribe via API
	unsubResp, err := api.Unsubscribe(ctx, &serverv2.UnsubscribeRequest{
		SessionId: "sess-2",
		Channels:  []string{"dev:news"},
	})
	require.NoError(t, err)
	require.True(t, unsubResp.Results["dev:news"])

	// GetChannels — "dev:news" should be gone
	chResp2, err := api.GetChannels(ctx, &serverv2.GetChannelsRequest{})
	require.NoError(t, err)
	channelNames2 := make(map[string]int32)
	for _, ch := range chResp2.Channels {
		channelNames2[ch.Name] = ch.Subscribers
	}
	require.Zero(t, channelNames2["dev:news"])
	require.Equal(t, int32(1), channelNames2["dev:sports"])
}

func TestGRPC_ServerAPI_GetHistory(t *testing.T) {
	ctx := t.Context()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))

	api := startTestGRPCServer(t, node)

	// Publish some messages to build history
	for i := 0; i < 3; i++ {
		_, err := node.Publish("dev:history-ch", &stream.Publication{Payload: []byte("msg"), Kind: stream.PayloadKindBinary})
		require.NoError(t, err)
	}

	// Small delay for broker to process
	time.Sleep(50 * time.Millisecond)

	resp, err := api.GetHistory(ctx, &serverv2.GetHistoryRequest{
		Channel: "dev:history-ch",
		Limit:   10,
	})
	require.NoError(t, err)
	require.Len(t, resp.Publications, 3)
	require.Equal(t, uint64(1), resp.Publications[0].Position.GetOffset())
	require.Equal(t, uint64(3), resp.Publications[2].Position.GetOffset())
}

// TestGRPC_ServerAPI_Publish_JSONPayload verifies that a Payload_Json published
// through the admin API is stored as valid JSON (P0-3).
func TestGRPC_ServerAPI_Publish_JSONPayload(t *testing.T) {
	ctx := t.Context()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))

	api := startTestGRPCServer(t, node)

	payloadStruct, err := structpb.NewStruct(map[string]interface{}{
		"hello": "world",
		"n":     float64(7),
	})
	require.NoError(t, err)

	_, err = api.Publish(ctx, &serverv2.PublishRequest{
		RequestId: "req-1",
		Publications: []*serverv2.Publication{{
			Id:          "pub-1",
			Destination: &serverv2.Publication_Destination{Channels: []string{"dev:json-admin"}},
			Payload:     &sharedv2.Payload{Data: &sharedv2.Payload_Json{Json: payloadStruct}},
			Options:     &serverv2.Publication_Options{AddHistory: true},
		}},
	})
	require.NoError(t, err)

	page, err := node.Broker().History("dev:json-admin", 0, 0)
	require.NoError(t, err)
	pubs := page.Pubs()
	require.Len(t, pubs, 1)
	require.Equal(t, stream.PayloadKindJSON, pubs[0].Kind)

	var decoded map[string]interface{}
	require.NoError(t, json.Unmarshal(pubs[0].Payload, &decoded))
	require.Equal(t, "world", decoded["hello"])
	require.Equal(t, float64(7), decoded["n"])
}

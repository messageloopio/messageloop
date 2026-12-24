package grpc_test

import (
	"context"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/runtime"
	"github.com/messageloopio/messageloop/internal/wire"
	"github.com/messageloopio/messageloop/pkg/transport/grpc"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
)

func blockedGRPCRecvPumpGoroutines() int {
	buf := make([]byte, 1<<20)
	n := goruntime.Stack(buf, true)
	if n == len(buf) {
		buf = make([]byte, 4<<20)
		n = goruntime.Stack(buf, true)
	}
	count := 0
	for _, block := range strings.Split(string(buf[:n]), "\n\n") {
		if strings.Contains(block, "(*gRPCHandler).MessageLoop.func") &&
			strings.Contains(block, "chan send") {
			count++
		}
	}
	return count
}

func TestAudit_GRPCServerDisconnectLeavesRecvPumpBlocked(t *testing.T) {
	ctx := context.Background()
	node := runtime.NewNode(nil)
	require.NoError(t, node.Run(ctx))
	t.Cleanup(node.Shutdown)

	server, err := grpc.PrepareClientServer(grpc.Options{Addr: "127.0.0.1:0"}, node)
	require.NoError(t, err)
	startPreparedServer(t, server)
	conn := dialPreparedServer(t, server.Addr())

	stream, err := clientpb.NewMessageLoopServiceClient(conn).MessageLoop(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.CloseSend() })

	require.NoError(t, stream.Send(&clientpb.InboundMessage{
		Id:       "conn",
		Envelope: &clientpb.InboundMessage_Connect{Connect: &clientpb.Connect{Version: "2.0.0", ClientId: "audit-recv-pump"}},
	}))
	out, err := stream.Recv()
	require.NoError(t, err)
	sessionID := out.GetConnected().GetSessionId()
	require.NotEmpty(t, sessionID)

	ok, err := node.DisconnectSession(ctx, sessionID, protocol.Disconnect{Code: 3505, Reason: "audit: server disconnect"})
	require.NoError(t, err)
	require.True(t, ok)

	_, err = stream.Recv()
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Error(t, err)

	require.Eventually(t, func() bool {
		return blockedGRPCRecvPumpGoroutines() > 0
	}, 3*time.Second, 20*time.Millisecond,
		"current handler returns on closeCh while the Recv pump remains blocked sending to recvCh")
}

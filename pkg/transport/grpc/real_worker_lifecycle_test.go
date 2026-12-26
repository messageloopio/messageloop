package grpc

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	protocol "github.com/deeplooplabs/messageloop/internal/wire"
	clientpb "github.com/deeplooplabs/messageloop/protocol/genproto/messageloop/client/v2"
)

type sendMsgRecorder struct {
	clientpb.MessageLoopService_MessageLoopServer
	entered chan struct{}
	once    sync.Once
}

func (s *sendMsgRecorder) SendMsg(message any) error {
	first := false
	s.once.Do(func() {
		first = true
		close(s.entered)
	})
	if first {
		<-s.Context().Done()
		return s.Context().Err()
	}
	select {
	case <-s.Context().Done():
		return s.Context().Err()
	default:
	}
	return s.MessageLoopService_MessageLoopServer.SendMsg(message)
}

type auditMessageLoopService struct {
	clientpb.UnimplementedMessageLoopServiceServer
	handler func(clientpb.MessageLoopService_MessageLoopServer) error
}

func (s *auditMessageLoopService) MessageLoop(stream clientpb.MessageLoopService_MessageLoopServer) error {
	return s.handler(stream)
}

func TestAudit_RealGRPCTransportWorkerExitsAfterClose(t *testing.T) {
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer(
		grpc.ForceServerCodec(&RawCodec{}),
		grpc.InitialWindowSize(64*1024),
		grpc.InitialConnWindowSize(64*1024),
		grpc.MaxSendMsgSize(4<<20),
	)
	t.Cleanup(server.Stop)

	transportCh := make(chan *Transport, 1)
	entered := make(chan struct{})
	closeSignal := make(chan struct{})

	service := &auditMessageLoopService{
		handler: func(stream clientpb.MessageLoopService_MessageLoopServer) error {
			recorder := &sendMsgRecorder{
				MessageLoopService_MessageLoopServer: stream,
				entered:                              entered,
			}
			transport := newGRPCTransport(recorder, "audit-addr", 10*time.Second)
			transportCh <- transport
			<-closeSignal
			return nil
		},
	}
	clientpb.RegisterMessageLoopServiceServer(server, service)
	go func() { _ = server.Serve(listener) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// NewClient defaults to the dns scheme, so name the pass-through one
	// explicitly: the dialer below ignores the address and uses bufconn.
	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithInitialWindowSize(64*1024),
		grpc.WithInitialConnWindowSize(64*1024),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(4<<20)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	client := clientpb.NewMessageLoopServiceClient(conn)
	stream, err := client.MessageLoop(ctx)
	require.NoError(t, err)
	_ = stream

	var transport *Transport
	select {
	case transport = <-transportCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server never created the transport")
	}

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- transport.WriteMany(bytes.Repeat([]byte("x"), 1024*1024))
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("SendMsg never entered")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- transport.Close(protocol.Disconnect{Code: 3502, Reason: "audit close"})
	}()
	select {
	case err := <-closeDone:
		require.Error(t, err, "Close should report the disconnect frame timeout while SendMsg is blocked")
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked indefinitely")
	}

	close(closeSignal)
	select {
	case <-transport.workerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("gRPC transport worker did not exit after stream teardown")
	}

	select {
	case err := <-writeDone:
		require.ErrorIs(t, err, ErrTransportClosed)
	case <-time.After(2 * time.Second):
		t.Fatal("WriteMany did not unblock after Close")
	}
}

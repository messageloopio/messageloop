package grpc

import (
	"fmt"
	"io"
	"time"

	"github.com/lynxland/x/log"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/messageloopio/messageloop/internal/runtime"
	"github.com/messageloopio/messageloop/internal/session"
	"github.com/messageloopio/messageloop/protocol"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
)

type gRPCHandler struct {
	clientpb.UnimplementedMessageLoopServiceServer
	node         *runtime.Node
	writeTimeout time.Duration
}

func (h *gRPCHandler) MessageLoop(stream googlegrpc.BidiStreamingServer[clientpb.InboundMessage, clientpb.OutboundMessage]) (err error) {
	// grpc-go runs this handler on a bare goroutine with no recovery
	// (P1-12): one panic — a malformed frame hitting an unguarded path —
	// would take down every client on the process. Recover here, close the
	// transport with the internal code so the client gets a real reason,
	// and let the stream end with an Internal error.
	defer func() {
		if r := recover(); r != nil {
			log.ErrorContext(stream.Context(), "panic in grpc message loop",
				fmt.Errorf("panic: %v", r))
			err = status.Error(codes.Internal, "internal server error")
		}
	}()

	// Get peer info for remote address
	var remoteAddr string
	if p, ok := peer.FromContext(stream.Context()); ok {
		remoteAddr = p.Addr.String()
	}
	transport := newGRPCTransport(stream, remoteAddr, h.writeTimeout)
	client, closeFn, err := runtime.NewClient(stream.Context(), h.node, transport, shared.ProtobufMarshaler{}, session.WithProtocol("grpc"))
	if err != nil {
		return err
	}
	defer func() { _ = closeFn() }()
	ctx := stream.Context()
	ctx = log.Context(ctx, log.FromContext(ctx), "client_id", client.SessionID())

	// Pump Recv off the handler goroutine. stream.Recv blocks until a frame
	// or a stream error arrives, but a server-initiated disconnect
	// (Transport.Close) delivers the disconnect envelope without ending the
	// RPC — before the pump, the handler below stayed parked inside Recv
	// until the peer hung up, leaking the handler goroutine and leaving the
	// client stranded in Recv with a server that considers the session gone
	// (P0-6). Returning from MessageLoop once closeCh fires is what actually
	// ends the stream server-side; the pump then unwinds as soon as the RPC
	// teardown unblocks its pending Recv. The unbuffered handoff keeps at
	// most one frame pipelined and one Recv in flight, which is what
	// grpc-go's Recv contract allows.
	type recvResult struct {
		in  *clientpb.InboundMessage
		err error
	}
	recvCh := make(chan recvResult)
	go func() {
		for {
			in, err := stream.Recv()
			if err == io.EOF {
				recvCh <- recvResult{err: io.EOF}
				return
			}
			recvCh <- recvResult{in: in, err: err}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-transport.closeCh:
			// Server-initiated disconnect (fencing, takeover, slow
			// consumer, idle heartbeat): the disconnect envelope is already
			// on (or in flight to) the wire; end the RPC so the client's
			// Recv unblocks and its reconnect path can run.
			return nil
		case r := <-recvCh:
			if r.err == io.EOF {
				return nil
			}
			if r.err != nil {
				// Check if transport was closed intentionally.
				select {
				case <-transport.closeCh:
					return nil
				default:
				}
				return r.err
			}
			if err := client.HandleMessage(ctx, r.in); err != nil {
				// Soft-fail like the WS/QUIC read loops: HandleMessage already
				// answered with an INTERNAL_ERROR envelope for non-Disconnect
				// errors (and Disconnect errors close the transport, surfacing
				// via closeCh above). Returning here would tear down the whole
				// stream and leak the raw error text as the gRPC status message.
				log.ErrorContext(ctx, "handle grpc message error", err)
				continue
			}
		}
	}
}

func NewGRPCHandler(node *runtime.Node, opts ...GRPCHandlerOption) clientpb.MessageLoopServiceServer {
	h := &gRPCHandler{
		node: node,
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// GRPCHandlerOption configures the gRPC handler.
type GRPCHandlerOption func(*gRPCHandler)

// WithWriteTimeout sets the write timeout for gRPC streams.
func WithWriteTimeout(d time.Duration) GRPCHandlerOption {
	return func(h *gRPCHandler) {
		h.writeTimeout = d
	}
}

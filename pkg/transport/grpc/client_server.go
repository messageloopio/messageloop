package grpc

import (
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	"github.com/messageloopio/messageloop/internal/runtime"
	clientpb "github.com/messageloopio/messageloop/protocol/genproto/messageloop/client/v2"
)

// Client transport keepalive tuning (P0-6). The session heartbeat works at
// the application layer; these parameters guard the connection itself so a
// dead peer or a leaked stream cannot pin server resources until the OS TCP
// keepalive eventually fires.
const (
	// clientKeepaliveTime is how often the server probes an idle connection.
	clientKeepaliveTime = 60 * time.Second
	// clientKeepaliveTimeout is how long the server waits for a keepalive
	// probe reply before declaring the connection dead.
	clientKeepaliveTimeout = 20 * time.Second
	// clientMinProbeInterval bounds how often clients may send their own
	// keepalive pings; faster pings are rejected with GOAWAY.
	clientMinProbeInterval = 10 * time.Second
	// clientMaxConnectionAge periodically recycles long-lived connections so
	// a stream that outlived its session cannot pin the connection forever;
	// clients reconnect and resume. The grace lets in-flight writes (e.g. a
	// disconnect envelope) drain before the hard cut.
	clientMaxConnectionAge = 30 * time.Minute
	clientConnAgeGrace     = 10 * time.Second
)

// PrepareClientServer pre-binds a listener and registers the client streaming gRPC service.
func PrepareClientServer(opts Options, node *runtime.Node) (*Server, error) {
	return PrepareServer("grpc-client-server", opts, func(grpcServer *googlegrpc.Server) {
		var handlerOpts []GRPCHandlerOption
		if opts.WriteTimeout > 0 {
			handlerOpts = append(handlerOpts, WithWriteTimeout(opts.WriteTimeout))
		}
		clientpb.RegisterMessageLoopServiceServer(grpcServer, NewGRPCHandler(node, handlerOpts...))
	},
		googlegrpc.KeepaliveParams(keepalive.ServerParameters{
			Time:                  clientKeepaliveTime,
			Timeout:               clientKeepaliveTimeout,
			MaxConnectionAge:      clientMaxConnectionAge,
			MaxConnectionAgeGrace: clientConnAgeGrace,
		}),
		googlegrpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             clientMinProbeInterval,
			PermitWithoutStream: true,
		}),
	)
}

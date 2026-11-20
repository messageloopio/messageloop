package messageloopgo

import (
	"fmt"

	"google.golang.org/protobuf/types/known/structpb"

	sharedv2 "github.com/messageloopio/messageloop/protocol/genproto/messageloop/shared/v2"
)

// Disconnect codes that carry a reconnect instruction (mirrors the server's
// internal/wire table). Only the codes the SDK acts on are named here.
const (
	// DisconnectInvalidToken means the token was rejected, or a resume was
	// refused (cross-namespace / cross-user takeover). Resuming again with the
	// same session ID cannot succeed, so the SDK degrades to a fresh session.
	DisconnectInvalidToken = 3500
	// DisconnectForceNoReconnect means the server closed the connection on
	// purpose and the client must not reconnect.
	DisconnectForceNoReconnect = 3503
	// DisconnectUnsupportedVersion means the protocol generation is not
	// supported: reconnecting in place cannot help, the SDK must be upgraded.
	DisconnectUnsupportedVersion = 3514
)

// DisconnectError is a typed disconnect error signaled by the server. The
// numeric code is the same code carried in WebSocket close frames; on gRPC,
// where the stream has no close frame, the server encodes the code in the
// DISCONNECT_ERROR envelope metadata and the SDK maps it back to this type so
// both transports surface the same error.
type DisconnectError struct {
	// Code is the numeric disconnect code (3000, 3500-3514).
	Code uint32
	// Reason is a short human-readable description of the disconnect.
	Reason string
}

// Terminal reports whether the server's disconnect forbids reconnecting:
// reconnecting after 3503 or 3514 would only burn attempts against a server
// that has already given its final answer. Any other code (including 3511
// idle timeout and 3512 slow consumer) is treated as transient.
func (e *DisconnectError) Terminal() bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case DisconnectForceNoReconnect, DisconnectUnsupportedVersion:
		return true
	default:
		return false
	}
}

// RejectsResume reports whether the disconnect invalidates the current
// session ID: 3500 is returned both for a bad token and for a refused
// resume (cross-namespace, or another user's session), and neither can be
// retried by presenting the same session ID again.
func (e *DisconnectError) RejectsResume() bool {
	return e != nil && e.Code == DisconnectInvalidToken
}

// Error implements the error interface.
func (e *DisconnectError) Error() string {
	if e == nil {
		return "disconnected"
	}
	if e.Reason == "" {
		return fmt.Sprintf("disconnected (code: %d)", e.Code)
	}
	return fmt.Sprintf("disconnected: %s (code: %d)", e.Reason, e.Code)
}

// disconnectFromError extracts a typed DisconnectError from a DISCONNECT_ERROR
// envelope's metadata. The gRPC transport has no close frame, so the server
// encodes the numeric disconnect code as the structpb Number value
// "disconnect_code" (pkg/grpcstream/transport.go). It reports false when the
// metadata is missing or malformed so the caller keeps its existing behavior.
func disconnectFromError(e *sharedv2.Error) (*DisconnectError, bool) {
	if e == nil || e.GetMetadata() == nil {
		return nil, false
	}
	v, ok := e.GetMetadata().GetFields()["disconnect_code"]
	if _, isNumber := v.GetKind().(*structpb.Value_NumberValue); !ok || !isNumber {
		return nil, false
	}
	code := uint32(v.GetNumberValue())
	if code == 0 {
		return nil, false
	}
	return &DisconnectError{Code: code, Reason: e.GetMessage()}, true
}

package session

import (
	"context"
	"errors"
)

var (
	// ErrSessionOperationFenced marks an operation whose ownership/attachment
	// lifetime was canceled before it could finish. It is distinct from a
	// request timeout and from a normal backend failure.
	ErrSessionOperationFenced = errors.New("session operation fenced")
	// ErrRPCResultUnknown marks an RPC whose external side effect may have
	// happened even though the owning session no longer accepts the result.
	ErrRPCResultUnknown = errors.New("rpc result unknown after session lifetime ended")
	// ErrPublishResultUnknown marks a publication accepted by the broker whose
	// acknowledgement could not be delivered. Retrying may duplicate it; the
	// caller must recover from history/offset instead of assuming no commit.
	ErrPublishResultUnknown = errors.New("publish committed but acknowledgement was not delivered")
	errSessionClosed        = errors.New("session closed")
)

type operationContextKey struct{}

type operationScope struct {
	session      *Session
	leaseVersion uint64
	parent       context.Context
}

// resetOperationContextLocked replaces the session's ownership/attachment
// operation lifetime. Callers hold s.mu (or are still constructing the
// session before it is published to another goroutine).
func (s *Session) resetOperationContextLocked(parent context.Context) {
	if parent == nil {
		parent = context.Background()
	}
	s.opCtx, s.opCancel = context.WithCancelCause(parent)
}

// cancelOperationsLocked cancels every operation admitted under the current
// ownership/attachment lifetime. Callers hold s.mu.
func (s *Session) cancelOperationsLocked(cause error) {
	if cause == nil {
		cause = ErrSessionOperationFenced
	}
	if s.opCancel != nil {
		s.opCancel(cause)
		s.opCancel = nil
	}
}

// beginOperation admits one inbound operation and derives its context from
// the request context plus the session lifetime context. The returned cleanup
// removes the cancellation callback; it is safe to call multiple times.
func (s *Session) beginOperation(parent context.Context) (context.Context, func(), error) {
	if parent == nil {
		parent = context.Background()
	}

	s.mu.Lock()
	if s.state == SessionClosed || s.state == SessionDetached {
		cause := context.Cause(s.opCtx)
		s.mu.Unlock()
		if cause != nil {
			return nil, nil, cause
		}
		return nil, nil, ErrSessionNotAttached
	}
	if s.opCtx == nil {
		s.resetOperationContextLocked(s.ctx)
	}
	root := s.opCtx
	leaseVersion := s.clusterLeaseVersion
	s.mu.Unlock()

	opCtx, cancel := context.WithCancelCause(parent)
	if cause := context.Cause(root); cause != nil {
		cancel(cause)
	}
	stop := context.AfterFunc(root, func() {
		cancel(context.Cause(root))
	})
	scope := &operationScope{session: s, leaseVersion: leaseVersion, parent: parent}
	ctx := context.WithValue(opCtx, operationContextKey{}, scope)
	var once bool
	cleanup := func() {
		if once {
			return
		}
		once = true
		stop()
		cancel(context.Canceled)
	}
	return ctx, cleanup, nil
}

// ensureOperation reuses an operation context already created by
// HandleMessage, or admits a standalone call (the exported HandleRPC test
// seam) under the session lifetime.
func (s *Session) ensureOperation(ctx context.Context) (context.Context, func(), error) {
	if scope, ok := ctx.Value(operationContextKey{}).(*operationScope); ok && scope.session == s {
		return ctx, func() {}, nil
	}
	return s.beginOperation(ctx)
}

func operationLeaseVersion(ctx context.Context) (uint64, bool) {
	if scope, ok := ctx.Value(operationContextKey{}).(*operationScope); ok && scope != nil {
		return scope.leaseVersion, true
	}
	return 0, false
}

func operationParent(ctx context.Context) context.Context {
	if scope, ok := ctx.Value(operationContextKey{}).(*operationScope); ok && scope != nil && scope.parent != nil {
		return scope.parent
	}
	return ctx
}

func isOperationFenced(cause error) bool {
	return errors.Is(cause, ErrSessionOperationFenced) ||
		errors.Is(cause, ErrSessionFenced) ||
		errors.Is(cause, errSessionClosed)
}

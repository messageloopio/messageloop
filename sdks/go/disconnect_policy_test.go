package messageloopgo

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestDisconnectError_Terminal pins the reconnect policy table: only the two
// codes that instruct the client to stop are terminal. Everything else —
// including idle timeout and slow consumer — is transient and keeps retrying.
func TestDisconnectError_Terminal(t *testing.T) {
	cases := []struct {
		name     string
		code     uint32
		terminal bool
	}{
		{"connection closed", 3000, false},
		{"invalid token / refused resume", 3500, false},
		{"stale", 3502, false},
		{"force disconnect", 3503, true},
		{"connection limit", 3504, false},
		{"idle timeout", 3511, false},
		{"slow consumer", 3512, false},
		{"internal error", 3513, false},
		{"unsupported version", 3514, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dis := &DisconnectError{Code: tc.code}
			if got := dis.Terminal(); got != tc.terminal {
				t.Fatalf("Terminal(%d) = %v, want %v", tc.code, got, tc.terminal)
			}
		})
	}

	var nilErr *DisconnectError
	if nilErr.Terminal() {
		t.Fatal("a nil disconnect must not be terminal")
	}
	if nilErr.RejectsResume() {
		t.Fatal("a nil disconnect must not reject the resume")
	}
}

// TestReconnectLoop_StopsOnTerminalDisconnect is the regression test for the
// 2026-09-14 review finding: the reconnect loop ignored the server's
// disconnect code and kept retrying against a server that had already said
// "do not reconnect" (3503) or "upgrade the SDK" (3514).
func TestReconnectLoop_StopsOnTerminalDisconnect(t *testing.T) {
	for _, code := range []uint32{DisconnectForceNoReconnect, DisconnectUnsupportedVersion} {
		t.Run(disconnectCodeName(code), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			c := newClient(ctx, cancel, newFakeTransport(), defaultOptions())
			c.opts.AutoReconnect = true
			c.opts.ReconnectMaxAttempts = 5
			c.opts.ReconnectInitialDelay = time.Millisecond

			dialed := make(chan struct{}, 1)
			c.newTransport = func() (transport, error) {
				dialed <- struct{}{}
				return newFakeTransport(), nil
			}
			reported := make(chan error, 1)
			c.OnError(func(err error) { reported <- err })

			// The read loop records the close code before starting the loop.
			c.rememberDisconnect(&DisconnectError{Code: code, Reason: "test"})
			c.reconnectLoop()

			select {
			case <-dialed:
				t.Fatal("reconnect dialed after a terminal disconnect")
			default:
			}
			select {
			case err := <-reported:
				var dis *DisconnectError
				if !errors.As(err, &dis) || dis.Code != code {
					t.Fatalf("error handler got %v, want the DisconnectError with code %d", err, code)
				}
			case <-time.After(time.Second):
				t.Fatal("the terminal disconnect was never reported")
			}
			if c.reconnecting.Load() {
				t.Fatal("the reconnecting flag must be cleared when the loop stops")
			}
		})
	}
}

// TestReconnectLoop_DropsResumeAfterRefusedResume pins the 3500 handling: a
// refused resume cannot succeed by presenting the same session ID again, so
// the loop degrades the next attempt to a fresh session.
func TestReconnectLoop_DropsResumeAfterRefusedResume(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := newClient(ctx, cancel, newFakeTransport(), defaultOptions())
	c.opts.AutoReconnect = true
	c.opts.ReconnectMaxAttempts = 1
	c.opts.ReconnectInitialDelay = time.Millisecond
	c.sessionID = "refused-session"

	failing := newFakeTransport()
	failing.sendErr = errors.New("connect rejected")
	c.newTransport = func() (transport, error) { return failing, nil }
	c.OnError(func(error) {})

	// The server refused the resume with 3500 before the loop started.
	c.rememberDisconnect(&DisconnectError{Code: DisconnectInvalidToken, Reason: "invalid token"})
	c.reconnectLoop()

	c.mu.RLock()
	got := c.sessionID
	c.mu.RUnlock()
	if got != "" {
		t.Fatalf("session ID %q must be dropped after a refused resume", got)
	}
}

// TestReconnectLoop_KeepsSessionOnTransientDisconnect guards the inverse: a
// transient code must not throw away a perfectly resumable session.
func TestReconnectLoop_KeepsSessionOnTransientDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := newClient(ctx, cancel, newFakeTransport(), defaultOptions())
	c.opts.AutoReconnect = true
	c.opts.ReconnectMaxAttempts = 1
	c.opts.ReconnectInitialDelay = time.Millisecond
	c.sessionID = "resumable-session"

	failing := newFakeTransport()
	failing.sendErr = errors.New("connect rejected")
	c.newTransport = func() (transport, error) { return failing, nil }
	c.OnError(func(error) {})

	c.rememberDisconnect(&DisconnectError{Code: 3512, Reason: "slow consumer"})
	c.reconnectLoop()

	c.mu.RLock()
	got := c.sessionID
	c.mu.RUnlock()
	if got != "resumable-session" {
		t.Fatalf("session ID must survive a transient disconnect, got %q", got)
	}
}

func disconnectCodeName(code uint32) string {
	switch code {
	case DisconnectForceNoReconnect:
		return "3503-force-no-reconnect"
	case DisconnectUnsupportedVersion:
		return "3514-unsupported-version"
	default:
		return "other"
	}
}

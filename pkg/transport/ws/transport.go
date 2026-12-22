package ws

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/messageloopio/messageloop/internal/session"
	"github.com/messageloopio/messageloop/internal/wire"
)

// ErrTransportClosed is returned by Healthy and Write after the transport has
// been closed locally.
var ErrTransportClosed = errors.New("ws transport is closed")

// msgTypeFromSubprotocol returns the WebSocket message type for the given negotiated subprotocol.
// "messageloop+proto" uses binary frames; all others use text frames.
func msgTypeFromSubprotocol(subprotocol string) int {
	if subprotocol == "messageloop+proto" {
		return websocket.BinaryMessage
	}
	return websocket.TextMessage
}

type Transport struct {
	conn         *websocket.Conn
	msgType      int
	writeMu      sync.Mutex
	writeTimeout time.Duration
	// closed records a local Close. It backs Healthy, which Attach uses to
	// reject an attachment whose transport is already gone before starting a
	// writer on it.
	closed atomic.Bool
}

func newTransport(conn *websocket.Conn, msgType int, writeTimeout time.Duration) *Transport {
	return &Transport{conn: conn, msgType: msgType, writeTimeout: writeTimeout}
}

func (t *Transport) RemoteAddr() string {
	return t.conn.RemoteAddr().String()
}

func (t *Transport) Write(msg []byte) error {
	return t.WriteMany(msg)
}

func (t *Transport) WriteMany(msgs ...[]byte) error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.closed.Load() {
		return ErrTransportClosed
	}
	for _, msg := range msgs {
		if t.closed.Load() {
			return ErrTransportClosed
		}
		if t.writeTimeout > 0 {
			_ = t.conn.SetWriteDeadline(time.Now().Add(t.writeTimeout))
		}
		if err := t.conn.WriteMessage(t.msgType, msg); err != nil {
			if t.closed.Load() {
				return ErrTransportClosed
			}
			return wrapPeerGone(err)
		}
		if t.closed.Load() {
			return ErrTransportClosed
		}
	}
	if t.writeTimeout > 0 {
		_ = t.conn.SetWriteDeadline(time.Time{})
	}
	return nil
}

// Healthy reports whether the transport is still usable. Only a local Close is
// observable synchronously; peer-side death is detected by the first write or
// by the heartbeat.
func (t *Transport) Healthy() error {
	if t.closed.Load() {
		return ErrTransportClosed
	}
	return nil
}

func (t *Transport) Close(disconnect protocol.Disconnect) error {
	// gorilla/websocket documents WriteControl (and Close) as safe to call
	// concurrently with every other method, so Close must NOT take writeMu:
	// a writerLoop stuck in WriteMessage (a write deadline of zero is
	// constructible in tests) would otherwise block Close — and the deferred
	// conn.Close — indefinitely. The 5s WriteControl deadline bounds the
	// close-frame attempt; closing the conn afterwards unblocks any stuck
	// writer and the read loop, which owns all reads on this connection
	// (gorilla/websocket requires a single reader, so Close must not drain
	// frames itself).
	if !t.closed.CompareAndSwap(false, true) {
		// Already closed: stay idempotent instead of writing a second close
		// frame onto a dead connection.
		return nil
	}
	defer func() { _ = t.conn.Close() }()

	// Interrupt an in-flight WriteMessage before attempting the control frame.
	// Without this, a peer that stopped reading can keep the data write
	// blocked until its full budget while Close waits on the connection.
	// gorilla's SetWriteDeadline only updates the deadline used by the next
	// frame; the underlying socket deadline is what unblocks the current one.
	_ = t.conn.UnderlyingConn().SetWriteDeadline(time.Now())

	deadline := time.Now().Add(5 * time.Second)
	return t.conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(closeCode(disconnect), disconnect.Reason),
		deadline,
	)
}

var _ session.Transport = (*Transport)(nil)

// closeCode returns the WebSocket close code for the given Disconnect.
// A zero Code is reserved by RFC 6455 ("no status code") but is used for
// normal closures by the server core, so it falls back to 1000
// (CloseNormalClosure) to keep the reason string deliverable.
func closeCode(disconnect protocol.Disconnect) int {
	if disconnect.Code == 0 {
		return websocket.CloseNormalClosure
	}
	return int(disconnect.Code)
}

// wrapPeerGone marks the WebSocket peer-gone error shapes (normal closure /
// going away) with session.ErrPeerGone so the session's write-error
// classification sees them without importing gorilla/websocket. Other error
// shapes pass through unchanged.
func wrapPeerGone(err error) error {
	if err == nil {
		return nil
	}
	if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
		return errors.Join(session.ErrPeerGone, err)
	}
	return err
}

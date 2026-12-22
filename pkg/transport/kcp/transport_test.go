package kcp

import (
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/wire"
	"github.com/messageloopio/messageloop/protocol"
)

type blockingWriteConn struct {
	started     chan struct{}
	interrupted chan struct{}
	closed      chan struct{}
	startOnce   sync.Once
	intOnce     sync.Once
	closeOnce   sync.Once
	calls       atomic.Int32
}

func newBlockingWriteConn() *blockingWriteConn {
	return &blockingWriteConn{
		started:     make(chan struct{}),
		interrupted: make(chan struct{}),
		closed:      make(chan struct{}),
	}
}

func (c *blockingWriteConn) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

func (c *blockingWriteConn) Write(p []byte) (int, error) {
	if c.calls.Add(1) == 1 {
		c.startOnce.Do(func() { close(c.started) })
		select {
		case <-c.interrupted:
			return 0, os.ErrDeadlineExceeded
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return len(p), nil
}

func (c *blockingWriteConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *blockingWriteConn) LocalAddr() net.Addr  { return testAddr("local") }
func (c *blockingWriteConn) RemoteAddr() net.Addr { return testAddr("remote") }
func (c *blockingWriteConn) SetDeadline(time.Time) error {
	return nil
}
func (c *blockingWriteConn) SetReadDeadline(time.Time) error { return nil }
func (c *blockingWriteConn) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		c.intOnce.Do(func() { close(c.interrupted) })
	}
	return nil
}

type testAddr string

func (a testAddr) Network() string { return "tcp" }
func (a testAddr) String() string  { return string(a) }

func TestTransport_CloseInterruptsInFlightWrite(t *testing.T) {
	conn := newBlockingWriteConn()
	transport := newTransport(conn, shared.ProtobufMarshaler{}, 5*time.Second)

	writeDone := make(chan error, 1)
	go func() { writeDone <- transport.WriteMany([]byte("payload")) }()
	select {
	case <-conn.started:
	case <-time.After(2 * time.Second):
		t.Fatal("WriteMany never reached the underlying connection")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- transport.Close(protocol.Disconnect{Code: 3502, Reason: "takeover"})
	}()
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked behind an in-flight write")
	}

	select {
	case err := <-writeDone:
		require.ErrorIs(t, err, ErrTransportClosed)
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight WriteMany was not interrupted by Close")
	}
	require.ErrorIs(t, transport.WriteMany([]byte("late")), ErrTransportClosed)
	require.GreaterOrEqual(t, conn.calls.Load(), int32(2), "data write and disconnect frame must reach the connection")
}

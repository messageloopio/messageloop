package quic

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"

	"github.com/messageloopio/messageloop/internal/session"
	shared "github.com/messageloopio/messageloop/protocol"
)

// TestWrapPeerGone pins the write-error classification contract of ADR-0001:
// only a CONNECTION_CLOSE the peer sent (*quic.ApplicationError with
// Remote=true) is marked session.ErrPeerGone; local closes, stream resets
// and other shapes pass through so they keep their slow-consumer visibility.
func TestWrapPeerGone(t *testing.T) {
	remoteClose := &quic.ApplicationError{Remote: true, ErrorCode: 0, ErrorMessage: "bye"}
	localClose := &quic.ApplicationError{Remote: false, ErrorCode: 0x100, ErrorMessage: "local shutdown"}

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"remote application close", remoteClose, true},
		{"wrapped remote close", fmt.Errorf("write frame: %w", remoteClose), true},
		{"local close", localClose, false},
		{"other error", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := wrapPeerGone(tc.err)
			if tc.err == nil {
				require.NoError(t, wrapped)
				return
			}
			require.ErrorIs(t, wrapped, tc.err, "original shape must survive the join")
			require.Equal(t, tc.want, errors.Is(wrapped, session.ErrPeerGone))
		})
	}
}

func TestTransport_CloseRejectsConcurrentLargeWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tlsConfig, err := loadTLSConfig(Options{Insecure: true})
	require.NoError(t, err)
	listener, err := quic.ListenAddr("127.0.0.1:0", tlsConfig, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	type acceptedStream struct {
		conn   *quic.Conn
		stream *quic.Stream
	}
	serverCh := make(chan acceptedStream, 1)
	go func() {
		conn, acceptErr := listener.Accept(ctx)
		if acceptErr != nil {
			serverCh <- acceptedStream{}
			return
		}
		stream, streamErr := conn.AcceptStream(ctx)
		if streamErr != nil {
			serverCh <- acceptedStream{conn: conn}
			return
		}
		serverCh <- acceptedStream{conn: conn, stream: stream}
	}()

	clientConn, err := quic.DialAddr(ctx, listener.Addr().String(), &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // self-signed local QUIC listener
		NextProtos:         shared.ALPNProtocols(),
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientConn.CloseWithError(0, "test cleanup") })
	clientStream, err := clientConn.OpenStreamSync(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientStream.Close() })
	_, err = clientStream.Write([]byte("open"))
	require.NoError(t, err)

	server := <-serverCh
	require.NotNil(t, server.conn)
	require.NotNil(t, server.stream)
	t.Cleanup(func() { _ = server.conn.CloseWithError(0, "test cleanup") })

	transport := newTransport(server.conn, server.stream, shared.ProtobufMarshaler{}, 10*time.Second)
	started := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		close(started)
		// The peer never reads; a payload larger than QUIC's stream window
		// cannot complete before Close interrupts it.
		writeDone <- transport.WriteMany(make([]byte, 8<<20))
	}()
	<-started

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- transport.Close(session.Disconnect{Code: 3502, Reason: "takeover"})
	}()
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(4 * time.Second):
		t.Fatal("Close blocked behind an in-flight QUIC write")
	}
	select {
	case err := <-writeDone:
		require.Error(t, err, "the large write must fail when the transport closes")
	case <-time.After(4 * time.Second):
		t.Fatal("in-flight QUIC write did not return after Close")
	}
	require.ErrorIs(t, transport.WriteMany([]byte("late")), ErrTransportClosed)
}

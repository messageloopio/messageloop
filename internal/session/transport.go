package session

import "errors"

// Transport abstracts a client connection (WebSocket, gRPC stream) as a
// channel of already-framed inbound messages and a WriteMessage sink.
type Transport interface {
	Write([]byte) error
	WriteMany(...[]byte) error
	Close(Disconnect) error
	RemoteAddr() string
	// Healthy reports whether the transport can still be used, so Attach can
	// reject an already-closed attachment synchronously (§6: a failed Attach
	// after Detach falls through to Close, never to "Directory held with no
	// attachment"). A nil error means "not known to be closed": peer-side
	// death that no local write has observed yet cannot be detected here and
	// stays the first write's job.
	Healthy() error
}

// ErrPeerGone marks a transport write error whose shape means the peer went
// away (WebSocket normal/going-away close, gRPC Canceled/Unavailable). The
// adapter that produces such errors wraps them with this sentinel at the
// seam, so the session's write-error classification (handleWriteError →
// Disconnect 3000 vs 3512) never has to import transport libraries to sniff
// their error shapes.
var ErrPeerGone = errors.New("peer closed the connection")

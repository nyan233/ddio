package ddio

import (
	"io"
	"net"
)

// Handler is shared by all reactors. OnOpen and OnRead run on the reactor.
// With HandlerWorkers enabled, a socket's OnData and OnClose run serially
// on its assigned worker. Slow callbacks delay other sockets on that worker.
// Use Stop and DialAsync inside callbacks. Never wait for engine shutdown there.
// OnRead requires HandlerWorkers == 0 and takes precedence over OnData.
// OnData borrows bytes until it returns.
// A UDP listener opens once per socket. OnRead can use net.PacketConn.
// Each UDP OnData receives one datagram and a Conn that replies to its sender.
type Handler struct {
	OnOpen  func(Conn)
	OnRead  func(Conn)
	OnData  func(Conn, []byte)
	OnClose func(Conn, error)
}

// Conn is implemented by *TCPConn, *UnixSocketConn and *UDPConn.
// Read is nonblocking and should be called by OnRead only. Write accepts
// bytes for transmission. Close drops unsent data. An expired deadline
// terminates the connection. UDPConn also implements net.PacketConn.
// Its CopyFrom and CopyTo return syscall.EOPNOTSUPP.
type Conn interface {
	net.Conn
	// SendMsg writes the concatenation of parts in one FIFO operation
	// on a stream or as a single UDP datagram.
	// As with Write, the caller can reuse all parts on return.
	SendMsg(parts ...[]byte) (int, error)
	// CopyFrom sends src to this connection. Files advance from their
	// current offset. File contents must remain stable until read by the
	// peer. The caller can close the file on return. Use io.LimitReader to
	// bound the transfer. A net.Conn source is read once (up to 64 KiB).
	// An external connection can wait for its read deadline. For ddio
	// sources, call from the source's OnRead.
	CopyFrom(src io.Reader) (int64, error)
	// CopyTo forwards one nonblocking read from this connection to dst.
	// Call it from OnRead. An empty socket returns EAGAIN, a drained
	// connection returns io.EOF. An external net.Conn retains its own
	// write deadline and may block. Neither method takes ownership of it.
	CopyTo(dst io.Writer) (int64, error)
	ID() uint64
	// SetSession stores a value with one concrete type for the socket's
	// lifetime, including any initial dial or attach value. A different
	// type panics, as with atomic.Value. Nil resets the current type to
	// its zero value. Calls after close begins are ignored.
	SetSession(any)
	// Session returns the value through OnClose, then nil. A reset pointer
	// is a typed nil until OnClose returns.
	Session() any
}

// StreamConn adds flow control for inline OnRead handlers on TCP and Unix
// sockets. The ordinary write buffer limit still applies.
type StreamConn interface {
	Conn
	// SetReadEnabled changes read interest on the owning reactor. It does
	// not interrupt an already dispatched callback. Writes remain enabled.
	SetReadEnabled(enabled bool) error
	// NotifyWhenDrained atomically checks for at least minPending unsent
	// bytes and arms a one-shot callback if so. A successful registration
	// replaces any previous one. The callback runs on the owning reactor
	// after it observes an empty queue. Close cancels pending notifications.
	NotifyWhenDrained(minPending int, fn func(Conn)) bool
}

// Balanced selects a reactor once per connection. Target is serialized by Engine.
type Balanced interface {
	Target(reactors, fd int) int
}

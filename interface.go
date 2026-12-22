package ddio

import (
	"io"
	"net"
)

// Handler is shared by all reactors. Callbacks must not block the reactor.
// OnRead takes precedence over OnData. OnData borrows bytes until it returns.
type Handler struct {
	OnOpen  func(Conn)
	OnRead  func(Conn)
	OnData  func(Conn, []byte)
	OnClose func(Conn, error)
}

// Conn has net.Conn's method set, but Read is nonblocking and should be
// called by OnRead only. Write accepts bytes for transmission. Close drops
// unsent data. An expired deadline terminates the connection.
type Conn interface {
	net.Conn
	// SendMsg writes the concatenation of parts in one FIFO operation.
	// As with Write, the caller can reuse all parts on return.
	SendMsg(parts ...[]byte) (int, error)
	// CopyFrom sends src to this connection. Files advance from their
	// current offset. Use io.LimitReader to bound the transfer. Read a ddio
	// source from its OnRead callback.
	CopyFrom(src io.Reader) (int64, error)
	// CopyTo forwards one nonblocking read from this connection to dst.
	// Call it from OnRead. An empty socket returns EAGAIN, a drained
	// connection returns io.EOF. A user-supplied writer may block.
	CopyTo(dst io.Writer) (int64, error)
	ID() uint64
	SetSession(any)
	Session() any
}

// Balanced selects a reactor once per connection. Target is serialized by Engine.
type Balanced interface {
	Target(reactors, fd int) int
}

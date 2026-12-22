package ddio

import "net"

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
	ID() uint64
	SetSession(any)
	Session() any
}

// Balanced selects a reactor once per connection. Target is serialized by Engine.
type Balanced interface {
	Target(reactors, fd int) int
}

package ddio

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"syscall"

	sock "github.com/nyan233/ddio/internal/socket"
)

// A UDP socket owns one registration. Reply views share its lifecycle and
// keep their own immutable peer so later packets cannot redirect a reply.
type udpSocket struct {
	connBase
	local     netip.AddrPort
	connected bool
}

// UDPConn is a datagram socket. On a listener, OnData gets a view with a
// fixed reply address. All views share the socket, ID, session and deadlines.
// Closing any view closes the entire socket.
type UDPConn struct {
	*udpSocket
	peer netip.AddrPort
}

var _ net.PacketConn = (*UDPConn)(nil)

func newUDPConn(fd int, local, peer netip.AddrPort) *UDPConn {
	s := &udpSocket{local: local, connected: peer.IsValid()}
	s.fd = fd
	return &UDPConn{udpSocket: s, peer: peer}
}

func (u *UDPConn) LocalAddr() net.Addr {
	return net.UDPAddrFromAddrPort(u.local)
}

// RemoteAddr returns the connected peer or the sender of this OnData packet.
// The socket passed to a listener's OnOpen, OnRead and OnClose has no peer.
func (u *UDPConn) RemoteAddr() net.Addr {
	if !u.peer.IsValid() {
		return nil
	}
	return net.UDPAddrFromAddrPort(u.peer)
}

// Read receives one datagram and discards the sender address.
func (u *UDPConn) Read(b []byte) (int, error) {
	n, _, err := u.readFrom(b)
	return n, err
}

// ReadFrom receives one datagram without waiting. A short buffer consumes the
// packet and returns its prefix, the sender and io.ErrShortBuffer.
func (u *UDPConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := u.readFrom(b)
	if !addr.IsValid() {
		return n, nil, err
	}
	return n, net.UDPAddrFromAddrPort(addr), err
}

func (u *UDPConn) readFrom(b []byte) (int, netip.AddrPort, error) {
	c := u.udpSocket
	if !c.beginUse() {
		return 0, netip.AddrPort{}, ErrConnClosed
	}
	defer c.endUse()
	for {
		n, from, err := sock.RecvPacket(c.fd, b)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if from != nil {
			return n, sock.AddrPort(from), err
		}
		if c.connected && (err == nil || errors.Is(err, io.ErrShortBuffer)) {
			return n, u.peer, err
		}
		return n, netip.AddrPort{}, err
	}
}

// Write sends one datagram, including when b is empty. A full socket returns
// EAGAIN. Datagram writes are never queued in the stream write buffer.
func (u *UDPConn) Write(b []byte) (int, error) {
	return u.send([][]byte{b}, u.peer)
}

// WriteTo sends one datagram to addr from an unconnected socket.
func (u *UDPConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if u.connected {
		return 0, net.ErrWriteToConnected
	}
	a, ok := addr.(*net.UDPAddr)
	if !ok || a == nil || a.Port < 0 || a.Port > 65535 {
		return 0, syscall.EINVAL
	}
	return u.send([][]byte{b}, a.AddrPort())
}

// SendMsg gathers all parts into a single datagram. Even when the vector
// exceeds the platform limit the message must stay intact.
func (u *UDPConn) SendMsg(parts ...[]byte) (int, error) {
	if len(parts) == 0 {
		return u.Write(nil)
	}
	return u.send(parts, u.peer)
}

func (u *UDPConn) send(parts [][]byte, peer netip.AddrPort) (int, error) {
	c := u.udpSocket
	if c.isClosing() {
		return 0, ErrConnClosed
	}
	var addr sock.Addr
	if !c.connected {
		if !peer.IsValid() {
			return 0, syscall.EDESTADDRREQ
		}
		var err error
		addr, err = sock.PacketTarget(peer, c.local.Addr().Is6())
		if err != nil {
			return 0, err
		}
	}
	size := 0
	for _, part := range parts {
		if len(part) > 65535-size {
			return 0, syscall.EMSGSIZE
		}
		size += len(part)
	}
	if len(parts) > maxVectors {
		buf := relayBuffers.Get().(*[relaySize]byte)
		defer relayBuffers.Put(buf)
		n := 0
		for _, part := range parts {
			n += copy(buf[n:], part)
		}
		parts = [][]byte{buf[:n]}
	}
	// Address conversion and gathering do not need the descriptor. Recheck
	// after taking the lock in case close raced with preparation.
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isClosing() {
		return 0, ErrConnClosed
	}
	for {
		n, err := sock.SendPacket(c.fd, parts, addr)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n != size {
			return n, io.ErrShortWrite
		}
		c.r.direct.Add(1)
		return n, nil
	}
}

// CopyFrom and CopyTo are stream operations and cannot preserve datagrams.
func (*UDPConn) CopyFrom(io.Reader) (int64, error) { return 0, syscall.EOPNOTSUPP }
func (*UDPConn) CopyTo(io.Writer) (int64, error)   { return 0, syscall.EOPNOTSUPP }

func (b *readBuffers) readPacket(u *UDPConn) {
	// Grow the buffer only on execution loops that actually handle datagrams.
	// Preserve its configured length for subsequent stream reads.
	const packetSize = 64 << 10
	r := u.r
	if cap(b.readBuf) < packetSize {
		size := r.e.cfg.ReadBufferSize
		capacity := packetSize
		if size > capacity {
			capacity = size
		}
		b.readBuf = make([]byte, size, capacity)
	}
	// A worker pins the descriptor only for the receive, never while
	// running user code. The inline reactor already owns its lifetime.
	worker := len(r.e.handlers) != 0
	if worker && !u.beginUse() {
		return
	}
	packets, err := b.packets.Read(u.fd, b.readBuf[:packetSize])
	for errors.Is(err, syscall.EINTR) {
		packets, err = b.packets.Read(u.fd, b.readBuf[:packetSize])
	}
	if worker {
		u.endUse()
	}
	if err != nil {
		if !sock.WouldBlock(err) {
			r.reportPacketError(u, err)
		}
		return
	}
	for _, p := range packets {
		if u.isClosing() || r.e.ctx.Err() != nil {
			return
		}
		if p.Err != nil {
			r.reportPacketError(u, p.Err)
			continue
		}
		view := u
		if !u.peer.IsValid() {
			view = &UDPConn{udpSocket: u.udpSocket, peer: p.From}
		}
		r.e.cfg.Handler.OnData(view, p.Data)
	}
}

func (r *reactor) reportPacketError(u *UDPConn, err error) {
	r.e.report(&net.OpError{Op: "read", Net: "udp", Source: u.LocalAddr(), Addr: u.RemoteAddr(), Err: err})
}

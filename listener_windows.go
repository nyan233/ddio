package ddio

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"syscall"

	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/windows"
)

func (l *listener) Addr() net.Addr { return net.TCPAddrFromAddrPort(l.addr) }

func (*EngineConfig) listenUnix(name string) (*listener, error) {
	return nil, &net.OpError{Op: "listen", Net: "unix", Addr: unixAddr(name), Err: syscall.EAFNOSUPPORT}
}

func (*Engine) submitUnixDial(name string, _ any, _ *dialAttempt) error {
	return dialError(unixAddr(name), syscall.EAFNOSUPPORT)
}

// Use native Winsock handles. A socket already owned by Go's netpoller
// cannot be re-associated with the reactor's private completion port.
type listener struct {
	mu     sync.Mutex
	fd     int
	addr   netip.AddrPort
	cfg    *EngineConfig
	closed bool
}

func (l *listener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	return sock.Close(l.fd)
}

func (cfg *EngineConfig) listenTCP(addr string) (*listener, error) {
	a, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, &net.OpError{Op: "listen", Net: "tcp", Err: err}
	}
	target := a.AddrPort()
	if len(a.IP) == 0 {
		target = netip.AddrPortFrom(netip.IPv4Unspecified(), target.Port())
	}
	af, sa, err := sock.Target(target)
	if err != nil {
		return nil, err
	}
	fd, err := sock.TCPSocket(af)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(fd)
	if err = windows.Bind(h, sa); err == nil {
		err = windows.Listen(h, windows.SOMAXCONN)
	}
	if err == nil {
		sa, err = windows.Getsockname(h)
	}
	if err != nil {
		sock.Close(fd)
		return nil, &net.OpError{Op: "listen", Net: "tcp", Addr: a, Err: err}
	}
	return &listener{fd: fd, addr: sock.AddrPort(sa), cfg: cfg}, nil
}

func (l *listener) accept() (socket, error) {
	fds := []sock.PollFD{sock.NewPollFD(l.fd, sock.PollRead)}
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return socket{}, net.ErrClosed
		}
		n, err := sock.Poll(fds, 50)
		if err != nil || n == 0 {
			l.mu.Unlock()
			if err != nil {
				return socket{}, err
			}
			continue
		}
		fd, peer, err := sock.Accept(l.fd)
		l.mu.Unlock()
		if err != nil {
			if errors.Is(err, windows.WSAEWOULDBLOCK) || errors.Is(err, windows.WSAECONNRESET) {
				continue
			}
			return socket{}, &net.OpError{Op: "accept", Net: "tcp", Addr: l.Addr(), Err: err}
		}
		return l.cfg.connected(fd, peer)
	}
}

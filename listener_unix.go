//go:build unix

package ddio

import (
	"net"
	"net/netip"
	"os"
	"syscall"

	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/unix"
)

// Only the listening fd uses Go's poller, so Close wakes an idle accept
// without a polling timeout or a dedicated OS thread per listener.
type listener struct {
	file *os.File
	raw  syscall.RawConn
	addr netip.AddrPort
	unix *unixBinding
	cfg  *EngineConfig
}

func (l *listener) Addr() net.Addr {
	if l.unix != nil {
		return unixAddr(l.unix.name)
	}
	return net.TCPAddrFromAddrPort(l.addr)
}

func (l *listener) Close() error {
	if err := l.file.Close(); err != nil {
		return err
	}
	if l.unix != nil {
		if err := l.unix.unlink(); err != nil {
			return &net.OpError{Op: "close", Net: "unix", Addr: l.Addr(), Err: err}
		}
	}
	return nil
}

func (cfg *EngineConfig) listenTCP(addr string) (*listener, error) {
	a, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, &net.OpError{Op: "listen", Net: "tcp", Err: err}
	}
	target := a.AddrPort()
	wildcard := len(a.IP) == 0 || a.IP.IsUnspecified()
	if wildcard {
		target = netip.AddrPortFrom(netip.IPv6Unspecified(), target.Port())
	}
	l, err := cfg.bindTCP(target)
	if wildcard {
		switch err {
		case unix.EAFNOSUPPORT, unix.EPROTONOSUPPORT, unix.EADDRNOTAVAIL, unix.ENOPROTOOPT, unix.EINVAL:
			l, err = cfg.bindTCP(netip.AddrPortFrom(netip.IPv4Unspecified(), target.Port()))
		}
	}
	if err != nil {
		return nil, &net.OpError{Op: "listen", Net: "tcp", Addr: a, Err: err}
	}
	return l, nil
}

func (cfg *EngineConfig) bindTCP(target netip.AddrPort) (*listener, error) {
	family, sa, err := sock.Target(target)
	if err != nil {
		return nil, err
	}
	fd, err := sock.TCPSocket(family)
	if err != nil {
		return nil, err
	}
	if family == unix.AF_INET6 && target.Addr().IsUnspecified() {
		err = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0)
	}
	if err == nil {
		err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
	}
	if err == nil {
		err = unix.Bind(fd, sa)
	}
	if err == nil {
		err = unix.Listen(fd, unix.SOMAXCONN)
	}
	if err == nil {
		sa, err = unix.Getsockname(fd)
	}
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	return cfg.newListener(fd, sock.AddrPort(sa), nil)
}

func (cfg *EngineConfig) newListener(fd int, addr netip.AddrPort, binding *unixBinding) (*listener, error) {
	file := os.NewFile(uintptr(fd), "ddio-listener")
	raw, err := file.SyscallConn()
	if err != nil {
		file.Close()
		return nil, err
	}
	return &listener{file: file, raw: raw, addr: addr, unix: binding, cfg: cfg}, nil
}

func (l *listener) accept() (socket, error) {
	var fd int
	var peer unix.Sockaddr
	var err error
	if waitErr := l.raw.Read(func(listener uintptr) bool {
		for {
			fd, peer, err = sock.Accept(int(listener))
			if err != unix.EINTR && err != unix.ECONNABORTED {
				return err == nil || !sock.WouldBlock(err)
			}
		}
	}); waitErr != nil {
		return socket{}, waitErr
	}
	if err != nil {
		addr := l.Addr()
		return socket{}, &net.OpError{Op: "accept", Net: addr.Network(), Addr: addr, Err: err}
	}
	return l.cfg.connected(fd, peer)
}

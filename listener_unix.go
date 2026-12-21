//go:build unix

package ddio

import (
	"net"
	"net/netip"
	"os"
	"strconv"
	"syscall"

	sock "github.com/nyan233/ddio/internal/conn_handler"
	"golang.org/x/sys/unix"
)

// Only the listening fd uses Go's poller, so Close wakes an idle accept
// without a polling timeout or a dedicated OS thread per listener.
type tcpListener struct {
	file *os.File
	raw  syscall.RawConn
	addr netip.AddrPort
	cfg  *EngineConfig
}

func (l *tcpListener) Addr() net.Addr { return net.TCPAddrFromAddrPort(l.addr) }
func (l *tcpListener) Close() error   { return l.file.Close() }

func (cfg *EngineConfig) listenTCP(addr string) (listener, error) {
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

func (cfg *EngineConfig) bindTCP(target netip.AddrPort) (*tcpListener, error) {
	family, sa, err := unixTarget(target)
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
	file := os.NewFile(uintptr(fd), "tcp-listener")
	raw, err := file.SyscallConn()
	if err != nil {
		file.Close()
		return nil, err
	}
	return &tcpListener{file: file, raw: raw, addr: unixAddr(sa), cfg: cfg}, nil
}

func (l *tcpListener) accept() (socket, error) {
	var fd int
	var peer unix.Sockaddr
	var err error
	if waitErr := l.raw.Read(func(listener uintptr) bool {
		for {
			fd, peer, err = sock.Accept(int(listener))
			if err != unix.EINTR && err != unix.ECONNABORTED {
				return err == nil || !wouldBlock(err)
			}
		}
	}); waitErr != nil {
		return socket{}, waitErr
	}
	if err != nil {
		return socket{}, &net.OpError{Op: "accept", Net: "tcp", Addr: l.Addr(), Err: err}
	}
	return l.cfg.connected(fd, peer)
}

func (cfg *EngineConfig) connected(fd int, peer unix.Sockaddr) (socket, error) {
	local, err := unix.Getsockname(fd)
	if err == nil && peer == nil {
		peer, err = unix.Getpeername(fd)
	}
	if err != nil {
		unix.Close(fd)
		return socket{}, err
	}
	_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
	if !cfg.DisableKeepAlive {
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1)
		setKeepAlivePeriod(fd)
	}
	return socket{fd: fd, local: unixAddr(local), remote: unixAddr(peer)}, nil
}

func unixTarget(a netip.AddrPort) (int, unix.Sockaddr, error) {
	ip := a.Addr().Unmap()
	if ip.Is4() {
		return unix.AF_INET, &unix.SockaddrInet4{Port: int(a.Port()), Addr: ip.As4()}, nil
	}
	sa := &unix.SockaddrInet6{Port: int(a.Port()), Addr: ip.As16()}
	if zone := ip.Zone(); zone != "" {
		n, err := strconv.ParseUint(zone, 10, 32)
		if err != nil {
			iface, err := net.InterfaceByName(zone)
			if err != nil {
				return 0, nil, err
			}
			n = uint64(iface.Index)
		}
		sa.ZoneId = uint32(n)
	}
	return unix.AF_INET6, sa, nil
}

func unixAddr(sa unix.Sockaddr) netip.AddrPort {
	if v, ok := sa.(*unix.SockaddrInet4); ok {
		return netip.AddrPortFrom(netip.AddrFrom4(v.Addr), uint16(v.Port))
	}
	v := sa.(*unix.SockaddrInet6)
	ip := netip.AddrFrom16(v.Addr).Unmap()
	if v.ZoneId != 0 {
		zone := strconv.Itoa(int(v.ZoneId))
		if iface, err := net.InterfaceByIndex(int(v.ZoneId)); err == nil {
			zone = iface.Name
		}
		ip = ip.WithZone(zone)
	}
	return netip.AddrPortFrom(ip, uint16(v.Port))
}

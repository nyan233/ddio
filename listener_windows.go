package ddio

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync"

	"golang.org/x/sys/windows"
)

// Use native Winsock handles. A socket already owned by Go's netpoller
// cannot be re-associated with the reactor's private completion port.
type winListener struct {
	mu     sync.Mutex
	fd     windows.Handle
	addr   *net.TCPAddr
	closed bool
}

func (l *winListener) Addr() net.Addr { return l.addr }
func (l *winListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	return windows.Closesocket(l.fd)
}

func winAddr(a windows.Sockaddr) *net.TCPAddr {
	switch v := a.(type) {
	case *windows.SockaddrInet4:
		return &net.TCPAddr{IP: net.IP(v.Addr[:]), Port: v.Port}
	case *windows.SockaddrInet6:
		out := &net.TCPAddr{IP: net.IP(v.Addr[:]), Port: v.Port}
		if v.ZoneId != 0 {
			out.Zone = strconv.Itoa(int(v.ZoneId))
		}
		return out
	}
	return nil
}
func winTarget(a *net.TCPAddr) (int32, windows.Sockaddr) {
	if ip := a.IP.To4(); ip != nil || len(a.IP) == 0 {
		v := &windows.SockaddrInet4{Port: a.Port}
		copy(v.Addr[:], ip)
		return windows.AF_INET, v
	}
	v := &windows.SockaddrInet6{Port: a.Port}
	copy(v.Addr[:], a.IP.To16())
	if a.Zone != "" {
		if n, err := strconv.Atoi(a.Zone); err == nil {
			v.ZoneId = uint32(n)
		} else if iface, err := net.InterfaceByName(a.Zone); err == nil {
			v.ZoneId = uint32(iface.Index)
		}
	}
	return windows.AF_INET6, v
}

// Native Winsock sockets start with SO_KEEPALIVE disabled.
func (*EngineConfig) listenTCP(addr string) (listener, error) {
	a, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, err
	}
	af, sa := winTarget(a)
	fd, err := winSocket(af, windows.SOCK_STREAM)
	if err != nil {
		return nil, err
	}
	if err = windows.Bind(fd, sa); err == nil {
		err = windows.Listen(fd, windows.SOMAXCONN)
	}
	if err == nil {
		sa, err = windows.Getsockname(fd)
	}
	if err != nil {
		windows.Closesocket(fd)
		return nil, err
	}
	return &winListener{fd: fd, addr: winAddr(sa)}, nil
}
func (l *winListener) accept() (socket, error) {
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return socket{}, net.ErrClosed
		}
		n, err := pollWait([]pollFD{makePollFD(int(l.fd))}, 50)
		if err != nil || n == 0 {
			l.mu.Unlock()
			if err != nil {
				return socket{}, err
			}
			continue
		}
		s, _, err := acceptSocket.Call(uintptr(l.fd), 0, 0)
		l.mu.Unlock()
		if windows.Handle(s) == windows.InvalidHandle {
			if errors.Is(err, windows.WSAEWOULDBLOCK) || errors.Is(err, windows.WSAECONNRESET) {
				continue
			}
			return socket{}, err
		}
		fd := windows.Handle(s)
		if err = nonblock(fd); err != nil {
			windows.Closesocket(fd)
			return socket{}, err
		}
		return connected(fd)
	}
}
func connected(fd windows.Handle) (socket, error) {
	local, err := windows.Getsockname(fd)
	if err != nil {
		windows.Closesocket(fd)
		return socket{}, err
	}
	remote, err := windows.Getpeername(fd)
	if err != nil {
		windows.Closesocket(fd)
		return socket{}, err
	}
	_ = windows.SetsockoptInt(fd, windows.IPPROTO_TCP, windows.TCP_NODELAY, 1)
	return socket{fd: int(fd), local: winAddr(local).AddrPort(), remote: winAddr(remote).AddrPort()}, nil
}
func (*EngineConfig) dialSocket(ctx context.Context, addr string) (socket, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return socket{}, err
	}
	n, err := net.DefaultResolver.LookupPort(ctx, "tcp", port)
	if err != nil {
		return socket{}, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return socket{}, err
	}
	for _, ip := range ips {
		if ctx.Err() != nil {
			return socket{}, ctx.Err()
		}
		af, sa := winTarget(&net.TCPAddr{IP: ip.IP, Port: n, Zone: ip.Zone})
		var fd windows.Handle
		fd, err = winSocket(af, windows.SOCK_STREAM)
		if err != nil {
			continue
		}
		err = windows.Connect(fd, sa)
		if errors.Is(err, windows.WSAEWOULDBLOCK) || errors.Is(err, windows.WSAEINPROGRESS) {
			err = waitConnect(ctx, fd)
		}
		if err == nil {
			return connected(fd)
		}
		windows.Closesocket(fd)
	}
	if err == nil {
		err = errors.New("ddio: no server address")
	}
	return socket{}, err
}
func waitConnect(ctx context.Context, fd windows.Handle) error {
	for ctx.Err() == nil {
		n, err := pollWait([]pollFD{{Fd: fd, Events: pollWrite}}, 50)
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		const soError = 0x1007
		code, err := windows.GetsockoptInt(fd, windows.SOL_SOCKET, soError)
		if err != nil {
			return err
		}
		if code != 0 {
			return windows.Errno(code)
		}
		return nil
	}
	return ctx.Err()
}

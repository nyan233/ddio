//go:build unix

package socket

import (
	"errors"

	"golang.org/x/sys/unix"
)

func Read(fd int, b []byte) (int, error)  { return unix.Read(fd, b) }
func Write(fd int, b []byte) (int, error) { return unix.Write(fd, b) }
func SendMsg(fd int, v [][]byte) (int, error) {
	return unix.SendmsgBuffers(fd, v, nil, nil, 0)
}
func Close(fd int) error { return unix.Close(fd) }
func WouldBlock(err error) bool {
	return errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK)
}

type (
	Addr     = unix.Sockaddr
	UnixAddr = unix.SockaddrUnix
	inet4    = unix.SockaddrInet4
	inet6    = unix.SockaddrInet6
)

func TCPSocket(family int) (int, error) {
	return openSocket(family, unix.SOCK_STREAM, unix.IPPROTO_TCP)
}
func UnixSocket() (int, error) { return openSocket(unix.AF_UNIX, unix.SOCK_STREAM, 0) }

const (
	ipv4      = unix.AF_INET
	ipv6      = unix.AF_INET6
	connected = unix.EISCONN
)

func localAddr(fd int) (Addr, error) { return unix.Getsockname(fd) }
func peerAddr(fd int) (Addr, error)  { return unix.Getpeername(fd) }
func connect(fd int, sa Addr) error  { return unix.Connect(fd, sa) }
func connectError(fd int) (int, error) {
	return unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
}
func connecting(err error) bool {
	return err == unix.EINPROGRESS || err == unix.EALREADY || err == unix.EINTR
}

func ConfigureTCP(fd int, disableKeepAlive bool) {
	_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
	if !disableKeepAlive {
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1)
		setKeepAlivePeriod(fd)
	}
}

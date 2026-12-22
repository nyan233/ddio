package socket

import (
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	winsock      = windows.NewLazySystemDLL("ws2_32.dll")
	ioctlSocket  = winsock.NewProc("ioctlsocket")
	acceptSocket = winsock.NewProc("accept")
)

func Read(fd int, b []byte) (int, error) {
	var n, flags uint32
	buf := windows.WSABuf{Len: bufferSize(b), Buf: &b[0]}
	err := windows.WSARecv(windows.Handle(fd), &buf, 1, &n, &flags, nil, nil)
	if errors.Is(err, windows.WSAEWOULDBLOCK) {
		err = syscall.EAGAIN
	}
	return int(n), err
}
func bufferSize(b []byte) uint32 {
	if len(b) > 1<<30 {
		return 1 << 30
	}
	return uint32(len(b))
}
func Write(fd int, b []byte) (int, error) {
	buf := windows.WSABuf{Len: bufferSize(b), Buf: &b[0]}
	var n uint32
	err := windows.WSASend(windows.Handle(fd), &buf, 1, &n, 0, nil, nil)
	return int(n), err
}

func Writev(fd int, v [][]byte) (int, error) {
	return SendMsg(fd, v)
}
func SendMsg(fd int, v [][]byte) (int, error) {
	bufs := make([]windows.WSABuf, len(v))
	var n uint32
	for i, b := range v {
		bufs[i] = windows.WSABuf{Len: bufferSize(b), Buf: &b[0]}
		if int(bufs[i].Len) != len(b) {
			bufs = bufs[:i+1]
			break
		}
	}
	err := windows.WSASend(windows.Handle(fd), &bufs[0], uint32(len(bufs)), &n, 0, nil, nil)
	return int(n), err
}
func Close(fd int) error { return windows.Closesocket(windows.Handle(fd)) }
func WouldBlock(err error) bool {
	return errors.Is(err, windows.WSAEWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

type (
	Addr     = windows.Sockaddr
	UnixAddr = windows.SockaddrUnix
	inet4    = windows.SockaddrInet4
	inet6    = windows.SockaddrInet6
)

const (
	ipv4      = windows.AF_INET
	ipv6      = windows.AF_INET6
	connected = windows.WSAEISCONN
)

func localAddr(fd int) (Addr, error) { return windows.Getsockname(windows.Handle(fd)) }
func peerAddr(fd int) (Addr, error)  { return windows.Getpeername(windows.Handle(fd)) }
func connect(fd int, sa Addr) error  { return windows.Connect(windows.Handle(fd), sa) }
func connectError(fd int) (int, error) {
	const soError = 0x1007
	return windows.GetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, soError)
}
func connecting(err error) bool {
	return err == windows.WSAEWOULDBLOCK || err == windows.WSAEINPROGRESS || err == windows.WSAEALREADY
}

// Winsock sockets start with keepalive disabled.
func ConfigureTCP(fd int, _ bool) {
	_ = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_TCP, windows.TCP_NODELAY, 1)
}

func nonblock(s windows.Handle) error {
	const fionbio = 0x8004667e
	var on uint32 = 1
	n, _, err := ioctlSocket.Call(uintptr(s), fionbio, uintptr(unsafe.Pointer(&on)))
	if int32(n) < 0 {
		return err
	}
	return nil
}

func WinSocket(af, kind int32) (windows.Handle, error) {
	s, err := windows.WSASocket(af, kind, 0, nil, 0, windows.WSA_FLAG_OVERLAPPED|windows.WSA_FLAG_NO_HANDLE_INHERIT)
	if err != nil {
		return 0, err
	}
	if err = nonblock(s); err != nil {
		windows.Closesocket(s)
		return 0, err
	}
	return s, nil
}

func TCPSocket(family int) (int, error) {
	fd, err := WinSocket(int32(family), windows.SOCK_STREAM)
	return int(fd), err
}

func Accept(listener int) (int, Addr, error) {
	s, _, err := acceptSocket.Call(uintptr(listener), 0, 0)
	fd := windows.Handle(s)
	if fd == windows.InvalidHandle {
		return -1, nil, err
	}
	if err := nonblock(fd); err != nil {
		windows.Closesocket(fd)
		return -1, nil, err
	}
	// Accept did not request a peer address. Endpoints will query it.
	return int(fd), nil, nil
}

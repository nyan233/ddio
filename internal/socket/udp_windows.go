package socket

import (
	"io"
	"math/bits"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func udpSocket(family int) (int, error) {
	h, err := WinSocket(int32(family), windows.SOCK_DGRAM)
	if err != nil {
		return -1, err
	}
	// An ICMP error for a single recipient must not tear down the listener.
	var off, n uint32
	if err := windows.WSAIoctl(h, windows.SIO_UDP_CONNRESET, (*byte)(unsafe.Pointer(&off)), 4, nil, 0, &n, nil, 0); err != nil {
		windows.Closesocket(h)
		return -1, err
	}
	return int(h), nil
}

func setV6Only(fd int, only bool) error {
	v := 0
	if only {
		v = 1
	}
	return windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IPV6, windows.IPV6_V6ONLY, v)
}

func bindUDP(fd int, addr Addr) error { return windows.Bind(windows.Handle(fd), addr) }

func packetBuffer(b []byte) windows.WSABuf {
	if len(b) == 0 {
		return windows.WSABuf{}
	}
	return windows.WSABuf{Len: bufferSize(b), Buf: &b[0]}
}

func RecvPacket(fd int, b []byte) (int, Addr, error) {
	buf := packetBuffer(b)
	var from windows.RawSockaddrAny
	size := int32(unsafe.Sizeof(from))
	var n, flags uint32
	err := windows.WSARecvFrom(windows.Handle(fd), &buf, 1, &n, &flags, &from, &size, nil, nil)
	switch err {
	case nil:
	case windows.WSAEMSGSIZE:
		n, err = buf.Len, io.ErrShortBuffer
	case windows.WSAEWOULDBLOCK:
		return 0, nil, syscall.EAGAIN
	default:
		return 0, nil, err
	}
	// Winsock may omit the source on connected sockets.
	if from.Addr.Family == windows.AF_UNSPEC {
		return int(n), nil, err
	}
	src, addrErr := from.Sockaddr()
	if addrErr != nil {
		return 0, nil, addrErr
	}
	return int(n), src, err
}

// windows.WSASendto casts a smaller inet address to *RawSockaddrAny, which
// fails checkptr. Give WSASendTo full-sized storage and the actual address
// length. Windows is little-endian, but ports use network byte order.
func packetSockaddr(raw *windows.RawSockaddrAny, to Addr) (*windows.RawSockaddrAny, int32, error) {
	switch a := to.(type) {
	case nil: // Connected socket.
		return nil, 0, nil
	case *inet4:
		if uint(a.Port) > 65535 {
			return nil, 0, syscall.EINVAL
		}
		v := (*windows.RawSockaddrInet4)(unsafe.Pointer(raw))
		*v = windows.RawSockaddrInet4{Family: ipv4, Port: bits.ReverseBytes16(uint16(a.Port)), Addr: a.Addr}
		return raw, int32(unsafe.Sizeof(*v)), nil
	case *inet6:
		if uint(a.Port) > 65535 {
			return nil, 0, syscall.EINVAL
		}
		v := (*windows.RawSockaddrInet6)(unsafe.Pointer(raw))
		*v = windows.RawSockaddrInet6{Family: ipv6, Port: bits.ReverseBytes16(uint16(a.Port)), Addr: a.Addr, Scope_id: a.ZoneId}
		return raw, int32(unsafe.Sizeof(*v)), nil
	default:
		return nil, 0, syscall.EAFNOSUPPORT
	}
}

func SendPacket(fd int, parts [][]byte, to Addr) (int, error) {
	var raw windows.RawSockaddrAny
	addr, size, err := packetSockaddr(&raw, to)
	if err != nil {
		return 0, err
	}
	bufs := make([]windows.WSABuf, len(parts))
	for i, b := range parts {
		bufs[i] = packetBuffer(b)
	}
	var n uint32
	err = windows.WSASendTo(windows.Handle(fd), &bufs[0], uint32(len(bufs)), &n, 0, addr, size, nil, nil)
	switch err {
	case windows.WSAEWOULDBLOCK:
		err = syscall.EAGAIN
	case windows.WSAEMSGSIZE:
		err = syscall.EMSGSIZE
	}
	return int(n), err
}

func FamilyUnavailable(err error) bool {
	switch err {
	case windows.WSAEAFNOSUPPORT, windows.WSAEPROTONOSUPPORT, windows.WSAEADDRNOTAVAIL, windows.WSAENOPROTOOPT, windows.WSAEINVAL:
		return true
	}
	return false
}

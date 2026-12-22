//go:build unix

package socket

import (
	"io"

	"golang.org/x/sys/unix"
)

func udpSocket(family int) (int, error) {
	return openSocket(family, unix.SOCK_DGRAM, unix.IPPROTO_UDP)
}

func setV6Only(fd int, only bool) error {
	v := 0
	if only {
		v = 1
	}
	return unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, v)
}

func bindUDP(fd int, addr Addr) error { return unix.Bind(fd, addr) }

func RecvPacket(fd int, b []byte) (int, Addr, error) {
	n, _, flags, from, err := unix.Recvmsg(fd, b, nil, 0)
	if err != nil {
		return 0, nil, err
	}
	if flags&unix.MSG_TRUNC != 0 {
		return n, from, io.ErrShortBuffer
	}
	return n, from, nil
}

func SendPacket(fd int, parts [][]byte, to Addr) (int, error) {
	if len(parts) == 1 {
		if err := unix.Sendto(fd, parts[0], 0, to); err != nil {
			return 0, err
		}
		return len(parts[0]), nil
	}
	return unix.SendmsgBuffers(fd, parts, nil, to, 0)
}

func FamilyUnavailable(err error) bool {
	switch err {
	case unix.EAFNOSUPPORT, unix.EPROTONOSUPPORT, unix.EADDRNOTAVAIL, unix.ENOPROTOOPT, unix.EINVAL:
		return true
	}
	return false
}

//go:build linux || freebsd || dragonfly || illumos

package conn_handler

import "golang.org/x/sys/unix"

const socketFlags = unix.SOCK_NONBLOCK | unix.SOCK_CLOEXEC

func TCPSocket(family int) (int, error) {
	return unix.Socket(family, unix.SOCK_STREAM|socketFlags, unix.IPPROTO_TCP)
}

func Accept(fd int) (int, unix.Sockaddr, error) {
	return unix.Accept4(fd, socketFlags)
}

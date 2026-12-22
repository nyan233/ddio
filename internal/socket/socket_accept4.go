//go:build linux || freebsd || dragonfly || illumos

package socket

import "golang.org/x/sys/unix"

const socketFlags = unix.SOCK_NONBLOCK | unix.SOCK_CLOEXEC

func openSocket(family, kind, protocol int) (int, error) {
	return unix.Socket(family, kind|socketFlags, protocol)
}

func Accept(fd int) (int, unix.Sockaddr, error) {
	return unix.Accept4(fd, socketFlags)
}

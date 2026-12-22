//go:build linux || freebsd || dragonfly || illumos

package socket

import "golang.org/x/sys/unix"

const socketFlags = unix.SOCK_NONBLOCK | unix.SOCK_CLOEXEC

func streamSocket(family, protocol int) (int, error) {
	return unix.Socket(family, unix.SOCK_STREAM|socketFlags, protocol)
}

func Accept(fd int) (int, unix.Sockaddr, error) {
	return unix.Accept4(fd, socketFlags)
}

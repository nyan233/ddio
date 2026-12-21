//go:build unix && !linux && !freebsd && !dragonfly && !illumos

package conn_handler

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// Keep fork/exec out of the window between creating a descriptor and
// marking it close-on-exec. The listening socket is already nonblocking.
func TCPSocket(family int) (int, error) {
	syscall.ForkLock.RLock()
	fd, err := unix.Socket(family, unix.SOCK_STREAM, unix.IPPROTO_TCP)
	return finishSocket(fd, err)
}

func Accept(listener int) (int, unix.Sockaddr, error) {
	syscall.ForkLock.RLock()
	fd, peer, err := unix.Accept(listener)
	fd, err = finishSocket(fd, err)
	return fd, peer, err
}

func finishSocket(fd int, err error) (int, error) {
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return -1, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

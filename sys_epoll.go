//go:build linux

package ddio

import "golang.org/x/sys/unix"

// Pack the registration ID into the 64-bit data union, never a Go pointer.
func (p *epoll) control(op, fd int, id uint64, on bool) error {
	ev := unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLRDHUP, Fd: int32(id), Pad: int32(id >> 32)}
	if on {
		ev.Events |= unix.EPOLLOUT
	}
	return unix.EpollCtl(p.fd, op, fd, &ev)
}

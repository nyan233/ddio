//go:build unix

package socket

import "golang.org/x/sys/unix"

type PollFD = unix.PollFd

const (
	PollRead   = unix.POLLIN
	PollWrite  = unix.POLLOUT
	PollBroken = unix.POLLHUP | unix.POLLERR | unix.POLLNVAL
)

func NewPollFD(fd int, events int16) PollFD  { return PollFD{Fd: int32(fd), Events: events} }
func Poll(fds []PollFD, ms int) (int, error) { return unix.Poll(fds, ms) }

//go:build unix

package ddio

import (
	"errors"

	"golang.org/x/sys/unix"
)

type pollFD = unix.PollFd

const (
	pollRead   = unix.POLLIN
	pollWrite  = unix.POLLOUT
	pollBroken = unix.POLLHUP | unix.POLLERR | unix.POLLNVAL
)

func makePollFD(fd int) pollFD                   { return pollFD{Fd: int32(fd), Events: pollRead} }
func pollWait(fds []pollFD, ms int) (int, error) { return unix.Poll(fds, ms) }

type waker struct{ reader, writer int }

func newWaker() (waker, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return waker{}, err
	}
	w := waker{fds[0], fds[1]}
	for _, fd := range fds {
		unix.CloseOnExec(fd)
		if err := unix.SetNonblock(fd, true); err != nil {
			w.close()
			return waker{}, err
		}
	}
	return w, nil
}
func (w waker) close() { unix.Close(w.reader); unix.Close(w.writer) }
func (w waker) wake() error {
	for {
		_, err := unix.Write(w.writer, []byte{1})
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if wouldBlock(err) {
			return nil
		}
		return err
	}
}
func (w waker) drain() {
	var b [256]byte
	for {
		n, err := unix.Read(w.reader, b[:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if n < len(b) || err != nil {
			return
		}
	}
}

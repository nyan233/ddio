//go:build unix

package ddio

import "golang.org/x/sys/unix"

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

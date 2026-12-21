//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package ddio

import (
	"errors"

	"golang.org/x/sys/unix"
)

func (p *kqueue) change(fd, filter, flags int) error {
	var change unix.Kevent_t
	unix.SetKevent(&change, fd, filter, flags)
	for {
		_, err := unix.Kevent(p.fd, []unix.Kevent_t{change}, nil, nil)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

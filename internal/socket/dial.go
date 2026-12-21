package socket

import (
	"context"
	"net/netip"
	"syscall"
	"time"
)

// DialTCP transfers the original nonblocking socket to the caller on success.
func DialTCP(ctx context.Context, target netip.AddrPort) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	family, remote, err := Target(target)
	if err != nil {
		return -1, err
	}
	fd, err := TCPSocket(family)
	if err != nil {
		return -1, err
	}
	err = connect(fd, remote)
	switch {
	case connecting(err):
		err = waitConnect(ctx, fd)
	case err == connected:
		err = nil
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		Close(fd)
		return -1, err
	}
	return fd, nil
}

func waitConnect(ctx context.Context, fd int) error {
	fds := []PollFD{NewPollFD(fd, PollWrite)}
	deadline, timed := ctx.Deadline()
	for ctx.Err() == nil {
		// Bound cancellation latency even without a deadline. The dialer
		// owns the fd until poll returns, so cancellation cannot race reuse.
		ms := 50
		if timed {
			d := time.Until(deadline)
			if d <= 0 {
				return context.DeadlineExceeded
			}
			if d < 50*time.Millisecond {
				ms = int((d + time.Millisecond - 1) / time.Millisecond)
			}
		}
		n, err := Poll(fds, ms)
		if err == interrupted || (err == nil && n == 0) {
			continue
		}
		if err != nil {
			return err
		}
		code, err := connectError(fd)
		if err != nil {
			return err
		}
		if code == 0 || syscall.Errno(code) == connected {
			return nil
		}
		if err := syscall.Errno(code); !connecting(err) {
			return err
		}
	}
	return ctx.Err()
}

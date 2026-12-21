//go:build unix

package conn_handler

import (
	"context"
	"time"

	"golang.org/x/sys/unix"
)

// DialTCP transfers the original nonblocking socket to the caller on success.
func DialTCP(ctx context.Context, family int, remote unix.Sockaddr) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	fd, err := TCPSocket(family)
	if err != nil {
		return -1, err
	}
	err = unix.Connect(fd, remote)
	switch err {
	case unix.EINPROGRESS, unix.EALREADY, unix.EINTR:
		err = waitConnect(ctx, fd)
	case unix.EISCONN:
		err = nil
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func waitConnect(ctx context.Context, fd int) error {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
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
		n, err := unix.Poll(fds, ms)
		if err == unix.EINTR || (err == nil && n == 0) {
			continue
		}
		if err != nil {
			return err
		}
		code, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		if err != nil {
			return err
		}
		switch err := unix.Errno(code); err {
		case unix.EINPROGRESS, unix.EALREADY, unix.EINTR:
			continue
		case 0, unix.EISCONN:
			return nil
		default:
			return err
		}
	}
	return ctx.Err()
}

package socket

import (
	"errors"
	"syscall"
)

var ErrConnectPending = errors.New("connect still in progress")

// StartConnect leaves completion to a level-triggered writable event, even
// when connect succeeds immediately.
func StartConnect(fd int, peer Addr) error {
	err := connect(fd, peer)
	if connecting(err) || err == connected {
		return nil
	}
	return err
}

// CheckConnect consumes SO_ERROR. A failed handshake may also look writable.
func CheckConnect(fd int) error {
	code, err := connectError(fd)
	if err != nil {
		return err
	}
	if code == 0 || syscall.Errno(code) == connected {
		return nil
	}
	if connecting(syscall.Errno(code)) {
		return ErrConnectPending
	}
	return syscall.Errno(code)
}

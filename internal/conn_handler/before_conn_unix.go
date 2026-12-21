//go:build unix

// Package conn_handler provides nonblocking socket operations.
package conn_handler

import (
	"errors"

	"golang.org/x/sys/unix"
)

func Read(fd int, b []byte) (int, error)  { return unix.Read(fd, b) }
func Write(fd int, b []byte) (int, error) { return unix.Write(fd, b) }
func Close(fd int) error                  { return unix.Close(fd) }
func WouldBlock(err error) bool {
	return errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK)
}

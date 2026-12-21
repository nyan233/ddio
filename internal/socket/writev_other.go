//go:build unix && !linux

package socket

import "golang.org/x/sys/unix"

func Writev(fd int, v [][]byte) (int, error) { return unix.SendmsgBuffers(fd, v, nil, nil, 0) }

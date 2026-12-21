package conn_handler

import "golang.org/x/sys/unix"

func Writev(fd int, v [][]byte) (int, error) { return unix.Writev(fd, v) }

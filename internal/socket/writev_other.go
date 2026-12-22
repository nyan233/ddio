//go:build unix && !linux

package socket

func Writev(fd int, v [][]byte) (int, error) { return SendMsg(fd, v) }

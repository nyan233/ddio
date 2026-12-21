package conn_handler

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

func Read(fd int, b []byte) (int, error) {
	var n, flags uint32
	buf := windows.WSABuf{Len: bufferSize(b), Buf: &b[0]}
	err := windows.WSARecv(windows.Handle(fd), &buf, 1, &n, &flags, nil, nil)
	if errors.Is(err, windows.WSAEWOULDBLOCK) {
		err = syscall.EAGAIN
	}
	return int(n), err
}
func bufferSize(b []byte) uint32 {
	if len(b) > 1<<30 {
		return 1 << 30
	}
	return uint32(len(b))
}
func Write(fd int, b []byte) (int, error) { return Writev(fd, [][]byte{b}) }
func Writev(fd int, v [][]byte) (int, error) {
	bufs := make([]windows.WSABuf, len(v))
	var n uint32
	for i, b := range v {
		bufs[i] = windows.WSABuf{Len: bufferSize(b), Buf: &b[0]}
		if int(bufs[i].Len) != len(b) {
			bufs = bufs[:i+1]
			break
		}
	}
	err := windows.WSASend(windows.Handle(fd), &bufs[0], uint32(len(bufs)), &n, 0, nil, nil)
	return int(n), err
}
func Close(fd int) error { return windows.Closesocket(windows.Handle(fd)) }
func WouldBlock(err error) bool {
	return errors.Is(err, windows.WSAEWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

package socket

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var wsaPoll = winsock.NewProc("WSAPoll")

// WSAPOLLFD uses SOCKET (pointer width) and two signed shorts.
type PollFD struct {
	Fd              windows.Handle
	Events, Revents int16
}

const (
	PollRead   = 0x0100
	PollWrite  = 0x0010
	PollBroken = 0x0001 | 0x0002 | 0x0004
)

func NewPollFD(fd int, events int16) PollFD { return PollFD{Fd: windows.Handle(fd), Events: events} }
func Poll(fds []PollFD, ms int) (int, error) {
	n, _, err := wsaPoll.Call(uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)), uintptr(ms))
	if int32(n) < 0 {
		return 0, err
	}
	return int(n), nil
}

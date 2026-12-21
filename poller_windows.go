package ddio

import (
	"unsafe"

	sock "github.com/nyan233/ddio/internal/conn_handler"
	"golang.org/x/sys/windows"
)

var (
	winsock      = windows.NewLazySystemDLL("ws2_32.dll")
	wsaPoll      = winsock.NewProc("WSAPoll")
	ioctlSocket  = winsock.NewProc("ioctlsocket")
	acceptSocket = winsock.NewProc("accept")
)

// WSAPOLLFD uses SOCKET (pointer width) and two signed shorts.
type pollFD struct {
	Fd              windows.Handle
	Events, Revents int16
}

const (
	pollRead   = 0x0100
	pollWrite  = 0x0010
	pollBroken = 0x0001 | 0x0002 | 0x0004
)

func makePollFD(fd int) pollFD { return pollFD{Fd: windows.Handle(fd), Events: pollRead} }
func pollWait(fds []pollFD, ms int) (int, error) {
	n, _, err := wsaPoll.Call(uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)), uintptr(ms))
	if int32(n) < 0 {
		return 0, err
	}
	return int(n), nil
}

func nonblock(s windows.Handle) error {
	const fionbio = 0x8004667e
	var on uint32 = 1
	n, _, err := ioctlSocket.Call(uintptr(s), fionbio, uintptr(unsafe.Pointer(&on)))
	if int32(n) < 0 {
		return err
	}
	return nil
}

func winSocket(af, kind int32) (windows.Handle, error) {
	s, err := windows.WSASocket(af, kind, 0, nil, 0, windows.WSA_FLAG_OVERLAPPED|windows.WSA_FLAG_NO_HANDLE_INHERIT)
	if err != nil {
		return 0, err
	}
	if err = nonblock(s); err != nil {
		windows.Closesocket(s)
		return 0, err
	}
	return s, nil
}

type waker struct{ reader, writer int }

func newWaker() (waker, error) {
	// A connected loopback datagram pair can participate in WSAPoll.
	a, err := winSocket(windows.AF_INET, windows.SOCK_DGRAM)
	if err != nil {
		return waker{}, err
	}
	b, err := winSocket(windows.AF_INET, windows.SOCK_DGRAM)
	if err != nil {
		windows.Closesocket(a)
		return waker{}, err
	}
	w := waker{int(a), int(b)}
	for _, s := range []windows.Handle{a, b} {
		if err = windows.Bind(s, &windows.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			w.close()
			return waker{}, err
		}
	}
	for _, pair := range [][2]windows.Handle{{a, b}, {b, a}} {
		addr, err := windows.Getsockname(pair[1])
		if err == nil {
			err = windows.Connect(pair[0], addr)
		}
		if err != nil {
			w.close()
			return waker{}, err
		}
	}
	return w, nil
}
func (w waker) close() { sock.Close(w.reader); sock.Close(w.writer) }
func (w waker) wake() error {
	_, err := sock.Write(w.writer, []byte{1})
	if wouldBlock(err) {
		return nil
	}
	return err
}
func (w waker) drain() { var b [1]byte; _, _ = sock.Read(w.reader, b[:]) }

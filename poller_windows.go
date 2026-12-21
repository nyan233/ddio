package ddio

import (
	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/windows"
)

func newWaker() (waker, error) {
	// A connected loopback datagram pair can participate in WSAPoll.
	a, err := sock.WinSocket(windows.AF_INET, windows.SOCK_DGRAM)
	if err != nil {
		return waker{}, err
	}
	b, err := sock.WinSocket(windows.AF_INET, windows.SOCK_DGRAM)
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

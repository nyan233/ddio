//go:build unix

package ddio

import (
	"context"
	"net"

	"golang.org/x/sys/unix"
)

// Attach takes ownership of conn, including on failure. Only externally
// supplied connections need a duplicate: Go owns and closes the original fd.
func (e *Engine) Attach(ctx context.Context, conn *net.TCPConn, session any) (Conn, error) {
	s, err := detachSocket(conn)
	if err != nil {
		return nil, err
	}
	return e.waitDial(ctx, func(done func(Conn, error)) error {
		return e.register(s, session, &dialAttempt{ctx: ctx, done: done})
	})
}

func detachSocket(conn *net.TCPConn) (socket, error) {
	defer conn.Close()
	raw, err := conn.SyscallConn()
	if err != nil {
		return socket{}, err
	}
	var fd int
	var dupErr error
	err = raw.Control(func(old uintptr) {
		fd, dupErr = unix.FcntlInt(old, unix.F_DUPFD_CLOEXEC, 0)
	})
	if err != nil {
		return socket{}, err
	}
	if dupErr != nil {
		return socket{}, dupErr
	}
	if err = unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return socket{}, err
	}
	s := socket{fd: fd}
	s.setTCPAddrs(conn.LocalAddr().(*net.TCPAddr).AddrPort(), conn.RemoteAddr().(*net.TCPAddr).AddrPort())
	return s, nil
}

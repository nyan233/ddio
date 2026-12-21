//go:build unix

package ddio

import (
	"context"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

func (cfg *EngineConfig) keepAlive() time.Duration {
	if cfg.DisableKeepAlive {
		return -1
	}
	return 0
}

func (cfg *EngineConfig) listenTCP(addr string) (listener, error) {
	lc := net.ListenConfig{KeepAlive: cfg.keepAlive()}
	l, err := lc.Listen(context.Background(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	return &tcpListener{l.(*net.TCPListener)}, nil
}

type tcpListener struct{ *net.TCPListener }

func (l *tcpListener) accept() (socket, error) {
	c, err := l.AcceptTCP()
	if err != nil {
		return socket{}, err
	}
	return takeSocket(c)
}

func (cfg *EngineConfig) dialSocket(ctx context.Context, addr string) (socket, error) {
	d := net.Dialer{KeepAlive: cfg.keepAlive()}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return socket{}, err
	}
	return takeSocket(c.(*net.TCPConn))
}

// Duplicate with CLOEXEC before releasing Go's netpoll descriptor. Both
// descriptors share O_NONBLOCK. No net.TCPConn is retained by idle clients.
func takeSocket(c *net.TCPConn) (socket, error) {
	defer c.Close()
	raw, err := c.SyscallConn()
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
	return socket{fd: fd, local: c.LocalAddr().(*net.TCPAddr).AddrPort(), remote: c.RemoteAddr().(*net.TCPAddr).AddrPort()}, nil
}

// Attach takes ownership of conn, including on failure.
func (e *Engine) Attach(ctx context.Context, conn *net.TCPConn, session any) (Conn, error) {
	s, err := takeSocket(conn)
	if err != nil {
		return nil, err
	}
	return e.attach(ctx, s, session)
}

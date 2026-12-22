//go:build unix

package ddio

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"runtime"

	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/unix"
)

// The path may be renamed or replaced while the listener is open. Keep
// the identity from bind time and never unlink an existing path to bind.
type unixBinding struct {
	name string
	path string
	info os.FileInfo
}

func (b *unixBinding) unlink() error {
	if b.info == nil { // abstract address or bind failed
		return nil
	}
	now, err := os.Lstat(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if now.Mode()&os.ModeSocket == 0 || !os.SameFile(b.info, now) {
		return nil
	}
	err = unix.Unlink(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func unixSocket(name string) (int, error) {
	if name[0] == '@' && runtime.GOOS != "linux" && runtime.GOOS != "android" {
		return -1, unix.EAFNOSUPPORT
	}
	if len(name) >= len(unix.RawSockaddrUnix{}.Path) {
		return -1, unix.ENAMETOOLONG
	}
	return sock.UnixSocket()
}

func (cfg *EngineConfig) listenUnix(name string) (*listener, error) {
	opErr := func(err error) error {
		return &net.OpError{Op: "listen", Net: "unix", Addr: unixAddr(name), Err: err}
	}
	b := &unixBinding{name: name}
	if name[0] != '@' {
		b.path = name
		if name[0] != '/' {
			wd, err := os.Getwd()
			if err != nil {
				return nil, opErr(err)
			}
			// Keep the original directory for cleanup even after a chdir.
			b.path = wd + "/" + name
		}
	}
	fd, err := unixSocket(name)
	if err != nil {
		return nil, opErr(err)
	}
	err = unix.Bind(fd, &unix.SockaddrUnix{Name: name})
	if err == nil && b.path != "" {
		b.info, err = os.Lstat(b.path)
	}
	if err == nil {
		err = unix.Listen(fd, unix.SOMAXCONN)
	}
	if err != nil {
		unix.Close(fd)
		b.unlink()
		return nil, opErr(err)
	}
	l, err := cfg.newListener(fd, netip.AddrPort{}, b)
	if err != nil {
		b.unlink()
		return nil, opErr(err)
	}
	return l, nil
}

func (e *Engine) submitUnixDial(name string, session any, d *dialAttempt) error {
	fd, err := unixSocket(name)
	if err != nil {
		return dialError(unixAddr(name), err)
	}
	d.peer = &unix.SockaddrUnix{Name: name}
	return e.register(newUnixSocketConn(fd), session, d)
}

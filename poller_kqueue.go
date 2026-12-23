//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package ddio

import (
	"errors"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/unix"
)

type kqueue struct {
	waker
	fd     int
	events [batchSize]unix.Kevent_t
}

const nativeBackend = Kqueue

func nativePoller() (poller, error) {
	fd, err := unix.Kqueue()
	if errors.Is(err, unix.ENOSYS) {
		return nil, ErrBackendUnavailable
	}
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(fd)
	w, err := newWaker()
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	p := &kqueue{waker: w, fd: fd}
	if err = p.change(w.reader, unix.EVFILT_READ, unix.EV_ADD); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}
func (*kqueue) name() Backend { return nativeBackend }
func (p *kqueue) close()      { unix.Close(p.fd); p.waker.close() }
func (p *kqueue) add(c *connBase) error {
	return p.change(c.fd, unix.EVFILT_READ, unix.EV_ADD)
}
func (p *kqueue) connect(c *connBase, peer sock.Addr) error {
	if err := sock.StartConnect(c.fd, peer); err != nil {
		return err
	}
	return p.change(c.fd, unix.EVFILT_WRITE, unix.EV_ADD)
}
func (p *kqueue) finishConnect(c *connBase) error {
	if err := sock.CheckConnect(c.fd); err != nil {
		return err
	}
	if err := p.change(c.fd, unix.EVFILT_WRITE, unix.EV_DELETE); err != nil {
		return err
	}
	return p.add(c)
}
func (p *kqueue) setRead(conn reactorConn, on bool) error {
	if on {
		return p.change(conn.base().fd, unix.EVFILT_READ, unix.EV_ENABLE)
	}
	return p.change(conn.base().fd, unix.EVFILT_READ, unix.EV_DISABLE)
}
func (p *kqueue) setWrite(c *streamConn, on bool) error {
	if on {
		return p.change(c.fd, unix.EVFILT_WRITE, unix.EV_ADD)
	}
	return p.change(c.fd, unix.EVFILT_WRITE, unix.EV_DELETE)
}

// The reactor immediately closes the descriptor, removing both filters.
func (*kqueue) remove(int) {}

func (p *kqueue) wait(dst []event, d time.Duration) (int, error) {
	var timeout *unix.Timespec
	if d >= 0 {
		ts := unix.NsecToTimespec(d.Nanoseconds())
		timeout = &ts
	}
	n, err := unix.Kevent(p.fd, nil, p.events[:len(dst)], timeout)
	if err != nil {
		return 0, err
	}
	out := 0
	for _, ev := range p.events[:n] {
		fd := int(ev.Ident)
		if fd == p.reader {
			p.drain()
			continue
		}
		e := event{fd: fd, read: ev.Filter == unix.EVFILT_READ, write: ev.Filter == unix.EVFILT_WRITE}
		if ev.Flags&unix.EV_ERROR != 0 && ev.Data != 0 {
			e.err = unix.Errno(ev.Data)
		}
		dst[out] = e
		out++
	}
	return out, nil
}

func (p *kqueue) change(fd, filter, flags int) error {
	var change unix.Kevent_t
	unix.SetKevent(&change, fd, filter, flags)
	for {
		_, err := unix.Kevent(p.fd, []unix.Kevent_t{change}, nil, nil)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

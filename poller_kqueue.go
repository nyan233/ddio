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
	ids    map[int]uint64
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
	p := &kqueue{waker: w, fd: fd, ids: make(map[int]uint64)}
	if err = p.add(w.reader, 0); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}
func (*kqueue) name() Backend { return nativeBackend }
func (p *kqueue) close()      { unix.Close(p.fd); p.waker.close() }
func (p *kqueue) add(fd int, id uint64) error {
	if err := p.change(fd, unix.EVFILT_READ, unix.EV_ADD); err != nil {
		return err
	}
	p.ids[fd] = id
	return nil
}
func (p *kqueue) connect(fd int, id uint64, peer sock.Addr) error {
	if err := sock.StartConnect(fd, peer); err != nil {
		return err
	}
	if err := p.change(fd, unix.EVFILT_WRITE, unix.EV_ADD); err != nil {
		return err
	}
	p.ids[fd] = id
	return nil
}
func (p *kqueue) finishConnect(fd int, id uint64) error {
	if err := sock.CheckConnect(fd); err != nil {
		return err
	}
	if err := p.change(fd, unix.EVFILT_WRITE, unix.EV_DELETE); err != nil {
		return err
	}
	return p.add(fd, id)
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
func (p *kqueue) remove(fd int) {
	// The reactor immediately closes the last descriptor, removing both filters.
	delete(p.ids, fd)
}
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
	// Resolve the full batch before any callback can close and reuse an FD.
	for _, ev := range p.events[:n] {
		fd := int(ev.Ident)
		if fd == p.reader {
			p.drain()
			continue
		}
		id, ok := p.ids[fd]
		if !ok {
			continue
		}
		e := event{id: id, read: ev.Filter == unix.EVFILT_READ, write: ev.Filter == unix.EVFILT_WRITE}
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

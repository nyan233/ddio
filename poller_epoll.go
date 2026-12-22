//go:build linux

package ddio

import (
	"errors"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/unix"
)

type epoll struct {
	waker
	fd      int
	oneShot bool
	events  [batchSize]unix.EpollEvent
}

const nativeBackend = Epoll

func nativePoller() (poller, error) {
	fd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if errors.Is(err, unix.ENOSYS) {
		return nil, ErrBackendUnavailable
	}
	if err != nil {
		return nil, err
	}
	w, err := newWaker()
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	p := &epoll{fd: fd, waker: w}
	if err = p.add(w.reader, 0); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}
func (*epoll) name() Backend { return nativeBackend }
func (p *epoll) close()      { unix.Close(p.fd); p.waker.close() }

const epollRead = unix.EPOLLIN | unix.EPOLLRDHUP

// The wake pipe is already registered and must always remain level-triggered.
func (p *epoll) enableOneShot() { p.oneShot = true }

func (p *epoll) add(fd int, id uint64) error {
	return p.arm(unix.EPOLL_CTL_ADD, fd, id, epollRead)
}
func (p *epoll) connect(fd int, id uint64, peer sock.Addr) error {
	if err := sock.StartConnect(fd, peer); err != nil {
		return err
	}
	// CheckConnect can still return ErrConnectPending. Keep the dial LT
	// until finishConnect switches it to the normal read registration.
	return p.control(unix.EPOLL_CTL_ADD, fd, id, unix.EPOLLOUT)
}
func (p *epoll) finishConnect(fd int, id uint64) error {
	if err := sock.CheckConnect(fd); err != nil {
		return err
	}
	return p.arm(unix.EPOLL_CTL_MOD, fd, id, epollRead)
}
func (p *epoll) setWrite(c *streamConn, on bool) error {
	return p.interest(c.base(), !c.readPending, on)
}

func (p *epoll) setRead(conn reactorConn, on bool) error {
	write := watchingWrite(conn)
	if p.oneShot && !on && !write {
		// Delivery already disarmed the fd. Only the read completion needs MOD.
		return nil
	}
	return p.interest(conn.base(), on, write)
}

func (p *epoll) interest(c *connBase, read, write bool) error {
	var events uint32
	if read {
		events |= epollRead
	}
	if write {
		events |= unix.EPOLLOUT
	}
	if events == 0 {
		// An empty LT mask would still report HUP and ERR in a tight loop.
		if err := unix.EpollCtl(p.fd, unix.EPOLL_CTL_DEL, c.fd, nil); err != nil {
			return err
		}
		c.detached = true
		return nil
	}
	op := unix.EPOLL_CTL_MOD
	if c.detached {
		op = unix.EPOLL_CTL_ADD
		c.detached = false
	}
	return p.arm(op, c.fd, c.id, events)
}
func (p *epoll) remove(fd int) { _ = unix.EpollCtl(p.fd, unix.EPOLL_CTL_DEL, fd, nil) }
func (p *epoll) wait(dst []event, d time.Duration) (int, error) {
	n, err := unix.EpollWait(p.fd, p.events[:len(dst)], timeoutMillis(d))
	if err != nil {
		return 0, err
	}
	out := 0
	for _, ev := range p.events[:n] {
		id := uint64(uint32(ev.Fd)) | uint64(uint32(ev.Pad))<<32
		if id == 0 {
			p.drain()
			continue
		}
		dst[out] = event{id: id, read: ev.Events&(epollRead|unix.EPOLLERR|unix.EPOLLHUP) != 0,
			write: ev.Events&unix.EPOLLOUT != 0, rearm: p.oneShot}
		out++
	}
	return out, nil
}

func (p *epoll) arm(op, fd int, id uint64, events uint32) error {
	if p.oneShot && id != 0 {
		events |= unix.EPOLLONESHOT
	}
	return p.control(op, fd, id, events)
}

// Pack the registration ID into the 64-bit data union, never a Go pointer.
func (p *epoll) control(op, fd int, id uint64, events uint32) error {
	ev := unix.EpollEvent{Events: events, Fd: int32(id), Pad: int32(id >> 32)}
	return unix.EpollCtl(p.fd, op, fd, &ev)
}

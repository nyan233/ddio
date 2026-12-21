//go:build linux

package ddio

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

type epoll struct {
	waker
	fd     int
	events [batchSize]unix.EpollEvent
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
func (*epoll) name() Backend                 { return nativeBackend }
func (p *epoll) close()                      { unix.Close(p.fd); p.waker.close() }
func (p *epoll) add(fd int, id uint64) error { return p.control(unix.EPOLL_CTL_ADD, fd, id, false) }
func (p *epoll) setWrite(c *TCPConn, on bool) error {
	return p.control(unix.EPOLL_CTL_MOD, c.fd, c.id, on)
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
		dst[out] = event{id: id, read: ev.Events&(unix.EPOLLIN|unix.EPOLLERR|unix.EPOLLHUP|unix.EPOLLRDHUP) != 0, write: ev.Events&unix.EPOLLOUT != 0}
		out++
	}
	return out, nil
}

// Pack the registration ID into the 64-bit data union, never a Go pointer.
func (p *epoll) control(op, fd int, id uint64, on bool) error {
	ev := unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLRDHUP, Fd: int32(id), Pad: int32(id >> 32)}
	if on {
		ev.Events |= unix.EPOLLOUT
	}
	return unix.EpollCtl(p.fd, op, fd, &ev)
}

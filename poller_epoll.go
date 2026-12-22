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
func (*epoll) name() Backend { return nativeBackend }
func (p *epoll) close()      { unix.Close(p.fd); p.waker.close() }

const epollRead = unix.EPOLLIN | unix.EPOLLRDHUP

func (p *epoll) add(fd int, id uint64) error {
	return p.control(unix.EPOLL_CTL_ADD, fd, id, epollRead)
}
func (p *epoll) connect(fd int, id uint64, peer sock.Addr) error {
	if err := sock.StartConnect(fd, peer); err != nil {
		return err
	}
	return p.control(unix.EPOLL_CTL_ADD, fd, id, unix.EPOLLOUT)
}
func (p *epoll) finishConnect(fd int, id uint64) error {
	if err := sock.CheckConnect(fd); err != nil {
		return err
	}
	return p.control(unix.EPOLL_CTL_MOD, fd, id, epollRead)
}
func (p *epoll) setWrite(c *streamConn, on bool) error {
	events := uint32(epollRead)
	if on {
		events |= unix.EPOLLOUT
	}
	return p.control(unix.EPOLL_CTL_MOD, c.fd, c.id, events)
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
func (p *epoll) control(op, fd int, id uint64, events uint32) error {
	ev := unix.EpollEvent{Events: events, Fd: int32(id), Pad: int32(id >> 32)}
	return unix.EpollCtl(p.fd, op, fd, &ev)
}

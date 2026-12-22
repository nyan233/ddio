package ddio

import (
	"errors"
	"fmt"
	"syscall"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
)

func openPoller(backend Backend) (poller, error) {
	if backend == Poll {
		return newPoll()
	}
	if backend != Auto && backend != nativeBackend {
		return nil, fmt.Errorf("ddio: backend %q: %w", backend, ErrBackendUnavailable)
	}
	p, err := nativePoller()
	if backend == Auto && errors.Is(err, ErrBackendUnavailable) {
		return newPoll()
	}
	if err != nil {
		return nil, fmt.Errorf("ddio: backend %q: %w", backend, err)
	}
	return p, nil
}

// Poll uses parallel arrays. Index zero always belongs to the wake socket.
type pollSet struct {
	waker
	fds    []sock.PollFD
	ids    []uint64
	slots  map[int]int
	cursor int
}

func newPoll() (poller, error) {
	w, err := newWaker()
	if err != nil {
		return nil, err
	}
	p := &pollSet{waker: w, slots: make(map[int]int)}
	p.add(w.reader, 0)
	return p, nil
}

func (*pollSet) name() Backend { return Poll }
func (p *pollSet) add(fd int, id uint64) error {
	p.watch(fd, id, sock.PollRead)
	return nil
}
func (p *pollSet) watch(fd int, id uint64, events int16) {
	p.slots[fd] = len(p.fds)
	p.fds = append(p.fds, sock.NewPollFD(fd, events))
	p.ids = append(p.ids, id)
}
func (p *pollSet) connect(fd int, id uint64, peer sock.Addr) error {
	if err := sock.StartConnect(fd, peer); err != nil {
		return err
	}
	p.watch(fd, id, sock.PollWrite)
	return nil
}
func (p *pollSet) finishConnect(fd int, id uint64) error {
	if err := sock.CheckConnect(fd); err != nil {
		return err
	}
	p.fds[p.slots[fd]].Events = sock.PollRead
	return nil
}
func (p *pollSet) setWrite(c *streamConn, on bool) error {
	return p.interest(c.base(), !c.readPending, on)
}
func (p *pollSet) setRead(conn reactorConn, on bool) error {
	return p.interest(conn.base(), on, watchingWrite(conn))
}
func (p *pollSet) interest(c *connBase, read, write bool) error {
	i, ok := p.slots[c.fd]
	if ok && p.ids[i] != c.id {
		return ErrConnClosed
	}
	var events int16
	if read {
		events |= sock.PollRead
	}
	if write {
		events |= sock.PollWrite
	}
	switch {
	case events == 0:
		// Even a zero mask reports terminal conditions on a paused socket.
		p.remove(c.fd)
	case !ok:
		p.watch(c.fd, c.id, events)
	default:
		p.fds[i].Events = events
	}
	return nil
}
func (p *pollSet) remove(fd int) {
	i, ok := p.slots[fd]
	if !ok {
		return
	}
	last := len(p.fds) - 1
	p.fds[i], p.ids[i] = p.fds[last], p.ids[last]
	p.slots[int(p.fds[i].Fd)] = i
	delete(p.slots, fd)
	p.fds, p.ids = p.fds[:last], p.ids[:last]
}
func (p *pollSet) wait(dst []event, d time.Duration) (int, error) {
	n, err := sock.Poll(p.fds, timeoutMillis(d))
	if err != nil || n == 0 {
		return 0, err
	}
	out := 0
	for scanned := 0; scanned < len(p.fds) && n > 0 && out < len(dst); scanned++ {
		if p.cursor >= len(p.fds) {
			p.cursor = 0
		}
		i := p.cursor
		p.cursor++
		flags := p.fds[i].Revents
		if flags == 0 {
			continue
		}
		n--
		if i == 0 {
			p.drain()
			continue
		}
		dst[out] = event{id: p.ids[i], read: flags&(sock.PollRead|sock.PollBroken) != 0, write: flags&sock.PollWrite != 0}
		out++
	}
	return out, nil
}

type waker struct{ reader, writer int }

func (w waker) close() { sock.Close(w.reader); sock.Close(w.writer) }
func (w waker) wake() error {
	for {
		_, err := sock.Write(w.writer, []byte{1})
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if sock.WouldBlock(err) {
			return nil
		}
		return err
	}
}
func (w waker) drain() {
	var b [256]byte
	for {
		n, err := sock.Read(w.reader, b[:])
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if n < len(b) || err != nil {
			return
		}
	}
}

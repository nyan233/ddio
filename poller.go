package ddio

import (
	"errors"
	"fmt"
	"time"
)

func openPoller(cfg EngineConfig) (poller, error) {
	if cfg.Backend == Poll {
		return newPoll()
	}
	p, err := nativePoller(cfg)
	if cfg.Backend == Auto && errors.Is(err, ErrBackendUnavailable) {
		return newPoll()
	}
	if err != nil {
		return nil, fmt.Errorf("ddio: backend %q: %w", cfg.Backend, err)
	}
	return p, nil
}

// Poll uses parallel arrays. Index zero always belongs to the wake socket.
type pollSet struct {
	waker
	fds    []pollFD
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
	p.slots[fd] = len(p.fds)
	p.fds = append(p.fds, makePollFD(fd))
	p.ids = append(p.ids, id)
	return nil
}
func (p *pollSet) setWrite(c *TCPConn, on bool) error {
	i, ok := p.slots[c.fd]
	if !ok || p.ids[i] != c.id {
		return ErrConnClosed
	}
	p.fds[i].Events = pollRead
	if on {
		p.fds[i].Events |= pollWrite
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
	n, err := pollWait(p.fds, timeoutMillis(d))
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
		dst[out] = event{id: p.ids[i], read: flags&(pollRead|pollBroken) != 0, write: flags&pollWrite != 0}
		out++
	}
	return out, nil
}

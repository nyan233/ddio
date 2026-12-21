package ddio

import (
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	sock "github.com/nyan233/ddio/internal/conn_handler"
)

type reactor struct {
	e       *Engine
	p       poller
	pool    *localPool
	readBuf []byte
	conns   map[uint64]*TCPConn
	timers  timerHeap
	send    func(int, [][]byte) (int, error) // optional syscall substitute for deterministic short writes

	direct, buffered atomic.Uint64

	mu      sync.Mutex
	inbox   []*TCPConn
	stopped bool
}

// At most one pending command per connection. Never acquire a connection
// lock while holding the inbox lock. Wake only on the empty->nonempty edge.
func (r *reactor) enqueue(c *TCPConn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return false
	}
	r.inbox = append(r.inbox, c)
	if len(r.inbox) == 1 {
		if err := r.p.wake(); err != nil {
			go r.e.stop(err)
		}
	}
	return true
}

func (r *reactor) stop() {
	r.mu.Lock()
	r.stopped = true
	r.p.wake()
	r.mu.Unlock()
}

func (r *reactor) run() {
	defer r.e.workers.Done()
	defer r.p.close()
	var events [batchSize]event
	var work []*TCPConn
	for {
		r.mu.Lock()
		work, r.inbox = r.inbox, work[:0]
		stop := r.stopped
		r.mu.Unlock()
		for i, c := range work {
			work[i] = nil
			r.syncConn(c, stop)
		}
		if stop {
			for _, c := range r.conns {
				r.syncConn(c, true)
			}
			return
		}
		delay := r.timeout()
		// A failed wake must still allow bounded shutdown.
		if delay < 0 || delay > time.Second {
			delay = time.Second
		}
		n, err := r.p.wait(events[:], delay)
		if err != nil {
			if !errors.Is(err, syscall.EINTR) {
				r.e.stop(err)
			}
			continue
		}
		for _, ev := range events[:n] {
			c := r.conns[ev.id]
			if c == nil || c.isClosing() {
				continue
			}
			if ev.err != nil {
				c.terminate(ev.err)
				continue
			}
			if ev.read {
				r.read(c)
				if a, ok := r.p.(readArmer); ok && !c.isClosing() {
					if err := a.armRead(c.fd, c.id); err != nil {
						c.terminate(err)
					}
				}
			}
			if ev.completed > 0 {
				c.completeWrite(ev.completed)
			}
			if ev.write {
				c.flush()
			}
		}
	}
}

// Completion backends resubmit the notification after a read callback.
type readArmer interface{ armRead(int, uint64) error }

func (r *reactor) read(c *TCPConn) {
	h := r.e.cfg.Handler
	if h.OnRead != nil {
		h.OnRead(c)
		return
	}
	n, _ := c.Read(r.readBuf)
	if n > 0 {
		h.OnData(c, r.readBuf[:n:n])
	}
}

// Re-evaluate the desired state under the write lock. A late write can
// supersede a pending disarm without losing the writable notification.
func (r *reactor) syncConn(c *TCPConn, stop bool) {
	c.mu.Lock()
	if c.finished {
		c.mu.Unlock()
		return
	}
	if stop && !c.closing {
		c.closing = true
		c.cause = ErrEngineClosed
	}
	opening := !c.opened
	if opening && !c.closing {
		if err := r.p.add(c.fd, c.id); err != nil {
			c.cause = err
			c.closing = true
		} else {
			c.opened = true
			r.conns[c.id] = c
			r.pool.global.stats.connections.Add(1)
		}
	}
	want := c.pending > 0
	// A completion may empty the queue just before another Write refills it.
	resubmit := want && c.watching && !c.inFlight && r.p.name() == IOCP
	if !c.closing && (c.watching != want || resubmit) {
		if err := r.p.setWrite(c, want); err != nil {
			c.closing = true
			c.cause = err
		} else {
			c.watching = want
			r.pool.global.stats.changes.Add(1)
		}
	}
	r.updateTimer(c)
	c.dirty = false
	ready := c.ready
	c.ready = nil
	h := r.e.cfg.Handler
	if c.closing {
		cause := c.cause
		if c.opened {
			r.p.remove(c.fd)
			delete(r.conns, c.id)
			r.pool.global.stats.connections.Add(-1)
		}
		sock.Close(c.fd)
		c.discard()
		c.finished = true
		c.mu.Unlock()
		if ready != nil {
			ready <- cause
		}
		if c.opened {
			if h.OnClose != nil {
				h.OnClose(c, cause)
			}
		} else if ready == nil && !stop {
			r.e.report(cause)
		}
		c.mu.Lock()
		c.session = nil
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if opening {
		if h.OnOpen != nil {
			h.OnOpen(c)
		}
		if ready != nil {
			if c.isClosing() {
				ready <- ErrConnClosed
			} else {
				ready <- nil
			}
		}
	}
}

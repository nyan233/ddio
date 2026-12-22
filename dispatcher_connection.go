package ddio

import (
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
)

type reactor struct {
	e       *Engine
	p       poller
	pool    *localPool
	pipe    splicePipe
	readBuf []byte
	packets sock.PacketReader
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
	defer r.pipe.shutdown()
	armer, _ := r.p.(readArmer)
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
			// Closed connections can outlive the engine. Release the shared
			// receive buffers even when a caller retains a connection.
			r.packets = sock.PacketReader{}
			r.readBuf = nil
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
			if c == nil {
				continue
			}
			if !c.opened {
				r.openConn(c, false, ev.err)
				continue
			}
			if c.isClosing() {
				continue
			}
			if ev.err != nil {
				c.terminate(ev.err)
				continue
			}
			if ev.read {
				r.read(c)
				if armer != nil && !c.isClosing() {
					if err := armer.armRead(c.fd, c.id, c.udp() != nil); err != nil {
						c.terminate(err)
					}
				}
			}
			if ev.write {
				c.flush()
			}
		}
	}
}

func (r *reactor) addRead(c *TCPConn) error {
	if a, ok := r.p.(readArmer); ok && c.udp() != nil {
		return a.addPacket(c.fd, c.id)
	}
	return r.p.add(c.fd, c.id)
}

func (r *reactor) read(c *TCPConn) {
	h := r.e.cfg.Handler
	if h.OnRead != nil {
		h.OnRead(c.publicConn())
		return
	}
	if u := c.udp(); u != nil {
		r.readPacket(u)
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
	if !c.opened {
		r.openConn(c, stop, nil)
		return
	}
	c.mu.Lock()
	if c.finished {
		c.mu.Unlock()
		return
	}
	if stop && !c.closing {
		c.closing = true
		c.cause = ErrEngineClosed
	}
	want := c.pending > 0
	if !c.closing && c.watching != want {
		if err := r.p.setWrite(c, want); err != nil {
			c.closing = true
			c.cause = err
		} else {
			c.setWatching(want)
		}
	}
	r.updateTimer(c)
	c.dirty = false
	if c.closing {
		cause := c.cause
		r.p.remove(c.fd)
		delete(r.conns, c.id)
		r.pool.global.stats.connections.Add(-1)
		sock.Close(c.fd)
		c.discard()
		c.finished = true
		c.mu.Unlock()
		if onClose := r.e.cfg.Handler.OnClose; onClose != nil {
			onClose(c.publicConn(), cause)
		}
		c.mu.Lock()
		c.session = nil
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
}

// Called with c.mu held on transitions between idle and pending writes.
func (c *TCPConn) setWatching(on bool) {
	c.watching = on
	c.r.pool.global.stats.changes.Add(1)
}

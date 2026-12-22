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
	conns   map[uint64]reactorConn
	timers  timerHeap
	send    func(int, [][]byte) (int, error) // optional syscall substitute for deterministic short writes

	direct, buffered atomic.Uint64

	mu      sync.Mutex
	inbox   []connCommand
	stopped bool
}

// Only the initial registration carries a concrete socket. Later updates
// use the unique ID, so connBase needs no back pointer to a protocol type.
// A command arriving after retirement cannot match a reused descriptor.
type connCommand struct {
	add reactorConn
	id  uint64
}

// At most one pending command per connection. Never acquire a connection
// lock while holding the inbox lock. Wake only on the empty->nonempty edge.
func (r *reactor) enqueue(cmd connCommand) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return false
	}
	r.inbox = append(r.inbox, cmd)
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
	var work []connCommand
	for {
		r.mu.Lock()
		work, r.inbox = r.inbox, work[:0]
		stop := r.stopped
		r.mu.Unlock()
		for i, cmd := range work {
			work[i] = connCommand{}
			conn := cmd.add
			if conn == nil {
				conn = r.conns[cmd.id]
			}
			if conn != nil {
				r.syncConn(conn, stop)
			}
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
			conn := r.conns[ev.id]
			if conn == nil {
				continue
			}
			c := conn.base()
			if !c.opened {
				r.openConn(conn, false, ev.err)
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
				r.read(conn)
				if armer != nil && !c.isClosing() {
					_, packet := conn.(*UDPConn)
					if err := armer.armRead(c.fd, c.id, packet); err != nil {
						c.terminate(err)
					}
				}
			}
			if ev.write {
				if s, ok := conn.(streamSocket); ok {
					s.stream().flush()
				}
			}
		}
	}
}

func (r *reactor) addRead(conn reactorConn) error {
	c := conn.base()
	_, packet := conn.(*UDPConn)
	if a, ok := r.p.(readArmer); ok && packet {
		return a.addPacket(c.fd, c.id)
	}
	return r.p.add(c.fd, c.id)
}

func (r *reactor) read(c reactorConn) {
	h := r.e.cfg.Handler
	if h.OnRead != nil {
		h.OnRead(c)
		return
	}
	if u, ok := c.(*UDPConn); ok {
		r.readPacket(u)
		return
	}
	n, _ := c.Read(r.readBuf)
	if n > 0 {
		h.OnData(c, r.readBuf[:n:n])
	}
}

// Apply lifecycle changes on the owning reactor. Stream queues are
// discarded only after the poller has retired any in-flight send.
func (r *reactor) syncConn(conn reactorConn, stop bool) {
	c := conn.base()
	if !c.opened {
		r.openConn(conn, stop, nil)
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
	var stream *streamConn
	if s, ok := conn.(streamSocket); ok {
		stream = s.stream()
		if !c.closing {
			stream.syncWrite()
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
		if stream != nil {
			stream.discard()
		}
		c.finished = true
		c.mu.Unlock()
		if onClose := r.e.cfg.Handler.OnClose; onClose != nil {
			onClose(conn, cause)
		}
		c.mu.Lock()
		c.session = nil
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
}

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
	e    *Engine
	p    poller
	pool *localPool
	pipe splicePipe
	readBuffers
	parked  [][]handlerTask
	conns   map[int]reactorConn // fd -> socket, owned by this reactor
	timers  timerHeap
	drained chan struct{}                    // a closing connection has no remaining users
	send    func(int, [][]byte) (int, error) // optional syscall substitute for deterministic short writes

	direct, buffered atomic.Uint64

	mu      sync.Mutex
	inbox   []connCommand
	stopped bool
	wakes   sync.WaitGroup // registered under mu, drained before poller shutdown
}

// Registration and worker completions carry the socket itself. Methods on
// connBase only have the embedded base, which also identifies the original
// socket without a back pointer in every connection.
type connCommand struct {
	conn     reactorConn
	update   *connBase
	readDone bool
	slot     *handlerWorker
}

// Wake only on the empty-to-nonempty edge. Neither the inbox nor a
// connection lock may be held across a wake syscall.
func (r *reactor) enqueue(cmd connCommand) bool {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return false
	}
	r.inbox = append(r.inbox, cmd)
	wake := len(r.inbox) == 1
	if wake {
		r.wakes.Add(1)
	}
	r.mu.Unlock()
	if wake {
		err := r.p.wake()
		r.wakes.Done()
		if err != nil {
			go r.e.stop(err)
		}
	}
	return true
}

func (r *reactor) stop() {
	r.mu.Lock()
	r.stopped = true
	r.wakes.Add(1)
	r.mu.Unlock()
	r.p.wake()
	r.wakes.Done()
}

func (r *reactor) apply(cmd connCommand, stop bool) {
	switch {
	case cmd.slot != nil:
		if stop {
			cmd.slot.release()
		} else {
			r.resumeHandler(cmd.slot)
		}
	case cmd.readDone:
		if !stop {
			r.resumeRead(cmd.conn)
		}
	case cmd.update != nil:
		// A delayed close, deadline or dial cancellation must not touch
		// a new socket that inherited the same descriptor.
		c := cmd.update
		if conn := r.conns[c.fd]; conn != nil && conn.base() == c {
			r.syncConn(conn, stop)
		}
	default:
		r.syncConn(cmd.conn, stop)
	}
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
			r.apply(cmd, stop)
		}
		if stop {
			for _, c := range r.conns {
				r.syncConn(c, true)
			}
			// Closed connections can outlive the engine. Release the shared
			// receive buffers even when a caller retains a connection.
			r.packets = sock.PacketReader{}
			r.readBuf = nil
			// Once stopped no producer can register another wake. Drain any
			// in progress before closing the poller's wake descriptor.
			r.wakes.Wait()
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
		// Registrations always go through the inbox. Even if a callback
		// closes a socket, no replacement can enter this table mid-batch.
		for _, ev := range events[:n] {
			conn := r.conns[ev.fd]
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
			if len(r.e.handlers) != 0 {
				r.workerEvent(conn, ev)
				continue
			}
			if ev.read && !c.readPending {
				if armer == nil {
					r.read(conn)
				} else {
					r.readCompletion(conn, armer)
				}
			}
			// Readiness backends can report a hangup even while reads
			// are disabled. IOCP sends must await their own completion.
			if ev.write || (armer == nil && ev.read && c.readPending && watchingWrite(conn)) {
				if s, ok := conn.(streamSocket); ok {
					s.stream().flush()
				}
			}
		}
	}
}

func (r *reactor) readCompletion(conn reactorConn, armer readArmer) {
	c := conn.base()
	s, stream := conn.(streamSocket)
	if !stream || !s.stream().readPaused.Load() {
		r.read(conn)
	}
	if c.isClosing() {
		return
	}
	if stream && s.stream().readPaused.Load() {
		c.readPending = true
		return
	}
	if err := armer.armRead(c, !stream); err != nil {
		c.terminate(err)
	}
}

func (r *reactor) addRead(conn reactorConn) error {
	c := conn.base()
	_, packet := conn.(*UDPConn)
	if a, ok := r.p.(readArmer); ok && packet {
		return a.addPacket(c)
	}
	return r.p.add(c)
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
	// Only this reactor can close the fd, and it cannot retire it mid-read.
	base := c.base()
	n, err := sock.Read(base.fd, r.readBuf)
	n, _ = streamReadResult(n, err, base.terminate)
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
	if c.state.Load() == retired {
		c.mu.Unlock()
		return
	}
	if stop && !c.isClosing() {
		c.closeLocked(ErrEngineClosed)
	}
	var stream *streamConn
	var drain func(Conn)
	if s, ok := conn.(streamSocket); ok {
		stream = s.stream()
		if !c.isClosing() && stream.readChanged {
			stream.readChanged = false
			stream.syncRead(conn)
		}
		if !c.isClosing() {
			stream.syncWrite()
		}
		if stream.pending == 0 || c.isClosing() {
			drain, stream.drain = stream.drain, nil
		}
	}
	r.updateTimer(c)
	c.update = synced
	if c.isClosing() {
		c.mu.Unlock()
		// Taking mu above drained writers and transfers. No new I/O can
		// start. Drain public reads and session stores before OnClose.
		for c.state.Load() != closingBit {
			<-r.drained
		}
		r.p.remove(c.fd)
		delete(r.conns, c.fd)
		r.pool.global.stats.connections.Add(-1)
		sock.Close(c.fd)
		if stream != nil {
			stream.discard()
		}
		if len(r.e.handlers) != 0 && (c.readPending || r.e.cfg.Handler.OnClose != nil) {
			r.submitHandler(conn, true)
			return
		}
		finishHandler(r.e.cfg.Handler, conn)
		return
	}
	c.mu.Unlock()
	if drain != nil {
		drain(conn)
	}
}

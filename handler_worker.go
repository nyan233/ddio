package ddio

import (
	"sync"
	"sync/atomic"

	sock "github.com/nyan233/ddio/internal/socket"
)

// One reader per execution loop. No queued job owns a byte buffer.
type readBuffers struct {
	readBuf []byte
	packets sock.PacketReader
}

type handlerTask struct {
	conn  reactorConn
	close bool
}

// A parked read only needs an ID. A close retains the original object
// after it leaves the reactor's map, even if the OS reuses its fd.
type parkedHandler struct {
	readID  uint64
	closing reactorConn
}

type handlerWorker struct {
	index  int
	tasks  chan handlerTask
	parked atomic.Int64

	// Each free slot belongs to either this counter or one reactor. This
	// lets a full queue wake exactly one producer without a lost wakeup.
	mu      sync.Mutex
	free    int
	waiters []*reactor
}

func (e *Engine) startHandlers() {
	if e.cfg.HandlerWorkers == 0 {
		return
	}
	e.handlers = make([]handlerWorker, e.cfg.HandlerWorkers)
	e.handlersDone.Add(len(e.handlers))
	for i := range e.handlers {
		w := &e.handlers[i]
		w.index = i
		w.free = e.cfg.HandlerQueueSize
		w.tasks = make(chan handlerTask, w.free)
		go w.run(e)
	}
}

func (e *Engine) handlerFor(fd int) *handlerWorker {
	// Mix the high bits too: Windows socket handles are typically aligned.
	x := uint64(fd) * 0x9e3779b97f4a7c15
	return &e.handlers[(x^(x>>32))%uint64(len(e.handlers))]
}

func (w *handlerWorker) reserve(r *reactor) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.free != 0 {
		w.free--
		return true
	}
	w.waiters = append(w.waiters, r)
	return false
}

func (w *handlerWorker) release() {
	for {
		w.mu.Lock()
		if len(w.waiters) == 0 {
			w.free++
			w.mu.Unlock()
			return
		}
		r := w.waiters[0]
		copy(w.waiters, w.waiters[1:])
		w.waiters = w.waiters[:len(w.waiters)-1]
		w.mu.Unlock()
		if r.enqueue(connCommand{slot: w}) {
			return
		}
	}
}

// Only the owner reactor submits for a socket. Once it has a waiter,
// later events join the same FIFO, including the terminal callback.
func (r *reactor) submitHandler(conn reactorConn, closing bool) {
	c := conn.base()
	w := r.e.handlerFor(c.fd)
	q := &r.parked[w.index]
	if len(*q) == 0 && w.reserve(r) {
		w.tasks <- handlerTask{conn: conn, close: closing}
		return
	}
	if closing {
		*q = append(*q, parkedHandler{closing: conn})
	} else {
		*q = append(*q, parkedHandler{readID: c.id})
	}
	w.parked.Add(1)
}

// The worker reserved one channel slot for this reactor. Discard stale
// reads without spending it and register at most one waiter per reactor.
func (r *reactor) resumeHandler(w *handlerWorker) {
	q := &r.parked[w.index]
	for len(*q) > 0 {
		next := (*q)[0]
		(*q)[0] = parkedHandler{}
		*q = (*q)[1:]
		if len(*q) == 0 {
			*q = nil // don't pin a burst's backing array on an idle reactor
		}
		w.parked.Add(-1)
		conn := next.closing
		if conn == nil {
			conn = r.conns[next.readID]
			if conn == nil || conn.base().isClosing() {
				continue
			}
		}
		w.tasks <- handlerTask{conn: conn, close: next.closing != nil}
		if len(*q) == 0 || !w.reserve(r) {
			return
		}
	}
	w.release()
}

func (w *handlerWorker) run(e *Engine) {
	defer e.handlersDone.Done()
	var buf readBuffers
	for t := range w.tasks {
		w.release()
		if t.close {
			finishHandler(e.cfg.Handler, t.conn)
			continue
		}
		c := t.conn.base()
		if c.isClosing() || e.ctx.Err() != nil {
			continue
		}
		if u, ok := t.conn.(*UDPConn); ok {
			buf.readPacket(u)
		} else {
			if buf.readBuf == nil {
				buf.readBuf = make([]byte, e.cfg.ReadBufferSize)
			}
			if n, _ := t.conn.Read(buf.readBuf); n > 0 && !c.isClosing() {
				e.cfg.Handler.OnData(t.conn, buf.readBuf[:n:n])
			}
		}
		if !c.isClosing() {
			c.r.enqueue(connCommand{id: c.id, readDone: true})
		}
	}
	// Closing tasks happens after every reactor exits. Reads are cancelled,
	// but each parked close still owns a session and must run exactly once.
	for _, r := range e.loops {
		for _, p := range r.parked[w.index] {
			w.parked.Add(-1)
			if p.closing != nil {
				finishHandler(e.cfg.Handler, p.closing)
			}
		}
		r.parked[w.index] = nil
	}
}

func finishHandler(h Handler, conn reactorConn) {
	c := conn.base()
	if h.OnClose != nil {
		h.OnClose(conn, c.cause)
	}
	c.finish()
}

// Reads stay disarmed through the callback, but writes and timers remain
// reactor-owned. A one-shot write-only event also consumes the read arm.
func (r *reactor) workerEvent(conn reactorConn, ev event) {
	c := conn.base()
	if ev.write || (ev.read && c.readPending && watchingWrite(conn)) {
		if s, ok := conn.(streamSocket); ok {
			s.stream().flush()
		}
	}
	if c.isClosing() {
		return
	}
	dispatch := ev.read && !c.readPending
	if dispatch {
		c.readPending = true
	}
	if dispatch || ev.rearm {
		if err := r.p.setRead(conn, !c.readPending); err != nil {
			c.terminate(err)
			return
		}
	}
	if dispatch {
		r.submitHandler(conn, false)
	}
}

func (r *reactor) resumeRead(id uint64) {
	conn := r.conns[id]
	if conn == nil {
		return
	}
	c := conn.base()
	if !c.readPending || c.isClosing() {
		return
	}
	c.readPending = false
	if err := r.p.setRead(conn, true); err != nil {
		c.terminate(err)
	}
}

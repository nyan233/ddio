package ddio

import "sync"

// reactorConn is the full socket registered with a reactor. Only the socket
// owner is registered, never a UDP reply view.
type reactorConn interface {
	Conn
	base() *connBase
}

// connBase owns descriptor lifetime and state shared by every protocol.
type connBase struct {
	fd        int
	r         *reactor
	id        uint64
	mu        sync.Mutex
	session   any
	deadlines *deadlines
	cause     error
	dial      *dialAttempt // cleared before OnOpen

	closing, dirty, opened, finished bool
}

func (c *connBase) base() *connBase { return c }
func (c *connBase) ID() uint64      { return c.id }

func (c *connBase) SetSession(v any) {
	c.mu.Lock()
	if !c.finished {
		c.session = v
	}
	c.mu.Unlock()
}
func (c *connBase) Session() any    { c.mu.Lock(); defer c.mu.Unlock(); return c.session }
func (c *connBase) isClosing() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.closing }

func (c *connBase) notifyLocked() {
	if !c.dirty {
		c.dirty = true
		c.r.enqueue(connCommand{id: c.id})
	}
}
func (c *connBase) failLocked(err error) {
	if c.closing {
		return
	}
	c.closing = true
	c.cause = err
	c.notifyLocked()
}
func (c *connBase) terminate(err error) { c.mu.Lock(); c.failLocked(err); c.mu.Unlock() }

// Close rejects new I/O immediately. The reactor drops queued bytes.
func (c *connBase) Close() error { c.terminate(nil); return nil }

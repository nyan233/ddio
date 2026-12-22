package ddio

import (
	"sync"
	"sync/atomic"
)

// reactorConn is the full socket registered with a reactor. Only the socket
// owner is registered, never a UDP reply view.
type reactorConn interface {
	Conn
	base() *connBase
}

// connBase owns descriptor lifetime and state shared by every protocol.
// The reactor alone opens and retires descriptors. mu serializes writes,
// transfers, sessions, deadlines and close requests. Callbacks run without it.
type connBase struct {
	fd        int
	r         *reactor
	id        uint64
	mu        sync.Mutex
	session   any
	deadlines *deadlines
	cause     error
	dial      *dialAttempt // cleared before OnOpen

	state  atomic.Int32 // sign bit closes admission, low bits count concurrent users
	update syncState
	opened bool
}

func (c *connBase) base() *connBase { return c }
func (c *connBase) ID() uint64      { return c.id }

func (c *connBase) SetSession(v any) {
	c.mu.Lock()
	if !c.isClosing() {
		c.session = v
	}
	c.mu.Unlock()
}

func (c *connBase) Session() any { c.mu.Lock(); defer c.mu.Unlock(); return c.session }

func (c *connBase) finish() {
	c.mu.Lock()
	c.state.Store(retired)
	c.session = nil
	c.mu.Unlock()
}

const (
	closingBit = -1 << 31
	retired    = -1 // after OnClose, when no users remain
)

func (c *connBase) isClosing() bool { return c.state.Load() < 0 }

// Public reads must finish before the reactor retires
// the fd and delivers OnClose. One CAS checks and reserves the lifetime.
func (c *connBase) beginUse() bool {
	for {
		state := c.state.Load()
		if state < 0 {
			return false
		}
		if c.state.CompareAndSwap(state, state+1) {
			return true
		}
	}
}

func (c *connBase) endUse() {
	if c.state.Add(-1) == closingBit {
		// One waiter per reactor. It always rechecks the connection state.
		select {
		case c.r.drained <- struct{}{}:
		default:
		}
	}
}

// Serialized by mu. Publish the first cause before rejecting new I/O.
func (c *connBase) closeLocked(err error) {
	c.cause = err
	c.state.Add(closingBit)
}

// The first writer that observes a state change claims responsibility for
// submitting it. Later changes coalesce until the reactor rechecks under mu.
type syncState uint8

const (
	synced syncState = iota
	syncNeeded
	syncQueued
)

func (c *connBase) requestSyncLocked() {
	if c.update == synced {
		c.update = syncNeeded
	}
}

// Reserve the queue entry before releasing mu. The caller must release
// every connection lock it holds before submitting the update.
func (c *connBase) unlockForSync() bool {
	submit := c.update == syncNeeded
	if submit {
		c.update = syncQueued
	}
	c.mu.Unlock()
	return submit
}

func (c *connBase) unlockAndNotify() {
	if c.unlockForSync() {
		c.r.enqueue(connCommand{id: c.id})
	}
}

func (c *connBase) failLocked(err error) {
	if c.isClosing() {
		return
	}
	c.closeLocked(err)
	c.requestSyncLocked()
}
func (c *connBase) terminate(err error) {
	if c.isClosing() {
		return
	}
	c.mu.Lock()
	c.failLocked(err)
	c.unlockAndNotify()
}

// Close rejects new I/O immediately. The reactor retires the socket.
func (c *connBase) Close() error { c.terminate(nil); return nil }

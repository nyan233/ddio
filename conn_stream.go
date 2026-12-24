package ddio

import (
	"errors"
	"io"
	"sync/atomic"
	"syscall"

	sock "github.com/nyan233/ddio/internal/socket"
)

// TCP and Unix streams use the same ordered write queue and transfers.
// Only these sockets need writable notifications or in-flight sends.
type streamConn struct {
	connBase
	head, tail                      *segment
	drain                           func(Conn)
	pending                         int
	writeWaiters                    atomic.Int32
	watching, inFlight, readChanged bool
	readPaused                      atomic.Bool
}

type streamSocket interface {
	reactorConn
	stream() *streamConn
	setEndpoints(local, remote sock.Addr, cfg *EngineConfig)
}

func (c *streamConn) stream() *streamConn { return c }

func (c *streamConn) SetReadEnabled(enabled bool) error {
	if c.r.e.cfg.Handler.OnRead == nil {
		return syscall.EOPNOTSUPP
	}
	c.mu.Lock()
	defer c.unlockAndNotify()
	if c.isClosing() {
		return ErrConnClosed
	}
	paused := !enabled
	if c.readPaused.Load() != paused {
		c.readPaused.Store(paused)
		c.readChanged = true
		c.requestSyncLocked()
	}
	return nil
}

func (c *streamConn) NotifyWhenDrained(minPending int, fn func(Conn)) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isClosing() || c.pending == 0 || c.pending < minPending || fn == nil || c.r.e.cfg.Handler.OnRead == nil {
		return false
	}
	c.drain = fn
	return true
}

// Only the reactor changes readPending. IOCP cannot disable a zero-byte
// receive already in flight. Leave it armed until its completion arrives.
func (c *streamConn) syncRead(conn reactorConn) {
	paused := c.readPaused.Load()
	if paused == c.readPending {
		return
	}
	if _, completion := c.r.p.(readArmer); completion && paused {
		return
	}
	if err := c.r.p.setRead(conn, !paused); err != nil {
		c.failLocked(err)
		return
	}
	c.readPending = paused
}

// Read makes one nonblocking read. A temporary lack of data returns EAGAIN.
func (c *streamConn) Read(p []byte) (int, error) {
	if !c.beginUse() {
		return 0, ErrConnClosed
	}
	if len(p) == 0 {
		c.endUse()
		return 0, nil
	}
	n, err := sock.Read(c.fd, p)
	c.endUse()
	return streamReadResult(n, err, c.terminate)
}

// Transfers already hold the source lock for the duration of the read.
func (c *streamConn) readResultLocked(n int, err error) (int, error) {
	return streamReadResult(n, err, c.failLocked)
}

func streamReadResult(n int, err error, fail func(error)) (int, error) {
	if n < 0 {
		n = 0
	}
	if err == nil && n == 0 {
		err = io.EOF
	}
	if err != nil && !sock.WouldBlock(err) && !errors.Is(err, syscall.EINTR) {
		fail(err)
	}
	return n, err
}

// Called under the connection lock. Another Write can supersede a pending
// disarm, so recompute the desired state on the reactor.
func (c *streamConn) syncWrite() {
	want := c.pending > 0
	if c.watching == want {
		return
	}
	if err := c.r.p.setWrite(c, want); err != nil {
		c.failLocked(err)
		return
	}
	c.setWatching(want)
}

// Called with c.mu held on transitions between idle and pending writes.
func (c *streamConn) setWatching(on bool) {
	c.watching = on
	c.r.pool.global.stats.changes.Add(1)
}

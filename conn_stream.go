package ddio

import (
	"errors"
	"io"
	"syscall"

	sock "github.com/nyan233/ddio/internal/socket"
)

// TCP and Unix streams use the same ordered write queue and transfers.
// Only these sockets need writable notifications or in-flight sends.
type streamConn struct {
	connBase
	head, tail         *segment
	pending            int
	watching, inFlight bool
}

type streamSocket interface {
	reactorConn
	stream() *streamConn
	setEndpoints(local, remote sock.Addr, cfg *EngineConfig)
}

func (c *streamConn) stream() *streamConn { return c }

// Read makes one nonblocking read. A temporary lack of data returns EAGAIN.
func (c *streamConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return 0, ErrConnClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	return c.readResultLocked(sock.Read(c.fd, p))
}

func (c *streamConn) readResultLocked(n int, err error) (int, error) {
	if n < 0 {
		n = 0
	}
	if err == nil && n == 0 {
		err = io.EOF
	}
	if err != nil && !sock.WouldBlock(err) && !errors.Is(err, syscall.EINTR) {
		c.failLocked(err)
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

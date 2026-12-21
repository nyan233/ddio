package ddio

import (
	"errors"
	"io"
	"net"
	"sync"
	"syscall"

	sock "github.com/nyan233/ddio/internal/conn_handler"
)

// TCPConn remains valid through OnClose. The mutex guards descriptor lifetime,
// FIFO order, session and requested deadlines. No callback runs under it.
type TCPConn struct {
	socket
	r          *reactor
	id         uint64
	mu         sync.Mutex
	session    any
	head, tail *segment
	pending    int
	deadlines  *deadlines
	cause      error
	ready      chan error

	closing, dirty, watching   bool
	inFlight, opened, finished bool
}

func (c *TCPConn) ID() uint64           { return c.id }
func (c *TCPConn) LocalAddr() net.Addr  { return net.TCPAddrFromAddrPort(c.local) }
func (c *TCPConn) RemoteAddr() net.Addr { return net.TCPAddrFromAddrPort(c.remote) }
func (c *TCPConn) SetSession(v any) {
	c.mu.Lock()
	if !c.finished {
		c.session = v
	}
	c.mu.Unlock()
}
func (c *TCPConn) Session() any    { c.mu.Lock(); defer c.mu.Unlock(); return c.session }
func (c *TCPConn) isClosing() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.closing }

func (c *TCPConn) notifyLocked() {
	if !c.dirty {
		c.dirty = true
		c.r.enqueue(c)
	}
}
func (c *TCPConn) failLocked(err error) {
	if c.closing {
		return
	}
	c.closing = true
	c.cause = err
	c.notifyLocked()
}
func (c *TCPConn) terminate(err error) { c.mu.Lock(); c.failLocked(err); c.mu.Unlock() }

// Close rejects new I/O immediately. The reactor drops queued bytes.
func (c *TCPConn) Close() error { c.terminate(nil); return nil }

func wouldBlock(err error) bool { return sock.WouldBlock(err) }

// Read makes one nonblocking read. A temporary lack of data returns EAGAIN.
func (c *TCPConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return 0, ErrConnClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := sock.Read(c.fd, p)
	if n < 0 {
		n = 0
	}
	if err == nil && n == 0 {
		err = io.EOF
	}
	if err != nil && !wouldBlock(err) && !errors.Is(err, syscall.EINTR) {
		c.failLocked(err)
	}
	return n, err
}

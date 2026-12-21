package ddio

import (
	"errors"
	"io"
	"syscall"

	sock "github.com/nyan233/ddio/internal/conn_handler"
)

// Write accepts p in FIFO order. Only bytes from p count toward the result.
// The caller may reuse p immediately, even when the socket is backlogged.
func (c *TCPConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return 0, ErrConnClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	hadData := c.pending > 0
	var sent int
	var err error
	if !c.inFlight {
		sent, err = c.sendLocked(p, 0)
	}
	if err == nil && len(p)-sent >= c.r.e.cfg.MaxWriteBufferSize-c.pending {
		err = ErrWriteBufferFull
	}
	if err == nil && sent < len(p) {
		err = c.appendLocked(p[sent:])
	}
	if err != nil {
		c.failLocked(err)
		return sent, err
	}
	if sent == len(p) {
		c.r.direct.Add(1)
	} else {
		c.r.buffered.Add(1)
	}
	if hadData != (c.pending > 0) {
		c.notifyLocked()
	}
	return len(p), nil
}

// completeWrite runs on the completion-port owner, never on a business goroutine.
func (c *TCPConn) completeWrite(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return
	}
	c.inFlight = false
	c.consume(n)
	if c.pending == 0 {
		c.notifyLocked()
		return
	}
	if err := c.r.p.setWrite(c, true); err != nil {
		c.failLocked(err)
	}
}

func (c *TCPConn) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || c.pending == 0 {
		return
	}
	if _, err := c.sendLocked(nil, flushBudget); err != nil {
		c.failLocked(err)
		return
	}
	if c.pending == 0 {
		c.notifyLocked()
	}
}

// A positive budget is only used by asynchronous flushes. Both old and new
// bytes share the same four attempts. Never skip an unsent prefix.
func (c *TCPConn) sendLocked(p []byte, budget int) (int, error) {
	sent := 0
	for i := 0; i < writeAttempts && (c.pending > 0 || sent < len(p)); i++ {
		var n int
		var err error
		if c.head == nil && c.r.send == nil {
			n, err = sock.Write(c.fd, p[sent:])
		} else {
			n, err = c.vectorWrite(p[sent:], budget)
		}
		if n > 0 {
			used := n
			if used > c.pending {
				used = c.pending
			}
			if used > 0 {
				c.consume(used)
			}
			sent += n - used
			if budget > 0 {
				budget -= n
			}
		}
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if wouldBlock(err) {
				break
			}
			return sent, err
		}
		if n <= 0 {
			return sent, io.ErrNoProgress
		}
		if len(p) == 0 && budget <= 0 {
			break
		}
	}
	return sent, nil
}

func (c *TCPConn) vectorWrite(p []byte, budget int) (int, error) {
	var v [maxVectors][]byte
	count := 0
	for s := c.head; s != nil && count < len(v); s = s.next {
		b := s.buf[s.start:s.end]
		if budget > 0 && len(b) > budget {
			b = b[:budget]
		}
		v[count] = b
		count++
		if budget > 0 {
			budget -= len(b)
			if budget == 0 {
				break
			}
		}
	}
	if len(p) > 0 && count < len(v) {
		v[count] = p
		count++
	}
	if c.r.send != nil {
		// Keep the syscall substitute from forcing the live vector onto the heap.
		testVector := v
		return c.r.send(c.fd, testVector[:count])
	}
	if count == 1 {
		return sock.Write(c.fd, v[0])
	}
	return sock.Writev(c.fd, v[:count])
}

// Reserve the suffix before modifying the live queue. On failure the old
// queue remains intact and the caller closes the connection.
func (c *TCPConn) appendLocked(p []byte) error {
	var first, last *segment
	need := len(p)
	if c.tail != nil {
		need -= len(c.tail.buf) - c.tail.end
	}
	for need > 0 {
		s, err := c.r.pool.acquire(need)
		if err != nil {
			c.release(first)
			return err
		}
		if first == nil {
			first = s
		} else {
			last.next = s
		}
		last = s
		need -= len(s.buf)
	}
	start := c.tail
	if start != nil {
		start.next = first
	} else {
		c.head = first
		start = first
	}
	if last != nil {
		c.tail = last
	}
	c.pending += len(p)
	c.r.pool.global.stats.queued.Add(int64(len(p)))
	for s := start; len(p) > 0; s = s.next {
		n := copy(s.buf[s.end:], p)
		s.end += n
		p = p[n:]
	}
	return nil
}

func (c *TCPConn) consume(n int) {
	c.pending -= n
	c.r.pool.global.stats.queued.Add(-int64(n))
	for n > 0 {
		s := c.head
		if left := s.end - s.start; n < left {
			s.start += n
			break
		} else {
			n -= left
		}
		c.head = s.next
		c.r.pool.release(s)
	}
	if c.head == nil {
		c.tail = nil
	}
}
func (c *TCPConn) release(s *segment) {
	for s != nil {
		next := s.next
		c.r.pool.release(s)
		s = next
	}
}
func (c *TCPConn) discard() {
	c.r.pool.global.stats.queued.Add(-int64(c.pending))
	c.release(c.head)
	c.head, c.tail, c.pending = nil, nil, 0
}

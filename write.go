package ddio

import (
	"errors"
	"io"
	"math"
	"syscall"

	sock "github.com/nyan233/ddio/internal/socket"
)

const (
	writeAttempts = 4
	maxVectors    = 16
	flushBudget   = 256 << 10
)

// Write accepts p in FIFO order. Only bytes from p count toward the result.
// The caller may reuse p immediately, even when the socket is backlogged.
func (c *streamConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.unlockAndNotify()
	return c.writeLocked(buffers{part: p}, len(p))
}

// buffers walks a vector without changing the caller's slice headers.
type buffers struct {
	part []byte
	rest [][]byte
}

func (b *buffers) advance(n int) {
	for n >= len(b.part) {
		n -= len(b.part)
		if len(b.rest) == 0 {
			b.part = nil
			return
		}
		b.part, b.rest = b.rest[0], b.rest[1:]
	}
	b.part = b.part[n:]
}

// SendMsg gathers nonempty parts directly into a vectored socket write.
// Only the unsent suffix is copied into the connection's queue.
func (c *streamConn) SendMsg(parts ...[]byte) (int, error) {
	total := 0
	for _, p := range parts {
		if len(p) > math.MaxInt-total {
			return 0, syscall.EINVAL
		}
		total += len(p)
	}
	b := buffers{rest: parts}
	b.advance(0)
	c.mu.Lock()
	defer c.unlockAndNotify()
	return c.writeLocked(b, total)
}

func (c *streamConn) writeLocked(b buffers, total int) (int, error) {
	if c.isClosing() {
		return 0, ErrConnClosed
	}
	if total == 0 {
		return 0, nil
	}
	hadData := c.pending > 0
	var sent int
	var err error
	if !c.inFlight {
		sent, err = c.sendLocked(&b, 0)
	}
	if err == nil && total-sent >= c.r.e.cfg.MaxWriteBufferSize-c.pending {
		err = ErrWriteBufferFull
	}
	if err == nil && sent < total {
		err = c.appendLocked(b, total-sent)
	}
	return c.finishWrite(hadData, total, sent, err)
}

func (c *streamConn) finishWrite(hadData bool, total, sent int, err error) (int, error) {
	if err != nil {
		c.failLocked(err)
		return sent, err
	}
	if sent == total {
		c.r.direct.Add(1)
	} else {
		c.r.buffered.Add(1)
	}
	if hadData != (c.pending > 0) {
		c.requestSyncLocked()
	}
	return total, nil
}

func (c *streamConn) flush() {
	c.mu.Lock()
	defer c.unlockAndNotify()
	if c.isClosing() || c.pending == 0 {
		return
	}
	if _, err := c.sendLocked(&buffers{}, flushBudget); err != nil {
		c.failLocked(err)
		return
	}
	if c.pending == 0 {
		c.requestSyncLocked()
	}
}

// Flushes and transfer segments use a positive budget. Both old and new
// bytes share the same four attempts. Never skip an unsent prefix.
func (c *streamConn) sendLocked(b *buffers, budget int) (int, error) {
	sent := 0
	limited := budget > 0
	for i := 0; i < writeAttempts && (c.pending > 0 || len(b.part) != 0); i++ {
		if limited && budget == 0 {
			break
		}
		var n int
		var err error
		if s := c.head; s != nil && s.source != nil {
			size := s.end - s.start
			if budget > 0 && size > budget {
				size = budget
			}
			n, err = s.source.send(c.fd, s.start, size)
			if err == nil && n == 0 {
				return sent, io.ErrUnexpectedEOF
			}
		} else if c.head == nil && len(b.rest) == 0 && c.r.send == nil {
			n, err = sock.Write(c.fd, b.part)
		} else {
			n, err = c.vectorWrite(*b, budget)
		}
		if n > 0 {
			used := n
			if used > c.pending {
				used = c.pending
			}
			if used > 0 {
				c.consume(used)
			}
			if n > used {
				b.advance(n - used)
				sent += n - used
			}
			if budget > 0 {
				budget -= n
			}
		}
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if sock.WouldBlock(err) {
				break
			}
			return sent, err
		}
		if n <= 0 {
			return sent, io.ErrNoProgress
		}
	}
	return sent, nil
}

func (c *streamConn) vectorWrite(data buffers, budget int) (int, error) {
	var v [maxVectors][]byte
	count := 0
	s := c.head
	for ; s != nil && s.source == nil && count < len(v); s = s.next {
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
	// A file or pipe splits the vector. Never gather later bytes across it.
	message := s == nil && len(data.rest) != 0
	for s == nil && len(data.part) != 0 && count < len(v) {
		v[count] = data.part
		count++
		data.advance(len(data.part))
	}
	if c.r.send != nil {
		// Keep the syscall substitute from forcing the live vector onto the heap.
		testVector := v
		return c.r.send(c.fd, testVector[:count])
	}
	if count == 1 {
		return sock.Write(c.fd, v[0])
	}
	if message {
		return sock.SendMsg(c.fd, v[:count])
	}
	return sock.Writev(c.fd, v[:count])
}

// Reserve the suffix before modifying the live queue. On failure the old
// queue remains intact and the caller closes the connection.
func (c *streamConn) appendLocked(data buffers, size int) error {
	var first, last *segment
	need := size
	if c.tail != nil && c.tail.source == nil {
		need -= len(c.tail.buf) - c.tail.end
	}
	for need > 0 {
		// Reserve room for further appends. The pool can return a shorter
		// run when the available blocks are fragmented.
		want := need
		if want < c.r.e.cfg.MinWriteBufferSize {
			want = c.r.e.cfg.MinWriteBufferSize
		}
		s, err := c.r.pool.acquire(want)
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
		if start.source != nil {
			start = first
		}
	} else {
		c.head = first
		start = first
	}
	if last != nil {
		c.tail = last
	}
	c.pending += size
	c.r.pool.global.stats.queued.Add(int64(size))
	for s := start; len(data.part) != 0; {
		n := copy(s.buf[s.end:], data.part)
		s.end += n
		data.advance(n)
		if s.end == len(s.buf) {
			s = s.next
		}
	}
	return nil
}

func (c *streamConn) consume(n int) {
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
		c.releaseSegment(s)
	}
	if c.head == nil {
		c.tail = nil
	}
}
func (c *streamConn) release(s *segment) {
	for s != nil {
		next := s.next
		c.releaseSegment(s)
		s = next
	}
}
func (c *streamConn) releaseSegment(s *segment) {
	if s.source != nil {
		s.source.close()
	} else {
		c.r.pool.release(s)
	}
}

func (c *streamConn) discard() {
	c.r.pool.global.stats.queued.Add(-int64(c.pending))
	c.release(c.head)
	c.head, c.tail, c.pending = nil, nil, 0
}

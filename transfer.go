package ddio

import (
	"io"
	"math"
	"net"
	"os"
	"sync"
	"syscall"

	sock "github.com/nyan233/ddio/internal/socket"
)

// A transferSource supplies one FIFO segment. retain pins any borrowed
// descriptor only if the prewrite leaves a suffix. close also runs on discard.
type transferSource interface {
	send(dst, consumed, size int) (int, error)
	retain() error
	close()
}

// writeSegmentLocked takes ownership of an already populated segment. Old
// segments may consume the entire prewrite budget, including on a new call.
func (c *streamConn) writeSegmentLocked(s *segment) (int, error) {
	size := s.end
	prev := c.tail
	if size > math.MaxInt-c.pending {
		c.releaseSegment(s)
		c.failLocked(ErrWriteBufferFull)
		return 0, ErrWriteBufferFull
	}
	if prev == nil {
		c.head = s
	} else {
		prev.next = s
	}
	c.tail = s
	c.pending += size
	c.r.pool.global.stats.queued.Add(int64(size))
	var err error
	if !c.inFlight {
		_, err = c.sendLocked(&buffers{}, flushBudget)
	}
	sent := size - c.pending
	if sent < 0 {
		sent = 0
	}
	if err == nil && c.pending >= c.r.e.cfg.MaxWriteBufferSize {
		err = ErrWriteBufferFull
	}
	if sent < size {
		if err == nil && s.source != nil {
			err = s.source.retain()
		}
		if err != nil {
			// Roll back the rejected suffix. If older bytes remain, prev is
			// still their tail. Otherwise it may already have been recycled.
			if c.head == s {
				c.head, c.tail = nil, nil
			} else {
				prev.next = nil
				c.tail = prev
			}
			c.pending -= size - sent
			c.r.pool.global.stats.queued.Add(-int64(size - sent))
			c.releaseSegment(s)
		}
	}
	return c.finishWrite(prev != nil, size, sent, err)
}

const relaySize = 64 << 10

// Keep the public connection for io.Copy. A source implementing WriterTo
// can inspect its destination and must see the same object as the caller.
func copyFrom(dst streamSocket, src io.Reader) (int64, error) {
	c := dst.stream()
	if c.isClosing() {
		return 0, ErrConnClosed
	}
	reader := src
	limit := int64(math.MaxInt64)
	lr, limited := src.(*io.LimitedReader)
	if limited {
		if lr == nil {
			return 0, syscall.EINVAL
		}
		if lr.N <= 0 {
			return 0, nil
		}
		reader, limit = lr.R, lr.N
	}
	var n int64
	var err error
	switch r := reader.(type) {
	case nil:
		return 0, syscall.EINVAL
	case net.Conn:
		stream, checkErr := streamForCopy(r)
		if checkErr != nil {
			return 0, checkErr
		}
		if stream != nil {
			n, err = c.copyConn(stream, limit)
			break
		}
		if limit > relaySize {
			limit = relaySize
		}
		n, err = c.copyFromNet(r, int(limit))
	case *os.File:
		if r == nil {
			return 0, syscall.EINVAL
		}
		info, statErr := r.Stat()
		if statErr != nil {
			return 0, statErr
		}
		// Pipes and virtual files can yield data despite reporting size 0.
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return io.Copy(dst, src)
		}
		n, err = c.copyFile(r, info.Size(), limit)
	default:
		// Never hold the connection lock across arbitrary Reader/WriterTo code.
		return io.Copy(dst, src)
	}
	if limited {
		lr.N -= n
	}
	return n, err
}

func (c *streamConn) copyFile(file *os.File, size, limit int64) (int64, error) {
	offset, err := file.Seek(0, io.SeekCurrent)
	if err != nil || offset >= size {
		return 0, err
	}
	count := size - offset
	if count > limit {
		count = limit
	}
	if count > math.MaxInt {
		return 0, syscall.EINVAL
	}
	c.mu.Lock()
	defer c.unlockAndNotify()
	if c.isClosing() {
		return 0, ErrConnClosed
	}
	n, err := c.sendFileLocked(file, offset, int(count))
	if n > 0 {
		// Queued ranges use explicit offsets, independent of this cursor.
		if _, seekErr := file.Seek(offset+int64(n), io.SeekStart); err == nil {
			err = seekErr
		}
	}
	return int64(n), err
}

// CopyTo consumes one bounded read so a busy source cannot monopolize its
// reactor. Both directions of a ddio relay share the same queue and locks.
func (c *streamConn) CopyTo(dst io.Writer) (int64, error) {
	switch w := dst.(type) {
	case nil:
		return 0, syscall.EINVAL
	case net.Conn:
		stream, err := streamForCopy(w)
		if err != nil {
			return 0, err
		}
		if stream != nil {
			return stream.copyConn(c, relaySize)
		}
		return c.copyToNet(w)
	case *os.File:
		if w == nil {
			return 0, syscall.EINVAL
		}
		return c.copyToFile(w)
	}
	return c.copyToWriter(dst)
}

// A writer can reenter ddio or close the connection. Keep the scratch space
// independent of engine shutdown and invoke Write outside the socket lock.
var relayBuffers = sync.Pool{New: func() any { return new([relaySize]byte) }}

// A foreign connection owns its deadlines and may wait for input. Never
// retain a ddio lock or an engine mapping across that wait.
func (c *streamConn) copyFromNetBuffered(src net.Conn, size int) (int64, error) {
	buf := relayBuffers.Get().(*[relaySize]byte)
	defer relayBuffers.Put(buf)
	n, readErr := src.Read(buf[:size:size])
	if n < 0 || n > size || (n == 0 && readErr == nil) {
		return 0, io.ErrNoProgress
	}
	if n > 0 {
		if _, err := c.Write(buf[:n]); err != nil {
			return int64(n), err
		}
	}
	return int64(n), readErr
}

func (c *streamConn) copyToWriter(dst io.Writer) (int64, error) {
	buf := relayBuffers.Get().(*[relaySize]byte)
	defer relayBuffers.Put(buf)
	n, readErr := c.Read(buf[:])
	if n == 0 {
		return 0, readErr
	}
	written, err := dst.Write(buf[:n:n])
	if written < 0 || written > n {
		return 0, io.ErrShortWrite
	}
	if err == nil {
		if written != n {
			err = io.ErrShortWrite
		} else {
			err = readErr
		}
	}
	return int64(written), err
}

// A nil stream without an error selects the external net.Conn path. Match
// exact types so wrappers can still override Read and Write.
func streamForCopy(v net.Conn) (*streamConn, error) {
	switch c := v.(type) {
	case *TCPConn:
		if c != nil {
			return c.stream(), nil
		}
	case *UnixSocketConn:
		if c != nil {
			return c.stream(), nil
		}
	case *UDPConn:
		return nil, syscall.EOPNOTSUPP
	default:
		return nil, nil
	}
	return nil, syscall.EINVAL
}

func (c *streamConn) copyConn(s *streamConn, count int64) (int64, error) {
	if s == nil || s == c {
		return 0, syscall.EINVAL
	}
	// A reverse relay may be running on another reactor. Descriptors are
	// immutable, and equal descriptors imply that one has already closed.
	first, second := s, c
	if first.fd == second.fd {
		return 0, ErrConnClosed
	}
	if first.fd > second.fd {
		first, second = second, first
	}
	first.mu.Lock()
	second.mu.Lock()
	defer func() {
		notifySecond := second.unlockForSync()
		first.unlockAndNotify()
		if notifySecond {
			second.r.enqueue(connCommand{update: second.base()})
		}
	}()
	if s.isClosing() || c.isClosing() {
		return 0, ErrConnClosed
	}
	if count > relaySize {
		count = relaySize
	}
	n, err := c.spliceLocked(s, int(count))
	return int64(n), err
}

// Read straight into a queue segment so a short write needs no second copy.
func (c *streamConn) spliceBufferedLocked(src *streamConn, size int) (int, error) {
	s, err := c.r.pool.acquire(size)
	if err != nil {
		c.failLocked(err)
		return 0, err
	}
	if size > len(s.buf) {
		size = len(s.buf)
	}
	n, err := src.readResultLocked(sock.Read(src.fd, s.buf[:size]))
	if n == 0 {
		c.r.pool.release(s)
		return 0, err
	}
	s.end = n
	if _, writeErr := c.writeSegmentLocked(s); writeErr != nil {
		return n, writeErr
	}
	return n, err
}

//go:build !linux && !darwin && !freebsd && !dragonfly

package ddio

import "os"

// A completion backend can hold a file range in the queue and submit it
// asynchronously when it reaches the head. Other backends use pool runs.
type fileTransmitter interface {
	openRange(file *os.File, offset int64) transferSource
}

func (c *streamConn) sendFileLocked(file *os.File, offset int64, count int) (int, error) {
	if p, ok := c.r.p.(fileTransmitter); ok {
		if source := p.openRange(file, offset); source != nil {
			return c.writeSegmentLocked(&segment{end: count, source: source})
		}
	}
	sent := 0
	for sent < count {
		size := count - sent
		s, err := c.r.pool.acquire(size)
		if err != nil {
			c.failLocked(err)
			return sent, err
		}
		if size > len(s.buf) {
			size = len(s.buf)
		}
		if _, err := file.ReadAt(s.buf[:size], offset+int64(sent)); err != nil {
			c.r.pool.release(s)
			return sent, err
		}
		s.end = size
		n, err := c.writeSegmentLocked(s)
		sent += n
		if err != nil {
			return sent, err
		}
	}
	return sent, nil
}

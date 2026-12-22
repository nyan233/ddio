package ddio

import (
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// One lazy pipe per reactor. The lease extends through a
// partial write, until the FIFO drains or the connection is discarded.
type splicePipe struct {
	busy   atomic.Bool
	open   bool
	fds    [2]int
	node   segment
	unread int
}

func (p *splicePipe) shutdown() {
	if p.open {
		unix.Close(p.fds[0])
		unix.Close(p.fds[1])
		p.open = false
	}
}

func (p *splicePipe) retain() error { return nil } // already leased

func (p *splicePipe) close() {
	// Never forward bytes left by a discarded connection to the next user.
	if p.unread != 0 {
		p.shutdown()
		p.unread = 0
	}
	p.node = segment{}
	p.busy.Store(false)
}

func (p *splicePipe) send(dst, _ int, size int) (int, error) {
	n, err := unix.Splice(p.fds[0], nil, dst, nil, size, unix.SPLICE_F_NONBLOCK)
	if n > 0 {
		p.unread -= int(n)
	}
	return int(n), err
}

func spliceUnsupported(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP)
}

// readFD returns false only before consuming anything. A positive read
// transfers the lease to the caller, who must drain or discard the pipe.
func (p *splicePipe) readFD(fd, size int) (int, error, bool) {
	if !p.busy.CompareAndSwap(false, true) {
		return 0, nil, false
	}
	if !p.open {
		if err := unix.Pipe2(p.fds[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
			p.close()
			return 0, nil, false
		}
		p.open = true
	}
	n, err := unix.Splice(fd, nil, p.fds[1], nil, size, unix.SPLICE_F_NONBLOCK)
	for errors.Is(err, unix.EINTR) {
		n, err = unix.Splice(fd, nil, p.fds[1], nil, size, unix.SPLICE_F_NONBLOCK)
	}
	if n <= 0 {
		p.close()
		if spliceUnsupported(err) {
			return 0, nil, false
		}
		if err == nil {
			err = io.EOF
		}
		return 0, err, true
	}
	p.unread = int(n)
	return int(n), nil, true
}

func (p *splicePipe) readLocked(src *streamConn, size int) (int, error, bool) {
	n, err, handled := p.readFD(src.fd, size)
	if err != nil {
		_, err = src.readResultLocked(n, err)
	}
	return n, err, handled
}

func (c *streamConn) spliceLocked(src *streamConn, size int) (int, error) {
	if c.pending != 0 {
		return c.spliceBufferedLocked(src, size)
	}
	p := &c.r.pipe
	n, err, handled := p.readLocked(src, size)
	if !handled {
		return c.spliceBufferedLocked(src, size)
	}
	if err != nil {
		return 0, err
	}
	return n, p.enqueueLocked(c)
}

func (p *splicePipe) enqueueLocked(dst *streamConn) error {
	p.node = segment{end: p.unread, source: p}
	_, err := dst.writeSegmentLocked(&p.node)
	return err
}

// Only bypass Read/Write for known plain streams. A wrapper can promote
// SyscallConn while implementing its own framing or buffering.
func rawStream(conn net.Conn) (syscall.RawConn, error) {
	switch s := conn.(type) {
	case *net.TCPConn:
		if s == nil {
			return nil, syscall.EINVAL
		}
		return s.SyscallConn()
	case *net.UnixConn:
		if s == nil {
			return nil, syscall.EINVAL
		}
		if addr := s.LocalAddr(); addr != nil && addr.Network() == "unix" {
			return s.SyscallConn()
		}
	}
	return nil, nil
}

func (c *streamConn) copyFromNet(src net.Conn, size int) (int64, error) {
	raw, err := rawStream(src)
	if err != nil {
		return 0, err
	}
	if raw == nil {
		return c.copyFromNetBuffered(src, size)
	}
	var n int
	var handled bool
	// RawConn owns the read lock and waits for readiness with the caller's
	// deadline. Do not hold the ddio lock or a pipe during that wait.
	if pollErr := raw.Read(func(fd uintptr) bool {
		c.mu.Lock()
		defer c.unlockAndNotify()
		if c.isClosing() {
			handled, err = true, ErrConnClosed
			return true
		}
		if c.pending != 0 {
			handled = false
			return true
		}
		p := &c.r.pipe
		n, err, handled = p.readFD(int(fd), size)
		if n > 0 {
			err = p.enqueueLocked(c)
			return true
		}
		return !errors.Is(err, unix.EAGAIN)
	}); pollErr != nil {
		return 0, pollErr
	}
	if !handled {
		return c.copyFromNetBuffered(src, size)
	}
	return int64(n), err
}

// spliceOutput sends a single read to a destination outside ddio. The
// buffer is used only when splice cannot finish in the first callback.
type spliceOutput struct {
	written int
	buf     *[relaySize]byte
	pending []byte
}

func (out *spliceOutput) release() {
	if out.buf != nil {
		relayBuffers.Put(out.buf)
	}
}

// start pins the ddio socket only during nonblocking socket operations.
// No pipe or connection lock may cross a wait on a foreign socket.
func (out *spliceOutput) start(c *streamConn, fd int) (bool, error) {
	c.mu.Lock()
	defer c.unlockAndNotify()
	if c.isClosing() {
		return true, ErrConnClosed
	}
	p := &c.r.pipe
	_, err, handled := p.readLocked(c, relaySize)
	if !handled || err != nil {
		return handled, err
	}
	defer p.close()
	for p.unread > 0 {
		n, err := p.send(fd, 0, p.unread)
		if spliceUnsupported(err) || errors.Is(err, unix.EAGAIN) {
			// The suffix is already in the pipe. Save it before releasing
			// the pipe, without reading the source a second time.
			out.buf = relayBuffers.Get().(*[relaySize]byte)
			out.pending = out.buf[:p.unread]
			return true, p.readRemainder(out.pending)
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return true, err
		}
		if n == 0 {
			return true, io.ErrNoProgress
		}
		out.written += n
	}
	return true, nil
}

func (p *splicePipe) readRemainder(b []byte) error {
	for len(b) > 0 {
		n, err := unix.Read(p.fds[0], b)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
		p.unread -= n
		b = b[n:]
	}
	return nil
}

func (out *spliceOutput) flush(fd int) error {
	for len(out.pending) > 0 {
		n, err := unix.Write(fd, out.pending)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		out.written += n
		out.pending = out.pending[n:]
	}
	return nil
}

func (c *streamConn) copyToNet(dst net.Conn) (int64, error) {
	raw, err := rawStream(dst)
	if err != nil {
		return 0, err
	}
	if raw == nil {
		return c.copyToWriter(dst)
	}
	var out spliceOutput
	defer out.release()
	var handled bool
	if pollErr := raw.Write(func(fd uintptr) bool {
		if out.pending == nil {
			handled, err = out.start(c, int(fd))
			if !handled || err != nil {
				// EAGAIN on the source belongs to the next OnRead.
				return true
			}
		}
		err = out.flush(int(fd))
		return !errors.Is(err, unix.EAGAIN)
	}); pollErr != nil {
		return int64(out.written), pollErr
	}
	if !handled {
		return c.copyToWriter(dst)
	}
	return int64(out.written), err
}

func (c *streamConn) copyToFile(file *os.File) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return c.copyToWriter(file)
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var out spliceOutput
	defer out.release()
	var handled bool
	if controlErr := raw.Control(func(fd uintptr) {
		handled, err = out.start(c, int(fd))
		if handled && err == nil {
			err = out.flush(int(fd))
		}
	}); controlErr != nil {
		return int64(out.written), controlErr
	}
	if !handled {
		return c.copyToWriter(file)
	}
	return int64(out.written), err
}

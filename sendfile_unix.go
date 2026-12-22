//go:build linux || darwin || freebsd || dragonfly

package ddio

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

type fileRange struct {
	node     segment
	fd       int
	offset   int64
	owned    bool
	buffered bool
}

func (c *streamConn) sendFileLocked(file *os.File, offset int64, count int) (int, error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	// Control pins the original descriptor during the prewrite. Direct
	// sends avoid a dup/close pair, even if other goroutines close file.
	var n int
	var sendErr error
	if err := raw.Control(func(original uintptr) {
		f := &fileRange{fd: int(original), offset: offset}
		f.node = segment{end: count, source: f}
		n, sendErr = c.writeSegmentLocked(&f.node)
	}); err != nil {
		return 0, err
	}
	return n, sendErr
}

func (f *fileRange) retain() error {
	fd, err := unix.FcntlInt(uintptr(f.fd), unix.F_DUPFD_CLOEXEC, 0)
	if err == nil {
		f.fd, f.owned = fd, true
	}
	return err
}

func (f *fileRange) close() {
	if f.owned {
		unix.Close(f.fd)
	}
}

func (f *fileRange) send(dst, consumed, size int) (int, error) {
	if size > flushBudget {
		size = flushBudget
	}
	// Linux advances the offset argument. BSD can return progress together
	// with EAGAIN. The FIFO's consumed count is authoritative on both.
	pos := f.offset + int64(consumed)
	if !f.buffered {
		n, err := unix.Sendfile(dst, f.fd, &pos, size)
		if !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) &&
			!errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.ENOTSUP) {
			return n, err
		}
		// Some filesystems and socket families reject sendfile.
		f.buffered = true
	}
	return copyFileChunk(dst, f.fd, f.offset+int64(consumed), size)
}

func copyFileChunk(dst, src int, pos int64, size int) (int, error) {
	var buf [32 << 10]byte
	if size > len(buf) {
		size = len(buf)
	}
	n, err := unix.Pread(src, buf[:size], pos)
	if err != nil || n == 0 {
		return n, err
	}
	return unix.Write(dst, buf[:n])
}

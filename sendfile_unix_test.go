//go:build linux || darwin || freebsd || dragonfly

package ddio

import (
	"errors"
	"io"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCopyFromQueuedRange(t *testing.T) {
	c, k, e := scriptedConn(t, 1024)
	f := openTestFile(t)
	k.steps = []int{-1, -1, -1}
	if _, err := c.Write([]byte("old")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(100, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if n, err := c.CopyFrom(io.LimitReader(f, 500)); n != 500 || err != nil {
		t.Fatal(n, err)
	}
	queued := c.tail.source.(*fileRange)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	c.r.send = func(fd int, vec [][]byte) (int, error) {
		if len(vec) != 1 || string(vec[0]) != "old" {
			t.Fatal("gather crossed a queued file", vec)
		}
		return k.send(fd, vec)
	}
	if _, err := c.SendMsg([]byte("after"), []byte("file")); err != nil {
		t.Fatal(err)
	}
	if stats := e.Stats(); stats.QueuedBytes != 512 || stats.InUseBytes != 2*blockSize {
		t.Fatal(stats)
	}
	if _, err := unix.FcntlInt(uintptr(queued.fd), unix.F_GETFD, 0); err != nil {
		t.Fatal("queued descriptor closed too early", err)
	}
	c.discard()
	if _, err := unix.FcntlInt(uintptr(queued.fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatal("queued descriptor leaked", err)
	}
	if stats := e.Stats(); stats.QueuedBytes != 0 || stats.InUseBytes != 0 {
		t.Fatal(stats)
	}
}

func TestCopyFromFailedPrewrite(t *testing.T) {
	c, _, e := scriptedConn(t, 512)
	c.fd = -1
	if n, err := c.CopyFrom(io.LimitReader(openTestFile(t), 10)); n != 0 || !errors.Is(err, unix.EBADF) {
		t.Fatal(n, err)
	}
	if !c.isClosing() || e.Stats().QueuedBytes != 0 {
		t.Fatal(e.Stats())
	}
}

func TestCopyFromFileLimit(t *testing.T) {
	c, k, e := scriptedConn(t, 512)
	k.steps = []int{-1, -1}
	if _, err := c.Write([]byte("old")); err != nil {
		t.Fatal(err)
	}
	if n, err := c.CopyFrom(io.LimitReader(openTestFile(t), 509)); n != 0 || !errors.Is(err, ErrWriteBufferFull) {
		t.Fatal(n, err)
	}
	if !c.isClosing() || e.Stats().QueuedBytes != 3 {
		t.Fatal("retained rejected range", e.Stats())
	}
}

package ddio

import (
	"errors"
	"io"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCopyToFile(t *testing.T) {
	in := splicePair(t)
	c, _, e := scriptedConn(t, 1024)
	c.fd = in[0]
	t.Cleanup(c.r.pipe.shutdown)
	fd, err := unix.MemfdCreate("ddio-copy", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "ddio-copy")
	defer f.Close()
	if _, err := f.WriteString("head"); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Write(in[1], []byte("body")); err != nil {
		t.Fatal(err)
	}
	if n, err := c.CopyTo(f); n != 4 || err != nil {
		t.Fatal(n, err)
	}
	if !c.r.pipe.open || c.r.pipe.busy.Load() || e.Stats().MappedBytes != 0 {
		t.Fatal("expected a drained splice pipe")
	}
	if pos, err := f.Seek(0, io.SeekCurrent); pos != 8 || err != nil {
		t.Fatal(pos, err)
	}
	// Linux rejects splice to an append-only file. A fallback must deliver
	// exactly the bytes already consumed from the stream.
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETFL, unix.O_APPEND); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Write(in[1], []byte("tail")); err != nil {
		t.Fatal(err)
	}
	if n, err := c.CopyTo(f); n != 4 || err != nil {
		t.Fatal(n, err)
	}
	var got [12]byte
	if _, err := f.ReadAt(got[:], 0); err != nil || string(got[:]) != "headbodytail" {
		t.Fatal(string(got[:]), err)
	}
}

func splicePair(t *testing.T) [2]int {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		unix.Close(pair[0])
		unix.Close(pair[1])
	})
	return pair
}

func fillSocket(t *testing.T, fd int) int {
	t.Helper()
	var block [4096]byte
	total := 0
	for {
		n, err := unix.Write(fd, block[:])
		if errors.Is(err, unix.EAGAIN) {
			return total
		}
		if err != nil || n <= 0 {
			t.Fatal(n, err)
		}
		total += n
	}
}

func TestSplicePipeBacklog(t *testing.T) {
	in, out := splicePair(t), splicePair(t)
	dst, _, e := scriptedConn(t, 1024)
	dst.r.send = nil
	dst.fd = out[0]
	p := &dst.r.pipe
	t.Cleanup(p.shutdown)
	src := &TCPConn{r: dst.r, dirty: true}
	src.fd = in[0]
	filled := fillSocket(t, dst.fd)
	if _, err := unix.Write(in[1], []byte("firstsecond")); err != nil {
		t.Fatal(err)
	}
	if n, err := dst.CopyFrom(io.LimitReader(src, 5)); n != 5 || err != nil || !p.busy.Load() ||
		p.unread != 5 || e.Stats().MappedBytes != 0 || e.Stats().QueuedBytes != 5 {
		t.Fatal(n, err, p.unread, e.Stats())
	}
	if _, err := dst.SendMsg([]byte("-"), []byte("-")); err != nil {
		t.Fatal(err)
	}
	if n, err := src.CopyTo(dst); n != 6 || err != nil || e.Stats().InUseBytes == 0 {
		t.Fatal(n, err, e.Stats())
	}
	buf := make([]byte, filled)
	for filled > 0 {
		n, err := unix.Read(out[1], buf[:filled])
		if err != nil || n <= 0 {
			t.Fatal(n, err)
		}
		filled -= n
	}
	dst.flush()
	if n, err := unix.Read(out[1], buf); err != nil || n != 13 || string(buf[:n]) != "first--second" {
		t.Fatal(n, err)
	}
	if p.busy.Load() || !p.open || e.Stats().QueuedBytes != 0 || e.Stats().InUseBytes != 0 {
		t.Fatal("drain did not release the pipe and buffers", e.Stats())
	}

	// Discarding a full pipe must close it before the next relay.
	fillSocket(t, dst.fd)
	if _, err := unix.Write(in[1], []byte("drop")); err != nil {
		t.Fatal(err)
	}
	if n, err := src.CopyTo(dst); n != 4 || err != nil || p.unread != 4 {
		t.Fatal(n, err, p.unread)
	}
	dst.discard()
	if p.busy.Load() || p.open || e.Stats().QueuedBytes != 0 {
		t.Fatal("discard retained data", e.Stats())
	}
}

func TestSpliceDestinationLimit(t *testing.T) {
	in, out := splicePair(t), splicePair(t)
	dst, _, e := scriptedConn(t, 4)
	dst.fd = out[0]
	src := &TCPConn{r: dst.r, dirty: true}
	src.fd = in[0]
	t.Cleanup(dst.r.pipe.shutdown)
	fillSocket(t, dst.fd)
	if _, err := unix.Write(in[1], []byte("lost!")); err != nil {
		t.Fatal(err)
	}
	if n, err := dst.CopyFrom(io.LimitReader(src, 4)); n != 4 || !errors.Is(err, ErrWriteBufferFull) {
		t.Fatal(n, err)
	}
	if !dst.isClosing() || src.isClosing() || dst.r.pipe.busy.Load() || e.Stats().QueuedBytes != 0 {
		t.Fatal(e.Stats())
	}
	var b [1]byte
	if n, err := src.Read(b[:]); n != 1 || err != nil || b[0] != '!' {
		t.Fatal(n, err, b)
	}
}

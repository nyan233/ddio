package ddio

import (
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCopyNetSocket(t *testing.T) {
	for _, network := range []string{"tcp", "unix"} {
		t.Run(network, func(t *testing.T) {
			var other, peer net.Conn
			if network == "tcp" {
				other, peer = externalPair(t, "tcp")
			} else {
				other, peer = externalUnixPair(t)
			}
			pair := splicePair(t)
			c, _, e := scriptedConn(t, 1024)
			c.fd, c.r.send = pair[0], nil
			t.Cleanup(c.r.pipe.shutdown)
			if _, err := peer.Write([]byte("ab")); err != nil {
				t.Fatal(err)
			}
			if n, err := c.CopyFrom(io.LimitReader(other, 1)); n != 1 || err != nil {
				t.Fatal(n, err)
			}
			var b [1]byte
			if n, err := unix.Read(pair[1], b[:]); n != 1 || err != nil || b[0] != 'a' {
				t.Fatal(n, err, b)
			}
			if _, err := io.ReadFull(other, b[:]); err != nil || b[0] != 'b' {
				t.Fatal(err, b)
			}
			if !c.r.pipe.open || c.r.pipe.busy.Load() || e.Stats().MappedBytes != 0 {
				t.Fatal("CopyFrom did not drain a splice pipe")
			}
			if _, err := unix.Write(pair[1], []byte("x")); err != nil {
				t.Fatal(err)
			}
			if err := other.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			if n, err := c.CopyTo(other); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal(n, err)
			}
			if err := other.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if n, err := c.CopyTo(other); n != 1 || err != nil {
				t.Fatal(n, err)
			}
			if _, err := io.ReadFull(peer, b[:]); err != nil || b[0] != 'x' {
				t.Fatal(err, b)
			}
			if n, err := c.CopyTo(other); n != 0 || !errors.Is(err, unix.EAGAIN) {
				t.Fatal(n, err)
			}
		})
	}
}

func externalUnixPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	var conns [2]net.Conn
	for i, fd := range pair {
		f := os.NewFile(uintptr(fd), "ddio-socket")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conns[i] = c
	}
	return conns[0], conns[1]
}

func TestCopyToSlowNetConn(t *testing.T) {
	dst, peer := externalUnixPair(t)
	raw, err := dst.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var filled int
	if err := raw.Control(func(fd uintptr) { filled = fillSocket(t, int(fd)) }); err != nil {
		t.Fatal(err)
	}
	in := splicePair(t)
	c, _, _ := scriptedConn(t, 1024)
	c.fd = in[0]
	t.Cleanup(c.r.pipe.shutdown)
	if _, err := unix.Write(in[1], []byte("payload")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		n, err := c.CopyTo(dst)
		if n != 7 && err == nil {
			err = io.ErrShortWrite
		}
		done <- err
	}()
	// Wait for the source read while keeping the receiver completely full.
	deadline := time.Now().Add(2 * time.Second)
	for {
		n, err := unix.IoctlGetInt(in[0], unix.TIOCINQ)
		if err != nil || time.Now().After(deadline) {
			t.Fatal("source read stalled", n, err)
		}
		if n == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	c.SetSession("available")
	if c.r.pipe.busy.Load() {
		t.Fatal("external write held the reactor pipe while waiting")
	}
	if _, err := unix.Write(in[1], []byte("next")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(io.Discard, peer, int64(filled)); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
	var got [7]byte
	if _, err := io.ReadFull(peer, got[:]); err != nil || string(got[:]) != "payload" {
		t.Fatal(string(got[:]), err)
	}
	if n, err := c.Read(got[:]); err != nil || n != 4 || string(got[:4]) != "next" {
		t.Fatal(n, string(got[:]), err)
	}
}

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
	src := newTCPConn(in[0])
	src.r, src.update = dst.r, syncQueued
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
	src := newTCPConn(in[0])
	src.r, src.update = dst.r, syncQueued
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

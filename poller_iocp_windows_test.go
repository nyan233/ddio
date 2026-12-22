package ddio

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/windows"
)

func TestIOCPCopyFromFile(t *testing.T) {
	e, c, peer := transferPair(t, IOCP)
	f := openTestFile(t)
	const count = 2*flushBudget + 19
	want := make([]byte, count)
	if _, err := f.ReadAt(want, 17); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(17, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if n, err := c.CopyFrom(io.LimitReader(f, count)); n != count || err != nil {
		t.Fatal(n, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, count)
	if _, err := io.ReadFull(peer, got); err != nil || !bytes.Equal(got, want) {
		t.Fatal("file range mismatch", err)
	}
	if windows.RtlGetVersion().ProductType != 1 && e.Stats().MappedBytes != 0 {
		t.Fatal("expected TransmitFile on Windows Server", e.Stats())
	}
}

func TestIOCPCloseBeforeConnectCompletion(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	family, peer, err := sock.Target(l.Addr().(*net.TCPAddr).AddrPort())
	if err != nil {
		t.Fatal(err)
	}
	p, err := nativePoller()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	fd, err := sock.TCPSocket(family)
	if err != nil {
		t.Fatal(err)
	}
	const id = 42
	if err := p.connect(fd, id, peer); err != nil {
		sock.Close(fd)
		t.Fatal(err)
	}
	// The kernel can finish before CancelIoEx. Either way the OVERLAPPED
	// must remain live until its one completion has been dequeued.
	p.remove(fd)
	sock.Close(fd)
	if n := len(p.(*iocp).pending); n != 1 {
		t.Fatalf("pending after close = %d, want 1", n)
	}
	var events [1]event
	n, err := p.wait(events[:], 3*time.Second)
	if err != nil || n != 1 || events[0].id != id || events[0].read || len(p.(*iocp).pending) != 0 {
		t.Fatalf("completion n=%d event=%+v err=%v", n, events[0], err)
	}
}

func TestWindowsAutoBackend(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    Handler
	}{
		{"OnData", Handler{OnData: func(Conn, []byte) {}}},
		{"OnRead", Handler{OnRead: func(Conn) {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t, EngineConfig{Reactors: 1, Handler: tc.h})
			if got := e.Backend(); got != IOCP {
				t.Fatalf("Auto selected %q, want %q", got, IOCP)
			}
		})
	}
}

// A client may defer the first read until its session is ready. It must
// receive another notification without the peer sending additional bytes.
func TestWindowsDeferredRead(t *testing.T) {
	first := true
	got := make(chan byte, 1)
	e := testEngine(t, EngineConfig{
		MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1,
		Handler: Handler{OnRead: func(c Conn) {
			if first {
				first = false
				return
			}
			var b [1]byte
			if n, err := c.Read(b[:]); n != 1 || err != nil {
				t.Errorf("deferred read: n=%d err=%v", n, err)
			}
			c.Close()
			got <- b[0]
		}},
	})
	if _, err := connect(t, e).Write([]byte{'!'}); err != nil {
		t.Fatal(err)
	}
	if b := receive(t, got); b != '!' {
		t.Fatalf("read %q, want '!'", b)
	}
}

// Finishing the last send and refilling the queue can happen before the
// next reactor pass. The refill must be able to request a new send.
func TestIOCPDrainThenRefill(t *testing.T) {
	c, k, e := scriptedConn(t, 128)
	k.steps = []int{-1}
	if _, err := c.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	c.setWatching(true)
	c.inFlight = true
	p := &iocp{}
	p.completeWrite(c.stream(), len("first"), nil)
	if c.inFlight || c.watching || c.pending != 0 || e.Stats().WriteInterestChanges != 2 {
		t.Fatalf("completion did not disarm write: %+v", e.Stats())
	}
	k.steps = []int{-1}
	if _, err := c.Write([]byte("second")); err != nil {
		t.Fatal(err)
	}
	if c.pending != len("second") || c.watching || c.inFlight {
		t.Fatal("refilled queue cannot start a new send")
	}
}

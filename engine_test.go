package ddio

import (
	"errors"
	"io"
	"net"
	"runtime"
	"testing"
	"time"
)

func TestReactorCountDefaultsToGOMAXPROCS(t *testing.T) {
	const procs = 96
	previous := runtime.GOMAXPROCS(procs)
	defer runtime.GOMAXPROCS(previous)

	for _, tc := range []struct{ configured, want int }{{0, procs}, {3, 3}} {
		cfg := EngineConfig{Reactors: tc.configured, Handler: Handler{OnRead: func(Conn) {}}}
		if err := cfg.defaults(); err != nil {
			t.Fatal(err)
		}
		if cfg.Reactors != tc.want {
			t.Errorf("Reactors = %d resolved to %d, want %d", tc.configured, cfg.Reactors, tc.want)
		}
	}
}

func TestOnDataReadBufferSize(t *testing.T) {
	for _, tc := range []struct{ configured, want int }{{0, 64 << 10}, {16 << 10, 16 << 10}} {
		e := testEngine(t, EngineConfig{
			Reactors:       1,
			ReadBufferSize: tc.configured,
			Handler:        Handler{OnData: func(Conn, []byte) {}},
		})
		if got := len(e.loops[0].readBuf); got != tc.want {
			t.Errorf("ReadBufferSize = %d allocated %d bytes, want %d", tc.configured, got, tc.want)
		}
	}
}

func TestAsyncReply(t *testing.T) {
	opened := make(chan Conn, 2)
	read := make(chan Conn, 1)
	e := testEngine(t, EngineConfig{
		MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1,
		Handler: Handler{
			OnOpen: func(c Conn) { opened <- c },
			OnData: func(c Conn, p []byte) {
				if string(p) == "?" {
					read <- c
				}
			},
		},
	})
	peer := connect(t, e)
	first := receive(t, opened)
	if _, err := peer.Write([]byte("?")); err != nil {
		t.Fatal(err)
	}
	c := receive(t, read)
	// OnOpen on the same reactor proves that the first callback has returned.
	connect(t, e)
	if second := receive(t, opened); second.ID() == first.ID() || first != c {
		t.Fatal("unstable connection identity")
	}
	if n, err := c.Write([]byte("hello")); n != 5 || err != nil {
		t.Fatal(n, err)
	}
	var buf [5]byte
	if _, err := io.ReadFull(peer, buf[:]); err != nil || string(buf[:]) != "hello" {
		t.Fatalf("reply %q: %v", buf, err)
	}
}

func TestFailedStartupRollsBack(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := l.Addr().String()
	l.Close()
	cfg := EngineConfig{Reactors: 1, MultiAddr: []string{a, a}, Handler: Handler{OnRead: func(Conn) {}}}
	if e, err := NewEngine(cfg); err == nil {
		e.Close()
		t.Fatal("duplicate bind succeeded")
	}
	cfg.MultiAddr = cfg.MultiAddr[:1]
	e := testEngine(t, cfg)
	done := make(chan error, 1)
	go func() { done <- e.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("idle reactor did not wake")
	}
}

func TestOverflowClosesOnlySlowPeer(t *testing.T) {
	opened := make(chan Conn, 2)
	closed := make(chan error, 2)
	e := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1, MaxWriteBufferSize: 1024,
		Handler: Handler{OnOpen: func(c Conn) { opened <- c }, OnData: func(c Conn, p []byte) { c.Write(p) }, OnClose: func(c Conn, err error) { closed <- err }}})
	slowPeer(t, e)
	slow := receive(t, opened)
	other := connect(t, e)
	receive(t, opened)
	chunk := make([]byte, 64<<10)
	var n int
	var err error
	for i := 0; i < 128 && err == nil; i++ {
		n, err = slow.Write(chunk)
	}
	if n < 0 || n >= len(chunk) || !errors.Is(err, ErrWriteBufferFull) {
		t.Fatal(n, err)
	}
	if err := receive(t, closed); !errors.Is(err, ErrWriteBufferFull) {
		t.Fatal(err)
	}
	other.Write([]byte("ok"))
	var reply [2]byte
	if _, err := io.ReadFull(other, reply[:]); err != nil || string(reply[:]) != "ok" {
		t.Fatal(err)
	}
	if s := e.Stats(); s.Connections != 1 || s.QueuedBytes != 0 || s.InUseBytes != 0 {
		t.Fatal(s)
	}
}

func TestAddressSnapshots(t *testing.T) {
	opened := make(chan Conn, 1)
	e := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Handler: Handler{
		OnOpen: func(c Conn) { opened <- c }, OnRead: func(Conn) {},
	}})
	peer := connect(t, e)
	c := receive(t, opened)
	c.RemoteAddr().(*net.TCPAddr).Port = 0
	if c.RemoteAddr().String() != peer.LocalAddr().String() || c.LocalAddr().String() != peer.RemoteAddr().String() {
		t.Fatal("address aliasing or direction mismatch")
	}
}

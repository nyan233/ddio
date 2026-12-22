package ddio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func testEngine(t *testing.T, cfg EngineConfig) *Engine {
	t.Helper()
	if cfg.Reactors == 0 {
		cfg.Reactors = 2
	}
	e, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	return e
}

func connect(t *testing.T, e *Engine) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", e.Addrs()[0].String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(10 * time.Second))
	return c
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event")
	}
	var zero T
	return zero
}
func TestReadPrecedenceAndLT(t *testing.T) {
	for _, backend := range []Backend{Auto, Poll} {
		t.Run(fmt.Sprint("backend-", backend), func(t *testing.T) {
			closed := make(chan error, 1)
			h := Handler{
				OnOpen: func(c Conn) { c.SetSession(c.ID()) },
				OnData: func(Conn, []byte) { t.Error("OnData also fired") },
				OnRead: func(c Conn) {
					if c.Session() != c.ID() {
						t.Error("session changed")
					}
					var one [1]byte
					if n, _ := c.Read(one[:]); n == 1 {
						c.Write(one[:])
					}
				},
				OnClose: func(c Conn, err error) {
					if c.Session() != c.ID() || c.LocalAddr() == nil || c.RemoteAddr() == nil {
						t.Error("lost session")
					}
					c.Close()
					closed <- err
				},
			}
			e := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Handler: h, Backend: backend})
			peer := connect(t, e)
			peer.Write([]byte("level"))
			var b [5]byte
			if _, err := io.ReadFull(peer, b[:]); err != nil || string(b[:]) != "level" {
				t.Fatal(string(b[:]), err)
			}
			peer.Close()
			if err := receive(t, closed); !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			if s := e.Stats(); s.MappedBytes != 0 || s.WriteInterestChanges != 0 {
				t.Fatal(s)
			}
			t.Log(e.Backend())
		})
	}
}
func TestDialWithSessionAndMultiAddress(t *testing.T) {
	s := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0", "tcp://127.0.0.1:0?level=2"}, Handler: Handler{
		OnOpen: func(c Conn) { c.Write([]byte("!")) },
		OnData: func(c Conn, b []byte) { c.Write(b) },
	}})
	got := make(chan any, 2)
	client := testEngine(t, EngineConfig{Handler: Handler{OnData: func(c Conn, b []byte) { got <- c.Session() }}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i, a := range s.Addrs() {
		c, err := client.DialWithSession(ctx, a.String(), i)
		if err != nil {
			t.Fatal(err)
		}
		if v := receive(t, got); v != i {
			t.Fatal("early read", v)
		}
		c.Close()
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Dial(ctx, s.Addrs()[0].String()); !errors.Is(err, ErrEngineClosed) {
		t.Fatal(err)
	}
}

// A single large nonblocking send can be accepted in full on Windows.
// Use a small receive window and successive sends without reading instead.
func slowPeer(t *testing.T, e *Engine) net.Conn {
	t.Helper()
	peer := connect(t, e)
	if err := peer.(*net.TCPConn).SetReadBuffer(64 << 10); err != nil {
		t.Fatal(err)
	}
	return peer
}

func TestBacklogAcrossCallbacks(t *testing.T) {
	for _, backend := range []Backend{Auto, Poll} {
		t.Run(fmt.Sprint("backend-", backend), func(t *testing.T) {
			opened := make(chan Conn, 1)
			e := testEngine(t, EngineConfig{Backend: backend, Reactors: 1, MultiAddr: []string{"127.0.0.1:0"}, Handler: Handler{
				OnOpen: func(c Conn) { opened <- c }, OnData: func(Conn, []byte) {},
			}})
			peer := slowPeer(t, e)
			c := receive(t, opened)
			data := bytes.Repeat([]byte("01234567"), 1<<20)
			want := append(append([]byte{}, data...), "suffix"...)
			const chunk = 64 << 10
			for i := 0; i < len(data); i += chunk {
				if n, err := c.Write(data[i : i+chunk]); err != nil || n != chunk {
					t.Fatal(n, err)
				}
			}
			// Early chunks can drain and re-arm while the receive window is
			// filling. Measure the suffix against the final, armed backlog.
			limit := time.Now().Add(time.Second)
			backlog := e.Stats()
			for backlog.WriteInterestChanges%2 == 0 && time.Now().Before(limit) {
				time.Sleep(time.Millisecond)
				backlog = e.Stats()
			}
			if backlog.QueuedBytes == 0 || backlog.WriteInterestChanges%2 == 0 {
				t.Fatalf("slow peer did not force an armed backlog: %+v", backlog)
			}
			if n, err := c.Write([]byte("suffix")); err != nil || n != 6 {
				t.Fatal(n, err)
			}
			for i := range data {
				data[i] = 0
			}
			buf := make([]byte, len(want))
			if _, err := io.ReadFull(peer, buf); err != nil || !bytes.Equal(buf, want) {
				t.Fatal("FIFO", err)
			}
			wantChanges := backlog.WriteInterestChanges + 1
			limit = time.Now().Add(time.Second)
			for e.Stats().WriteInterestChanges < wantChanges && time.Now().Before(limit) {
				time.Sleep(time.Millisecond)
			}
			if s := e.Stats(); s.InUseBytes != 0 || s.QueuedBytes != 0 || s.WriteInterestChanges != wantChanges {
				t.Fatalf("expected a single disarm after append, before=%+v after=%+v", backlog, s)
			}
			if err := e.Trim(); err != nil {
				t.Fatal(err)
			}
			if s := e.Stats(); s.ReclaimedBytes == 0 {
				t.Fatal(s)
			}
			c.Close()
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			if s := e.Stats(); s.Connections != 0 || s.MappedBytes != 0 {
				t.Fatal(s)
			}
		})
	}
}

func TestConcurrentWritesAndClose(t *testing.T) {
	opened := make(chan Conn, 1)
	closed := make(chan error, 2)
	e := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Handler: Handler{
		OnOpen: func(c Conn) { opened <- c }, OnData: func(Conn, []byte) {},
		OnClose: func(c Conn, err error) { c.Close(); closed <- err },
	}})
	peer := connect(t, e)
	c := receive(t, opened)
	const count = 32
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(mark byte) {
			defer wg.Done()
			b := bytes.Repeat([]byte{mark}, 8192)
			if n, err := c.Write(b); n != len(b) || err != nil {
				t.Error(n, err)
			}
		}(byte(i))
	}
	seen := map[byte]bool{}
	for i := 0; i < count; i++ {
		var b [8192]byte
		if _, err := io.ReadFull(peer, b[:]); err != nil {
			t.Fatal(err)
		}
		if seen[b[0]] || !bytes.Equal(b[:], bytes.Repeat(b[:1], len(b))) {
			t.Fatal("interleaved write")
		}
		seen[b[0]] = true
	}
	wg.Wait()
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); c.SetDeadline(time.Time{}); c.Close(); c.Write([]byte("late")) }()
	}
	wg.Wait()
	if err := receive(t, closed); err != nil {
		t.Fatal(err)
	}
	e.Close()
	if len(closed) != 0 {
		t.Fatal("duplicate OnClose")
	}
}

func TestStopFromCallback(t *testing.T) {
	engines := make(chan *Engine, 1)
	e := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Handler: Handler{
		OnData: func(c Conn, p []byte) { (<-engines).Stop() },
	}})
	engines <- e
	connect(t, e).Write([]byte("stop"))
	done := make(chan error, 1)
	go func() { done <- e.Wait() }()
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
}

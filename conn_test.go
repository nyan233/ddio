package ddio

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

func TestSessionPointerReuse(t *testing.T) {
	type parser struct{ offset int }
	first, second := &parser{1}, &parser{2}
	const runs = 100
	conns := make([]TCPConn, runs+1) // AllocsPerRun also performs a warm-up.
	i := 0
	if n := testing.AllocsPerRun(runs, func() {
		c := &conns[i]
		i++
		c.SetSession(first)
		if c.Session() != first {
			t.Fatal("lost initial parser")
		}
		c.SetSession(second)
		if c.Session() != second {
			t.Fatal("lost parser")
		}
		c.SetSession(nil)
		if c.Session() != (*parser)(nil) {
			t.Fatal("reset lost the parser type")
		}
	}); n != 0 {
		t.Fatalf("installing, replacing and clearing parser pointers allocated %g objects", n)
	}
}

func TestSessionFixedType(t *testing.T) {
	c := newTCPConn(0)
	c.SetSession(nil)
	if c.Session() != nil {
		t.Fatal("empty session should have no type")
	}
	c.SetSession("one")
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected a panic on session type change")
			}
		}()
		c.SetSession(2)
	}()
	if c.Session() != "one" {
		t.Fatal("type mismatch replaced the current session")
	}
}

func TestReadAndSessionDuringClose(t *testing.T) {
	opened := make(chan Conn, 1)
	closed := make(chan struct{}, 1)
	e := testEngine(t, EngineConfig{
		MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1,
		Handler: Handler{
			OnOpen: func(c Conn) { c.SetSession(0); opened <- c },
			OnRead: func(Conn) {},
			OnClose: func(c Conn, _ error) {
				last := c.Session()
				c.SetSession(-1)
				if last == nil || last == -1 || c.Session() != last {
					t.Error("session changed during OnClose")
				}
				closed <- struct{}{}
			},
		},
	})
	connect(t, e)
	c := receive(t, opened)
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		var p [1]byte
		for i := 0; ; i++ {
			c.SetSession(i)
			_, err := c.Read(p[:])
			if i == 0 {
				close(started)
			}
			if !errors.Is(err, syscall.EAGAIN) {
				done <- err
				return
			}
		}
	}()
	receive(t, started)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, done); !errors.Is(err, ErrConnClosed) {
		t.Fatal(err)
	}
	receive(t, closed)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	c.SetSession(-1)
	if c.Session() != nil {
		t.Fatal("retired connection retained a session")
	}
}

// Stall only the OS send, as in the short-write tests.
func stallWrite(t *testing.T, c *TCPConn) func() {
	t.Helper()
	started, resume := make(chan struct{}), make(chan struct{})
	c.r.send = func(_ int, _ [][]byte) (int, error) {
		close(started)
		<-resume
		return 1, nil
	}
	written := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("x"))
		written <- err
	}()
	<-started
	return func() {
		close(resume)
		if err := <-written; err != nil {
			t.Error(err)
		}
	}
}

func TestSessionDuringWrite(t *testing.T) {
	c, _, _ := scriptedConn(t, 1024)
	c.SetSession([]byte("initial"))
	resume := stallWrite(t, c)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if got, ok := c.Session().([]byte); !ok || string(got) != "initial" {
			t.Error("missing initial session")
		}
		c.SetSession([]byte("new"))
		if got, ok := c.Session().([]byte); !ok || string(got) != "new" {
			t.Error("session replacement failed")
		}
		c.SetSession(nil)
		if got, ok := c.Session().([]byte); !ok || got != nil {
			t.Error("session was not cleared")
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("session access waited for Write")
	}
	resume()
	<-done
}

func TestReadDuringWrite(t *testing.T) {
	for _, mode := range []string{"OnRead", "OnData"} {
		t.Run(mode, func(t *testing.T) {
			opened := make(chan Conn, 1)
			got := make(chan byte, 1)
			h := Handler{OnOpen: func(c Conn) { opened <- c }}
			if mode == "OnRead" {
				h.OnRead = func(c Conn) {
					var b [1]byte
					if n, _ := c.Read(b[:]); n == 1 {
						got <- b[0]
					}
				}
			} else {
				h.OnData = func(_ Conn, b []byte) { got <- b[0] }
			}
			e := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1, Handler: h})
			peer := connect(t, e)
			resume := stallWrite(t, receive(t, opened).(*TCPConn))
			defer resume()
			if _, err := peer.Write([]byte("r")); err != nil {
				t.Fatal(err)
			}
			select {
			case b := <-got:
				if b != 'r' {
					t.Fatalf("received %q", b)
				}
			case <-time.After(time.Second):
				t.Fatal("read dispatch waited for Write")
			}
		})
	}
}

type stalledWake struct {
	poller
	started, resume chan struct{}
}

func (p stalledWake) wake() error {
	close(p.started)
	<-p.resume
	return nil
}

func TestWakeDoesNotBlockWrites(t *testing.T) {
	c, _, _ := scriptedConn(t, 1024)
	w := stalledWake{started: make(chan struct{}), resume: make(chan struct{})}
	c.r.p = w
	c.update = synced
	deadline := make(chan error, 1)
	go func() { deadline <- c.SetDeadline(time.Now().Add(time.Minute)) }()
	<-w.started
	written := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("x"))
		if err == nil {
			// A second connection should be able to enqueue on this same
			// reactor while the first producer is still waking the poller.
			other := newTCPConn(1)
			other.r, other.id = c.r, c.id+1
			err = other.SetReadDeadline(time.Now().Add(time.Minute))
		}
		written <- err
	}()
	select {
	case err := <-written:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("write or enqueue waited for poller wake")
		close(w.resume)
		<-written
		<-deadline
		return
	}
	close(w.resume)
	if err := <-deadline; err != nil {
		t.Error(err)
	}
}

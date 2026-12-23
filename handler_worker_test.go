package ddio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

func workerModes(t *testing.T, run func(*testing.T, EngineConfig)) {
	t.Helper()
	cfg := EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1, HandlerWorkers: 1, HandlerQueueSize: 1}
	t.Run("native", func(t *testing.T) { run(t, cfg) })
	cfg.Backend = Poll
	t.Run("poll", func(t *testing.T) { run(t, cfg) })
	if nativeBackend == Epoll {
		cfg.Backend, cfg.EpollOneShot = Epoll, true
		t.Run("oneshot", func(t *testing.T) { run(t, cfg) })
	}
}

func TestWorkerConfig(t *testing.T) {
	data := func(Conn, []byte) {}
	read := func(Conn) {}
	for _, cfg := range []EngineConfig{
		{HandlerWorkers: -1}, {HandlerQueueSize: -1}, {EpollOneShot: true},
		{HandlerWorkers: 1, Handler: Handler{OnRead: read}},
		{HandlerWorkers: 1, Handler: Handler{OnRead: read, OnData: data}},
		{HandlerWorkers: 1, EpollOneShot: true, Backend: Poll},
		{HandlerWorkers: 1, EpollOneShot: true, Backend: Kqueue},
		{HandlerWorkers: 1, EpollOneShot: true, Backend: IOCP},
	} {
		if cfg.Handler.OnRead == nil {
			cfg.Handler.OnData = data
		}
		if e, err := NewEngine(cfg); err == nil {
			e.Close()
			t.Fatalf("accepted invalid config %+v", cfg)
		}
	}
	e := testEngine(t, EngineConfig{HandlerWorkers: 3, EpollOneShot: true, Handler: Handler{OnData: data}})
	if len(e.handlers) != 3 || cap(e.handlers[0].tasks) != 1024 || e.loops[0].readBuf != nil {
		t.Fatal("unexpected worker or reactor allocation")
	}
}

func TestWorkerUDP(t *testing.T) {
	workerModes(t, func(t *testing.T, cfg EngineConfig) {
		cfg.MultiAddr = []string{"udp4://127.0.0.1:0"}
		cfg.ReadBufferSize = 1
		got := make(chan []byte, 16)
		cfg.Handler.OnData = func(c Conn, b []byte) {
			if c.Session() == "client" {
				got <- append([]byte(nil), b...)
				return
			}
			if c.RemoteAddr() == nil {
				t.Error("missing datagram peer")
			}
			if _, err := c.Write(b); err != nil {
				t.Error(err)
			}
		}
		e := testEngine(t, cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client, err := e.DialWithSession(ctx, "udp4://"+e.Addrs()[0].String(), "client")
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < cap(got); i++ {
			if _, err := client.Write(bytes.Repeat([]byte{byte(i)}, i*32)); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < cap(got); i++ {
			if b := receive(t, got); !bytes.Equal(b, bytes.Repeat([]byte{byte(i)}, i*32)) {
				t.Fatalf("unexpected UDP datagram %d, length %d", i, len(b))
			}
		}
	})
}

func TestWorkerDialAndEOF(t *testing.T) {
	workerModes(t, func(t *testing.T, cfg EngineConfig) {
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		listener.SetDeadline(time.Now().Add(5 * time.Second))
		cfg.MultiAddr, cfg.ReadBufferSize = nil, 1
		closed := make(chan error, 1)
		// No locking: publication, dial completion, all bytes and EOF
		// must be strictly ordered even across the two goroutines.
		var order string
		cfg.Handler = Handler{
			OnOpen: func(c Conn) { order += "open " },
			OnData: func(c Conn, b []byte) { order += string(b) },
			OnClose: func(c Conn, err error) {
				order += " close"
				c.(*TCPConn).r.e.Stop()
				closed <- err
			},
		}
		e := testEngine(t, cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = e.DialAsync(ctx, listener.Addr().String(), func(c Conn, err error) {
			if err != nil {
				t.Error(err)
			}
			order += "done "
		})
		if err != nil {
			t.Fatal(err)
		}
		peer, err := listener.AcceptTCP()
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		if _, err := peer.Write([]byte("abcdef")); err != nil {
			t.Fatal(err)
		}
		if err := peer.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		if err := receive(t, closed); !errors.Is(err, io.EOF) || order != "open done abcdef close" {
			t.Fatal(order, err)
		}
		if err := e.Wait(); err != nil {
			t.Fatal(err)
		}
	})
}

func workerGate() (<-chan struct{}, func()) {
	gate := make(chan struct{})
	var once sync.Once
	return gate, func() { once.Do(func() { close(gate) }) }
}

// A blocked callback must not block acceptance, another worker or the timer
// on the very same reactor. The socket retires before its callback returns.
func TestWorkerIsolation(t *testing.T) {
	workerModes(t, func(t *testing.T, cfg EngineConfig) {
		gate, release := workerGate()
		defer release()
		opened := make(chan Conn, 1)
		entered := make(chan struct{}, 1)
		closed := make(chan error, 1)
		cfg.HandlerWorkers = 2
		cfg.Handler = Handler{
			OnOpen: func(c Conn) { c.SetSession(c.ID()); opened <- c },
			OnData: func(c Conn, b []byte) {
				if c.Session() != c.ID() {
					t.Error("missing session")
				}
				if b[0] == 'a' {
					entered <- struct{}{}
					<-gate
					if string(b) != "a" || c.Session() != c.ID() {
						t.Error("buffer or session lost during callback")
					}
					return
				}
				c.Write(b)
			},
			OnClose: func(c Conn, err error) {
				if errors.Is(err, os.ErrDeadlineExceeded) {
					if c.Session() != c.ID() {
						t.Error("session cleared before OnClose")
					}
					closed <- err
				}
			},
		}
		e := testEngine(t, cfg)
		peer := connect(t, e)
		first := receive(t, opened).(*TCPConn)
		if _, err := peer.Write([]byte("a")); err != nil {
			t.Fatal(err)
		}
		receive(t, entered)
		var other net.Conn
		for i := 0; i < 32; i++ {
			p := connect(t, e)
			if e.handlerFor(receive(t, opened).(*TCPConn).fd) != e.handlerFor(first.fd) {
				other = p
				break
			}
		}
		if other == nil {
			t.Fatal("no connection assigned to the other worker")
		}
		if _, err := other.Write([]byte("b")); err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		if _, err := io.ReadFull(other, b[:]); err != nil || b[0] != 'b' {
			t.Fatal(b, err)
		}
		if err := first.SetReadDeadline(time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := peer.Read(b[:]); !errors.Is(err, io.EOF) {
			t.Fatal("deadline failed to retire blocked socket", err)
		}
		select {
		case <-closed:
			t.Fatal("OnClose overlapped OnData")
		default:
		}
		release()
		receive(t, closed)
		if err := e.Close(); err != nil || first.Session() != nil {
			t.Fatal("session survived shutdown", err)
		}
	})
}

func TestWorkerWriteWhileReadPaused(t *testing.T) {
	workerModes(t, func(t *testing.T, cfg EngineConfig) {
		gate, release := workerGate()
		defer release()
		opened := make(chan Conn, 1)
		entered := make(chan struct{}, 1)
		cfg.ReadBufferSize = 1
		cfg.Handler = Handler{
			OnOpen: func(c Conn) { opened <- c },
			OnData: func(c Conn, b []byte) {
				if b[0] == '!' {
					entered <- struct{}{}
					<-gate
					return
				}
				c.Write(b)
			},
		}
		e := testEngine(t, cfg)
		peer := slowPeer(t, e)
		c := receive(t, opened)
		if _, err := peer.Write([]byte("!ok")); err != nil {
			t.Fatal(err)
		}
		receive(t, entered)
		// With the read arm consumed, multiple write-only wakeups are
		// needed to flush more than a single reactor budget.
		chunk := bytes.Repeat([]byte("01234567"), 8192)
		const chunks = 128
		for i := 0; i < chunks; i++ {
			if n, err := c.Write(chunk); n != len(chunk) || err != nil {
				t.Fatal(n, err)
			}
		}
		if e.Stats().QueuedBytes <= flushBudget {
			t.Fatal("slow peer did not create a backlog")
		}
		buf := make([]byte, len(chunk))
		for i := 0; i < chunks; i++ {
			if _, err := io.ReadFull(peer, buf); err != nil || !bytes.Equal(buf, chunk) {
				t.Fatal("flush stopped during callback", i, err)
			}
		}
		release()
		if _, err := io.ReadFull(peer, buf[:2]); err != nil || string(buf[:2]) != "ok" {
			t.Fatal("lost read after write-only wakeups", err)
		}
	})
}

func TestWorkerQueuePressure(t *testing.T) {
	workerModes(t, func(t *testing.T, cfg EngineConfig) {
		t.Run("resume", func(t *testing.T) { checkWorkerQueue(t, cfg, false) })
		t.Run("stop", func(t *testing.T) { checkWorkerQueue(t, cfg, true) })
	})
}

func TestLateCommandsAfterFDReuse(t *testing.T) {
	// Run the inbox synchronously so descriptor reuse and the order of
	// completions do not depend on the OS allocator or goroutine scheduling.
	p, err := newPoll()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	r := &reactor{p: p, conns: make(map[int]reactorConn)}
	poll := p.(*pollSet)
	fd := poll.writer // a valid fd outside the monitored set
	old, next := newTCPConn(fd), newTCPConn(fd)
	old.r, old.opened, old.readPending = r, true, true
	next.r, next.opened, next.readPending = r, true, true
	old.id, next.id = 1, 2
	old.closeLocked(nil) // removed from the poller, OnClose still pending
	r.conns[fd] = next
	if err := next.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	r.apply(connCommand{conn: old, readDone: true}, false)
	r.apply(connCommand{update: old.base()}, false)
	if !next.readPending || len(r.timers) != 0 || len(poll.fds) != 1 {
		t.Fatal("stale command rearmed a socket or applied the replacement's deadline")
	}
	r.apply(r.inbox[0], false)
	r.apply(connCommand{conn: next, readDone: true}, false)
	if next.readPending || len(r.timers) != 1 || len(poll.fds) != 2 {
		t.Fatal("replacement lost its own commands")
	}
}

func checkWorkerQueue(t *testing.T, cfg EngineConfig, shutdown bool) {
	gate, release := workerGate()
	defer release()
	entered := make(chan struct{}, 1)
	const count = 16
	opened := make(chan Conn, 1)
	closed := make(chan uint64, 2*count)
	cfg.Reactors, cfg.ReadBufferSize = 3, 1
	cfg.Handler = Handler{
		OnOpen: func(c Conn) { opened <- c },
		OnData: func(c Conn, b []byte) {
			if b[0] == '!' {
				entered <- struct{}{}
				<-gate
				return
			}
			if shutdown {
				t.Error("delivered cancelled read")
			}
			c.Write(b)
		},
		OnClose: func(c Conn, _ error) { closed <- c.ID() },
	}
	e := testEngine(t, cfg)
	if _, err := connect(t, e).Write([]byte("!")); err != nil {
		t.Fatal(err)
	}
	receive(t, opened)
	receive(t, entered)
	const msg = "abcdef"
	peers := make([]net.Conn, count)
	var last Conn
	for i := range peers {
		peers[i] = connect(t, e)
		last = receive(t, opened)
		if _, err := peers[i].Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	limit := time.Now().Add(5 * time.Second)
	for e.Stats().ParkedHandlers != count-1 && time.Now().Before(limit) {
		time.Sleep(time.Millisecond)
	}
	if s := e.Stats(); s.QueuedHandlers != 1 || s.ParkedHandlers != count-1 {
		t.Fatalf("expected one queued and one parked read per remaining socket, got %+v", s)
	}
	wantClosed := count + 1
	if shutdown {
		e.Stop()
		select {
		case <-e.done:
			t.Fatal("shutdown returned during callback")
		default:
		}
	} else {
		// Retire a socket while its read is still outstanding.
		// Even if its fd is reused, only the new socket may resume.
		if err := last.Close(); err != nil {
			t.Fatal(err)
		}
		limit = time.Now().Add(5 * time.Second)
		for e.Stats().Connections != count && time.Now().Before(limit) {
			time.Sleep(time.Millisecond)
		}
		if e.Stats().Connections != count || len(closed) != 0 {
			t.Fatal("retirement blocked or OnClose bypassed the worker")
		}
		peers[count-1] = connect(t, e)
		receive(t, opened)
		if _, err := peers[count-1].Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		wantClosed++
	}
	release()
	if !shutdown {
		var b [len(msg)]byte
		for _, p := range peers {
			if _, err := io.ReadFull(p, b[:]); err != nil || string(b[:]) != msg {
				t.Fatal("lost or reordered bytes", string(b[:]), err)
			}
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	close(closed)
	seen := make(map[uint64]bool)
	for id := range closed {
		if seen[id] {
			t.Fatalf("duplicate OnClose for %d", id)
		}
		seen[id] = true
	}
	if s := e.Stats(); len(seen) != wantClosed || s.Connections != 0 || s.QueuedHandlers != 0 || s.ParkedHandlers != 0 {
		t.Fatalf("closed %d, stats %+v", len(seen), s)
	}
}

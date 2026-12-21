package ddio

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

type dialResult struct {
	conn Conn
	err  error
}

func TestDialAsyncFromCallback(t *testing.T) {
	server := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Handler: Handler{
		OnOpen: func(c Conn) { c.Write([]byte("!")) },
		OnData: func(c Conn, p []byte) { c.Write(p) },
	}})
	addr := server.Addrs()[0].String()
	for _, backend := range []Backend{Auto, Poll} {
		t.Run("backend-"+string(backend), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result := make(chan dialResult, 2)
			data := make(chan string, 2)
			client := testEngine(t, EngineConfig{Reactors: 1, Backend: backend, Handler: Handler{
				OnOpen: func(c Conn) {
					if c.Session() == "outbound" {
						c.SetSession("opened")
					}
				},
				OnData: func(c Conn, p []byte) {
					if c.Session() != "ready" {
						t.Errorf("read before dial callback, session %v", c.Session())
					}
					data <- string(p)
				},
			}})
			// Both requests run on the same reactor. Waiting for the second
			// handshake in this callback would deadlock the first one.
			err := client.DialAsync(ctx, addr, func(first Conn, err error) {
				if err != nil {
					result <- dialResult{nil, err}
					return
				}
				first.Close()
				err = client.DialAsyncWithSession(ctx, addr, "outbound", func(c Conn, err error) {
					if err == nil {
						if c.Session() != "opened" || c.RemoteAddr().String() != addr {
							t.Errorf("session %v remote %v", c.Session(), c.RemoteAddr())
						}
						c.SetSession("ready")
					}
					result <- dialResult{c, err}
				})
				if err != nil {
					result <- dialResult{nil, err}
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			got := receive(t, result)
			if got.err != nil || got.conn == nil {
				t.Fatalf("dial: %+v", got)
			}
			cancel()
			if first := receive(t, data); first != "!" {
				t.Fatalf("first read %q", first)
			}
			if _, err := got.conn.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if echo := receive(t, data); echo != "x" {
				t.Fatalf("echo %q", echo)
			}
			got.conn.Close()
		})
	}
}

func TestDialAsyncSubmissionErrors(t *testing.T) {
	e := testEngine(t, EngineConfig{Handler: Handler{OnData: func(Conn, []byte) {}}})
	const addr = "127.0.0.1:1"
	done := func(Conn, error) { t.Error("callback for rejected submission") }
	ctx, cancel := context.WithCancel(context.Background())
	if err := e.DialAsync(ctx, "bad-address", done); err == nil {
		t.Error("accepted malformed address")
	}
	if err := e.DialAsync(ctx, addr, nil); err == nil {
		t.Error("accepted nil callback")
	}
	cancel()
	if err := e.DialAsync(ctx, addr, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	e.Stop()
	if err := e.DialAsync(context.Background(), addr, done); !errors.Is(err, ErrEngineClosed) {
		t.Fatal(err)
	}
}

func TestDialAsyncRejectedByOnOpen(t *testing.T) {
	server := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Handler: Handler{OnData: func(Conn, []byte) {}}})
	result := make(chan dialResult, 2)
	var opened, closed atomic.Int32
	client := testEngine(t, EngineConfig{Handler: Handler{
		OnOpen:  func(c Conn) { opened.Add(1); c.Close() },
		OnData:  func(Conn, []byte) { t.Error("read on rejected connection") },
		OnClose: func(Conn, error) { closed.Add(1) },
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addr := net.JoinHostPort("localhost", strconv.Itoa(server.Addrs()[0].(*net.TCPAddr).Port))
	if err := client.DialAsync(ctx, addr, func(c Conn, err error) {
		result <- dialResult{c, err}
	}); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, result); got.conn != nil || !errors.Is(got.err, ErrConnClosed) {
		t.Fatalf("unexpected result: %+v", got)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if opened.Load() != 1 || closed.Load() != 1 || len(result) != 0 {
		t.Fatalf("opens=%d closes=%d extra results=%d", opened.Load(), closed.Load(), len(result))
	}
}

func TestDialAsyncRefused(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	for _, backend := range []Backend{Auto, Poll} {
		t.Run("backend-"+string(backend), func(t *testing.T) {
			e := testEngine(t, EngineConfig{Reactors: 1, Backend: backend, Handler: Handler{
				OnOpen:  func(Conn) { t.Error("opened refused connection") },
				OnRead:  func(Conn) { t.Error("read from refused connection") },
				OnClose: func(Conn, error) { t.Error("closed unopened connection") },
			}})
			result := make(chan dialResult, 2)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			if err := e.DialAsync(ctx, addr, func(c Conn, err error) {
				result <- dialResult{c, err}
			}); err != nil {
				t.Fatal(err)
			}
			got := receive(t, result)
			var op *net.OpError
			if got.conn != nil || !errors.As(got.err, &op) || op.Op != "dial" || op.Addr.String() != addr {
				t.Fatalf("unexpected result: %+v", got)
			}
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			if len(result) != 0 || e.Stats().Connections != 0 {
				t.Fatal("duplicate result or leaked connection")
			}
		})
	}
}

func TestDialAsyncStop(t *testing.T) {
	server := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Handler: Handler{
		OnData: func(Conn, []byte) {},
	}})
	client := testEngine(t, EngineConfig{Reactors: 2, Handler: Handler{OnData: func(Conn, []byte) {}}})
	local := server.Addrs()[0].(*net.TCPAddr)
	const total = 128
	var calls [total]atomic.Int32
	for i := range calls {
		addr := local.String()
		if i%3 == 0 {
			addr = net.JoinHostPort("localhost", strconv.Itoa(local.Port))
		}
		ctx, cancel := context.WithCancel(context.Background())
		count := &calls[i]
		err := client.DialAsync(ctx, addr, func(c Conn, err error) {
			defer cancel()
			count.Add(1)
			if c != nil {
				c.Close()
			}
			if (c == nil) != (err != nil) {
				t.Errorf("conn=%v err=%v", c, err)
			}
		})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if i%2 == 0 {
			cancel()
		}
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	for i := range calls {
		if n := calls[i].Load(); n != 1 {
			t.Fatalf("dial %d completed %d times", i, n)
		}
	}
	if n := client.Stats().Connections; n != 0 {
		t.Fatalf("%d live connections after shutdown", n)
	}
}

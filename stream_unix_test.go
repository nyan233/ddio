//go:build unix

package ddio

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUnixPath(t *testing.T) {
	name := filepath.Join(t.TempDir(), "io?1")
	checkUnixStream(t, name)
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket still present after shutdown: %v", err)
	}
}

func checkUnixStream(t *testing.T, name string) {
	t.Helper()
	t.Run("tcp-relay", func(t *testing.T) {
		checkCopyDuplex(t, "unix://"+name)
	})
	for _, backend := range []Backend{Auto, Poll} {
		t.Run("backend-"+string(backend), func(t *testing.T) {
			accepted := make(chan Conn, 1)
			received := make(chan string, 1)
			e := testEngine(t, EngineConfig{
				MultiAddr: []string{"127.0.0.1:0", "unix://" + name}, Reactors: 1, Backend: backend,
				Handler: Handler{
					OnOpen: func(c Conn) {
						if c.Session() == nil {
							accepted <- c
						}
					},
					OnData: func(c Conn, b []byte) {
						if c.Session() == "client" {
							received <- string(b)
						} else if _, err := c.Write(b); err != nil {
							t.Error(err)
						}
					},
				},
			})
			addrs := e.Addrs()
			if len(addrs) != 2 || addrs[0].Network() != "tcp" || addrs[1].Network() != "unix" || addrs[1].String() != name {
				t.Fatalf("listeners %v", addrs)
			}
			addrs[1].(*net.UnixAddr).Name = "changed"
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			client, err := e.DialWithSession(ctx, e.Addrs()[1].String(), "client")
			if err != nil {
				t.Fatal(err)
			}
			server := receive(t, accepted)
			for _, c := range []Conn{client, server} {
				if _, ok := c.(*UnixSocketConn); !ok {
					t.Fatalf("Unix stream exposed as %T", c)
				}
				if c.LocalAddr().Network() != "unix" || c.RemoteAddr().Network() != "unix" {
					t.Fatalf("unexpected addresses %v -> %v", c.LocalAddr(), c.RemoteAddr())
				}
			}
			client.RemoteAddr().(*net.UnixAddr).Name = "changed"
			if client.RemoteAddr().String() != name || server.LocalAddr().String() != name ||
				client.LocalAddr().String() != server.RemoteAddr().String() {
				t.Fatalf("dial %v -> %v, accept %v <- %v", client.LocalAddr(), client.RemoteAddr(), server.LocalAddr(), server.RemoteAddr())
			}
			if _, err := client.Write([]byte("!")); err != nil {
				t.Fatal(err)
			}
			if got := receive(t, received); got != "!" {
				t.Fatal(got)
			}
			if e.Stats().Connections != 2 {
				t.Fatal(e.Stats())
			}
			peer := connect(t, e)
			tcp := receive(t, accepted)
			if _, ok := tcp.(*TCPConn); !ok || tcp.RemoteAddr().String() != peer.LocalAddr().String() {
				t.Fatalf("mixed TCP peer %T %v, want %v", tcp, tcp.RemoteAddr(), peer.LocalAddr())
			}
		})
	}
	t.Run("async-interop", func(t *testing.T) {
		// The standard library owns this end. Reads of one byte at a time
		// also exercise repeated readiness after the dial completes.
		l, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: name})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		deadline := time.Now().Add(3 * time.Second)
		if err := l.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		data := make(chan byte, 2)
		result := make(chan dialResult, 2)
		client := testEngine(t, EngineConfig{Reactors: 1, Handler: Handler{
			OnOpen: func(c Conn) {
				if c.Session() != "initial" {
					t.Error("missing dial session")
				}
				c.SetSession("opened")
			},
			OnRead: func(c Conn) {
				if c.Session() != "ready" {
					t.Error("read before dial callback")
				}
				var b [1]byte
				if n, _ := c.Read(b[:]); n == 1 {
					data <- b[0]
				}
			},
		}})
		err = client.DialAsyncWithSession(ctx, "unix://"+name, "initial", func(c Conn, err error) {
			if err == nil {
				if c.Session() != "opened" {
					t.Error("dial callback before OnOpen")
				}
				c.SetSession("ready")
			}
			result <- dialResult{c, err}
		})
		if err != nil {
			t.Fatal(err)
		}
		peer, err := l.AcceptUnix()
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		if err := peer.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if _, err := peer.Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		got := receive(t, result)
		if got.err != nil {
			t.Fatal(got.err)
		}
		cancel()
		if receive(t, data) != 'a' || receive(t, data) != 'b' {
			t.Fatal("read order")
		}
		if _, err := got.conn.Write([]byte("ok")); err != nil {
			t.Fatal(err)
		}
		var reply [2]byte
		if _, err := io.ReadFull(peer, reply[:]); err != nil || string(reply[:]) != "ok" {
			t.Fatalf("reply %q: %v", reply, err)
		}
		if err := client.Close(); err != nil || len(result) != 0 {
			t.Fatalf("shutdown %v, extra results %d", err, len(result))
		}
	})
}

func TestUnixOwnership(t *testing.T) {
	name := filepath.Join(t.TempDir(), "s")
	cfg := EngineConfig{Reactors: 1, MultiAddr: []string{name, name}, Handler: Handler{
		OnData: func(c Conn, b []byte) { c.Write(b) },
	}}
	if e, err := NewEngine(cfg); err == nil {
		e.Close()
		t.Fatal("second listener replaced the first")
	}
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup rollback failed: %v", err)
	}

	cfg.MultiAddr = cfg.MultiAddr[:1]
	first := testEngine(t, cfg)
	if err := os.Rename(name, name+".old"); err != nil {
		t.Fatal(err)
	}
	testEngine(t, cfg)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	peer, err := net.DialTimeout("unix", name, 3*time.Second)
	if err != nil {
		t.Fatalf("closing old listener disturbed its replacement: %v", err)
	}
	defer peer.Close()
	if err := peer.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	var reply [2]byte
	if _, err := io.ReadFull(peer, reply[:]); err != nil || string(reply[:]) != "ok" {
		t.Fatalf("echo %q: %v", reply, err)
	}
}

func TestUnixDialErrors(t *testing.T) {
	client := testEngine(t, EngineConfig{Reactors: 1, Handler: Handler{
		OnOpen:  func(Conn) { t.Error("opened failed dial") },
		OnRead:  func(Conn) { t.Error("read from failed dial") },
		OnClose: func(Conn, error) { t.Error("closed failed dial") },
	}})
	result := make(chan dialResult, 2)
	done := func(c Conn, err error) { result <- dialResult{c, err} }
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, address := range []string{"unix://", "unix:///tmp/a\x00b", "unix://" + strings.Repeat("x", 1024)} {
		if err := client.DialAsync(ctx, address, done); err == nil {
			t.Fatalf("accepted invalid address %q", address)
		}
	}
	const missing = "/dev/null/ddio.sock"
	if err := client.DialAsync(ctx, "unix://"+missing, done); err != nil {
		t.Fatal(err)
	}
	got := receive(t, result)
	var op *net.OpError
	if got.conn != nil || !errors.As(got.err, &op) || op.Op != "dial" || op.Net != "unix" || op.Addr.String() != missing {
		t.Fatalf("unexpected result %+v", got)
	}
	cancel()
	if err := client.DialAsync(ctx, missing, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if len(result) != 0 || client.Stats().Connections != 0 {
		t.Fatal("extra callback or leaked connection")
	}
}

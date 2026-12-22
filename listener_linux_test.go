package ddio

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/unix"
)

func TestUnixAbstract(t *testing.T) {
	name := fmt.Sprintf("@ddio-%d-%d", os.Getpid(), time.Now().UnixNano())
	checkUnixStream(t, name)
}

func saturatedListener(t *testing.T) string {
	t.Helper()
	// A Linux listen backlog of zero holds one completed handshake. Leave
	// it queued to keep the next nonblocking connect pending on loopback.
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	sa, err := unix.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	addr := sock.AddrPort(sa).String()
	first, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.Close() })
	return addr
}

func TestPendingDialDeadline(t *testing.T) {
	addr := saturatedListener(t)
	e := testEngine(t, EngineConfig{Reactors: 1, Handler: Handler{OnRead: func(Conn) {}}})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := e.Dial(ctx, addr); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pending dial: %v", err)
	}
	if time.Since(start) > time.Second || e.Stats().Connections != 0 {
		t.Fatal("pending dial outlived its deadline or registered a connection")
	}
}

func TestPendingDialAsync(t *testing.T) {
	addr := saturatedListener(t)
	server := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Handler: Handler{OnData: func(Conn, []byte) {}}})
	for _, backend := range []Backend{Auto, Poll} {
		t.Run("backend-"+string(backend), func(t *testing.T) {
			client := testEngine(t, EngineConfig{Reactors: 1, Backend: backend, Handler: Handler{OnData: func(Conn, []byte) {}}})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			failed := make(chan dialResult, 3)
			done := func(c Conn, err error) { failed <- dialResult{c, err} }
			if err := client.DialAsync(ctx, addr, done); err != nil {
				t.Fatal(err)
			}
			deadline, expire := context.WithTimeout(ctx, 100*time.Millisecond)
			defer expire()
			if err := client.DialAsync(deadline, addr, done); err != nil {
				t.Fatal(err)
			}
			if err := client.DialAsync(context.Background(), addr, done); err != nil {
				t.Fatal(err)
			}
			// The same reactor must process another handshake while the
			// first three are pending, without counting them as live.
			c, err := client.Dial(ctx, server.Addrs()[0].String())
			if err != nil {
				t.Fatal(err)
			}
			if n := client.Stats().Connections; n != 1 {
				t.Fatalf("%d live connections, want one", n)
			}
			c.Close()
			for _, want := range []error{context.DeadlineExceeded, context.Canceled, ErrEngineClosed} {
				switch want {
				case context.Canceled:
					cancel()
				case ErrEngineClosed:
					client.Stop()
				}
				if got := receive(t, failed); got.conn != nil || !errors.Is(got.err, want) {
					t.Fatalf("dial result %+v, want %v", got, want)
				}
			}
			if err := client.Wait(); err != nil {
				t.Fatal(err)
			}
			if len(client.loops[0].conns) != 0 || len(failed) != 0 {
				t.Fatal("pending socket or duplicate callback after shutdown")
			}
		})
	}
}

// A temporary duplicate would need a second free descriptor. Restrict only a
// child test process so unrelated goroutines and tests keep their normal limit.
func TestSingleFreeFD(t *testing.T) {
	mode := os.Getenv("DDIO_TEST_SINGLE_FD")
	if mode == "" {
		for _, op := range []string{"accept", "dial"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestSingleFreeFD$", "-test.timeout=10s")
			cmd.Env = append(os.Environ(), "DDIO_TEST_SINGLE_FD="+op)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s: %v\n%s", op, err, out)
			}
		}
		return
	}
	var cfg EngineConfig
	l, err := cfg.listenTCP("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	addr := l.Addr().String()
	var client *Engine
	if mode == "accept" {
		peer, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
	} else {
		client = testEngine(t, EngineConfig{Reactors: 1, Handler: Handler{OnRead: func(Conn) {}}})
	}

	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	next, err := unix.Open(os.DevNull, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	limit.Cur = uint64(next + 1)
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	unix.Close(next)

	var got int
	if mode == "accept" {
		s, err := l.accept()
		if err != nil {
			t.Fatal(err)
		}
		got = s.base().fd
		defer unix.Close(got)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		c, err := client.Dial(ctx, addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		got = c.(*TCPConn).fd
	}
	if got != next {
		t.Fatalf("fd=%d, want %d", got, next)
	}
}

package ddio

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/unix"
)

func TestPendingDialDeadline(t *testing.T) {
	// A Linux listen backlog of zero holds one completed handshake. Leave
	// it queued to keep the next nonblocking connect pending on loopback.
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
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
	defer first.Close()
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
	if mode == "accept" {
		peer, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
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

	var s socket
	if mode == "accept" {
		s, err = l.accept()
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		s, err = cfg.dialSocket(ctx, addr)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(s.fd)
	if s.fd != next {
		t.Fatalf("fd=%d, want %d", s.fd, next)
	}
}

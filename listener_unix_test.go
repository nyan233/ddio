//go:build unix

package ddio

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTCPKeepAlive(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		opened := make(chan Conn, 2)
		e := testEngine(t, EngineConfig{
			MultiAddr:        []string{"127.0.0.1:0"},
			DisableKeepAlive: disabled,
			Handler: Handler{
				OnOpen: func(c Conn) { opened <- c },
				OnRead: func(Conn) {},
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		dialed, err := e.Dial(ctx, e.Addrs()[0].String())
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			c := receive(t, opened).(*TCPConn)
			for cmd, flag := range map[int]int{unix.F_GETFD: unix.FD_CLOEXEC, unix.F_GETFL: unix.O_NONBLOCK} {
				flags, err := unix.FcntlInt(uintptr(c.fd), cmd, 0)
				if err != nil || flags&flag == 0 {
					t.Fatalf("dialed=%t fcntl(%d)=%#x, want flag %#x: %v", c == dialed, cmd, flags, flag, err)
				}
			}
			// Darwin can return a flag value such as 4 for enabled TCP_NODELAY.
			if n, err := unix.GetsockoptInt(c.fd, unix.IPPROTO_TCP, unix.TCP_NODELAY); err != nil || n == 0 {
				t.Errorf("dialed=%t TCP_NODELAY=%d: %v", c == dialed, n, err)
			}
			got, err := unix.GetsockoptInt(c.fd, unix.SOL_SOCKET, unix.SO_KEEPALIVE)
			if err != nil {
				t.Fatal(err)
			}
			if (got == 0) != disabled {
				t.Errorf("dialed=%t DisableKeepAlive=%t SO_KEEPALIVE=%d", c == dialed, disabled, got)
			}
		}
	}
}

func TestDialErrors(t *testing.T) {
	var cfg EngineConfig
	l, err := cfg.listenTCP("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	e := testEngine(t, EngineConfig{Handler: Handler{OnRead: func(Conn) {}}})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := e.Dial(ctx, addr); !errors.Is(err, unix.ECONNREFUSED) {
		t.Fatalf("dial closed listener: %v", err)
	}
	cancel()
	if _, err := e.Dial(ctx, addr); !errors.Is(err, context.Canceled) {
		t.Fatalf("dial canceled context: %v", err)
	}
}

func TestAttachTakesOwnership(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	peer, err := net.DialTimeout("tcp", l.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	original, err := l.(*net.TCPListener).AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	if err := original.SetKeepAlive(false); err != nil {
		t.Fatal(err)
	}
	e := testEngine(t, EngineConfig{Handler: Handler{OnData: func(c Conn, p []byte) { c.Write(p) }}})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := e.Attach(ctx, original, "session")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := original.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("original connection still usable: %v", err)
	}
	if got, err := unix.GetsockoptInt(c.(*TCPConn).fd, unix.SOL_SOCKET, unix.SO_KEEPALIVE); err != nil || got != 0 {
		t.Fatalf("attached SO_KEEPALIVE=%d: %v", got, err)
	}
	peer.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := peer.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	var reply [2]byte
	if _, err := io.ReadFull(peer, reply[:]); err != nil || string(reply[:]) != "ok" || c.Session() != "session" {
		t.Fatalf("echo %q, session %v: %v", reply, c.Session(), err)
	}
}

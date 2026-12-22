package ddio

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWorkerEpollOneShot(t *testing.T) {
	poller, err := nativePoller()
	if err != nil {
		t.Fatal(err)
	}
	p := poller.(*epoll)
	defer p.close()
	p.enableOneShot()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])
	c := newTCPConn(fds[0])
	c.id = 1
	if err := p.add(c.fd, c.id); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Write(fds[1], []byte("still readable")); err != nil {
		t.Fatal(err)
	}
	var events [1]event
	check := func(read, write bool) {
		t.Helper()
		n, err := p.wait(events[:], time.Second)
		ev := events[0]
		if err != nil || n != 1 || ev.id != c.id || !ev.rearm || ev.read != read || ev.write != write {
			t.Fatalf("got %d %+v, err %v", n, ev, err)
		}
		if n, err := p.wait(events[:], 0); n != 0 || err != nil {
			t.Fatal("one-shot fd fired twice without rearm", n, err)
		}
	}
	check(true, false)
	c.readPending = true
	if err := p.setWrite(c.stream(), true); err != nil {
		t.Fatal(err)
	}
	c.watching = true
	check(false, true)
	c.readPending = false
	if err := p.setRead(c, true); err != nil {
		t.Fatal(err)
	}
	check(true, true)
}

func TestWorkerUnixAbstract(t *testing.T) {
	workerModes(t, func(t *testing.T, cfg EngineConfig) {
		addr := fmt.Sprintf("unix://@ddio-worker-%d-%d", os.Getpid(), time.Now().UnixNano())
		cfg.MultiAddr = []string{addr}
		cfg.ReadBufferSize = 1
		got := make(chan byte, 2)
		cfg.Handler.OnData = func(c Conn, b []byte) {
			if c.Session() == "client" {
				got <- b[0]
				return
			}
			c.Write(b)
		}
		e := testEngine(t, cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, err := e.DialWithSession(ctx, addr, "client")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("ok")); err != nil {
			t.Fatal(err)
		}
		if receive(t, got) != 'o' || receive(t, got) != 'k' {
			t.Fatal("out of order")
		}
	})
}

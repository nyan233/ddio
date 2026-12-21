package ddio

import (
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

func TestDeadlineUpdate(t *testing.T) {
	ch := make(chan error, 1)
	e, err := NewEngine(EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1, Handler: Handler{
		OnOpen: func(c Conn) {
			c.SetReadDeadline(time.Now().Add(time.Millisecond))
			c.SetReadDeadline(time.Time{})
			c.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
		},
		OnRead:  func(c Conn) {},
		OnClose: func(_ Conn, err error) { ch <- err },
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	start := time.Now()
	client, err := net.DialTimeout("tcp", e.Addrs()[0].String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	select {
	case err := <-ch:
		if !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) < 45*time.Millisecond {
			t.Fatal(err, time.Since(start))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("deadline did not fire")
	}
}

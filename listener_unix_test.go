//go:build unix

package ddio

import (
	"context"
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

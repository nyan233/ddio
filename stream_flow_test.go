package ddio

import (
	"io"
	"testing"
	"time"
)

func TestPauseInlineRead(t *testing.T) {
	for _, backend := range []Backend{Auto, Poll} {
		t.Run(string(backend), func(t *testing.T) {
			opened := make(chan StreamConn, 2)
			data := make(chan byte, 2)
			e := testEngine(t, EngineConfig{
				MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1, Backend: backend,
				Handler: Handler{
					OnOpen: func(c Conn) { opened <- c.(StreamConn) },
					OnRead: func(c Conn) {
						var b [1]byte
						if n, _ := c.Read(b[:]); n > 0 {
							if err := c.(StreamConn).SetReadEnabled(false); err != nil {
								t.Error(err)
							}
							data <- b[0]
						}
					},
				},
			})
			peer := connect(t, e)
			c := receive(t, opened)
			if _, err := peer.Write([]byte("ab")); err != nil {
				t.Fatal(err)
			}
			if receive(t, data) != 'a' {
				t.Fatal("lost first byte")
			}
			connect(t, e)
			receive(t, opened)
			if _, err := c.Write([]byte("!")); err != nil {
				t.Fatal(err)
			}
			var b [1]byte
			if _, err := io.ReadFull(peer, b[:]); err != nil || b[0] != '!' {
				t.Fatal("paused writer", err)
			}
			select {
			case <-data:
				t.Fatal("unexpected callback while paused")
			case <-time.After(20 * time.Millisecond):
			}
			if err := c.SetReadEnabled(true); err != nil {
				t.Fatal(err)
			}
			if receive(t, data) != 'b' {
				t.Fatal("lost second byte")
			}
		})
	}
}

func TestNotifyWhenDrained(t *testing.T) {
	c, k, _ := scriptedConn(t, 4096)
	c.opened = true
	k.steps = []int{-1}
	calls := 0
	notify := func(conn Conn) {
		calls++
		if conn != c || conn.(StreamConn).NotifyWhenDrained(1, nil) {
			t.Fatal("unexpected drain")
		}
	}
	if c.NotifyWhenDrained(1, notify) {
		t.Fatal("empty queue")
	}
	if _, err := c.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if c.NotifyWhenDrained(4, notify) || !c.NotifyWhenDrained(3, notify) {
		t.Fatal("threshold")
	}
	c.flush()
	c.r.syncConn(c, false)
	c.r.syncConn(c, false)
	if calls != 1 {
		t.Fatalf("got %d notifications", calls)
	}
}

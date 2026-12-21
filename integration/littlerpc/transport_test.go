package ddiorpc

import (
	"net"
	"testing"
	"time"

	"github.com/nyan233/littlerpc/core/common/transport"
)

func TestRegistration(t *testing.T) {
	if transport.Manager.GetServerEngine(Network) == nil || transport.Manager.GetClientEngine(Network) == nil {
		t.Fatal("missing ddio_tcp builders")
	}
}

func TestClientEarlyReply(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		c, err := listener.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.Write([]byte("!"))
	}()
	b := transport.Manager.GetClientEngine(Network)()
	reply := make(chan any, 1)
	closed := make(chan any, 1)
	b.EventDriveInter().OnMessage(func(c transport.ConnAdapter, p []byte) {
		if string(p) != "!" {
			t.Errorf("unexpected payload %q", p)
		}
		reply <- c.Source()
	})
	b.EventDriveInter().OnClose(func(c transport.ConnAdapter, _ error) { closed <- c.Source() })
	if err := b.Client().Start(); err != nil {
		t.Fatal(err)
	}
	defer b.Client().Stop()
	c, err := b.Client().NewConn(transport.NetworkClientConfig{ServerAddr: listener.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	c.SetSource("ready")
	for _, event := range []chan any{reply, closed} {
		select {
		case v := <-event:
			if v != "ready" {
				t.Fatalf("callback before initialization: %v", v)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("missing callback")
		}
	}
}

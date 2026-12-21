package ddio

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"
)

func TestNativeTCPAddresses(t *testing.T) {
	for _, tc := range []struct{ name, listen, host string }{
		{"hostname", "127.0.0.1:0", "localhost"},
		{"ipv6", "[::1]:0", "::1"},
		{"wildcard", ":0", "127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accepted := make(chan Conn, 1)
			e, err := NewEngine(EngineConfig{
				MultiAddr: []string{tc.listen}, Reactors: 1,
				Handler: Handler{
					OnOpen: func(c Conn) {
						if c.Session() == nil {
							accepted <- c
						}
					},
					OnData: func(Conn, []byte) {},
				},
			})
			if err != nil && tc.name == "ipv6" {
				probe, probeErr := net.Listen("tcp6", tc.listen)
				if probeErr != nil {
					t.Skip(probeErr)
				}
				probe.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			port := e.Addrs()[0].(*net.TCPAddr).Port
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			c, err := e.DialWithSession(ctx, net.JoinHostPort(tc.host, strconv.Itoa(port)), "client")
			if err != nil {
				t.Fatal(err)
			}
			peer := receive(t, accepted)
			if c.LocalAddr().String() != peer.RemoteAddr().String() || c.RemoteAddr().String() != peer.LocalAddr().String() {
				t.Fatalf("dial %v -> %v, accept %v <- %v", c.LocalAddr(), c.RemoteAddr(), peer.LocalAddr(), peer.RemoteAddr())
			}
		})
	}
}

type fixedTarget int

func (f fixedTarget) Target(int, int) int { return int(f) }

func TestReactorSelection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		balance Balanced
		want    []int
	}{
		{"round-robin", nil, []int{0, 1, 2, 0, 1, 2}},
		{"custom", fixedTarget(2), []int{2, 2, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := make(chan Conn, 1)
			e := testEngine(t, EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Reactors: 3, Balance: tc.balance,
				Handler: Handler{OnOpen: func(c Conn) { opened <- c }, OnData: func(Conn, []byte) {}},
			})
			for _, want := range tc.want {
				connect(t, e)
				c := receive(t, opened).(*TCPConn)
				if c.r != e.loops[want] {
					t.Fatalf("connection %d did not go to reactor %d", c.id, want)
				}
			}
		})
	}
}

func TestInvalidTargetRejectsBeforeConnect(t *testing.T) {
	server, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client := testEngine(t, EngineConfig{Reactors: 1, Balance: fixedTarget(1), Handler: Handler{OnRead: func(Conn) {}}})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := client.Dial(ctx, server.Addr().String()); !errors.Is(err, ErrInvalidTarget) {
		t.Fatal(err)
	}
	if err := server.SetDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if peer, err := server.Accept(); err == nil {
		peer.Close()
		t.Fatal("connected before selecting a reactor")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatal(err)
	}
	if client.Stats().Connections != 0 {
		t.Fatal("registered invalid target")
	}
}

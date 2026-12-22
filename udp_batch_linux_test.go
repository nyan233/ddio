package ddio

import (
	"fmt"
	"net"
	"testing"
)

// Send from OnOpen to queue the complete burst before the first read event.
func TestUDPBurst(t *testing.T) {
	for _, backend := range []Backend{Auto, Poll} {
		for _, stopAt := range []int{4, 65} {
			t.Run(fmt.Sprintf("backend-%s/close-at-%d", backend, stopAt), func(t *testing.T) {
				var peers [2]*net.UDPConn
				for i := range peers {
					p, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
					if err != nil {
						t.Fatal(err)
					}
					defer p.Close()
					peers[i] = p
				}
				closed := make(chan struct{})
				var views []Conn
				e := testEngine(t, EngineConfig{MultiAddr: []string{"udp4://127.0.0.1:0"}, Reactors: 1, Backend: backend, Handler: Handler{
					OnOpen: func(c Conn) {
						target := c.LocalAddr().(*net.UDPAddr)
						for i := 0; i < 65; i++ {
							if _, err := peers[i%2].WriteToUDP([]byte{byte(i)}, target); err != nil {
								t.Error(err)
								c.Close()
								return
							}
						}
					},
					OnData: func(c Conn, p []byte) {
						if len(p) != 1 || int(p[0]) != len(views) {
							t.Errorf("packet %d got %v", len(views), p)
						}
						views = append(views, c)
						if len(views) == stopAt {
							c.Close()
						}
					},
					OnClose: func(Conn, error) { close(closed) },
				}})
				receive(t, closed)
				if err := e.Close(); err != nil {
					t.Fatal(err)
				}
				if len(views) != stopAt {
					t.Fatalf("got %d packets, want %d", len(views), stopAt)
				}
				for i, c := range views {
					if c.RemoteAddr().String() != peers[i%2].LocalAddr().String() {
						t.Fatalf("packet %d sender %s", i, c.RemoteAddr())
					}
				}
			})
		}
	}
}

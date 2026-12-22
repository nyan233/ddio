package ddio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestUDPListener(t *testing.T) {
	for _, backend := range []Backend{Auto, Poll} {
		t.Run(fmt.Sprint("backend-", backend), func(t *testing.T) {
			type packet struct {
				c    Conn
				data []byte
			}
			opened := make(chan Conn, 1)
			packets := make(chan packet, 4)
			closed := make(chan Conn, 1)
			e := testEngine(t, EngineConfig{
				MultiAddr: []string{"udp://127.0.0.1:0"},
				Backend:   backend, ReadBufferSize: 1,
				Handler: Handler{
					OnOpen:  func(c Conn) { c.SetSession("server"); opened <- c },
					OnData:  func(c Conn, b []byte) { packets <- packet{c, append([]byte(nil), b...)} },
					OnClose: func(c Conn, _ error) { closed <- c },
				},
			})
			server := receive(t, opened)
			if _, ok := server.(*UDPConn); !ok {
				t.Fatalf("UDP listener exposed as %T", server)
			}
			if server.RemoteAddr() != nil || server.LocalAddr().String() != e.Addrs()[0].String() {
				t.Fatal(server.LocalAddr(), server.RemoteAddr())
			}
			if _, err := server.Write(nil); !errors.Is(err, syscall.EDESTADDRREQ) {
				t.Fatal(err)
			}
			send := func(b []byte) (*net.UDPConn, Conn) {
				t.Helper()
				client, err := net.DialUDP("udp4", nil, e.Addrs()[0].(*net.UDPAddr))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { client.Close() })
				client.SetDeadline(time.Now().Add(5 * time.Second))
				if n, err := client.Write(b); err != nil || n != len(b) {
					t.Fatal(n, err)
				}
				p := receive(t, packets)
				if _, ok := p.c.(*UDPConn); !ok {
					t.Fatalf("UDP reply exposed as %T", p.c)
				}
				if !bytes.Equal(b, p.data) || p.c.ID() != server.ID() || p.c.Session() != "server" {
					t.Fatal(len(p.data), p.c.ID(), p.c.Session())
				}
				return client, p.c
			}
			a, first := send([]byte("one"))
			b, second := send(nil)
			if first.RemoteAddr().String() != a.LocalAddr().String() || second.RemoteAddr().String() != b.LocalAddr().String() {
				t.Fatal(first.RemoteAddr(), second.RemoteAddr())
			}
			if n, err := second.Write(nil); err != nil || n != 0 {
				t.Fatal(n, err)
			}
			if n, err := first.SendMsg([]byte("o"), nil, []byte("ne")); err != nil || n != 3 {
				t.Fatal(n, err)
			}
			var buf [8]byte
			if n, err := a.Read(buf[:]); err != nil || string(buf[:n]) != "one" {
				t.Fatal(n, err)
			}
			if n, err := b.Read(buf[:]); err != nil || n != 0 {
				t.Fatal(n, err)
			}
			if s := e.Stats(); s.Connections != 1 || s.WriteInterestChanges != 0 {
				t.Fatal(s)
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			if c := receive(t, closed); c != server {
				t.Fatal(c)
			}
			if _, err := second.Write(nil); !errors.Is(err, ErrConnClosed) {
				t.Fatal(err)
			}
		})
	}
}

func TestUDPDial(t *testing.T) {
	s := testEngine(t, EngineConfig{MultiAddr: []string{"udp4://127.0.0.1:0"}, Handler: Handler{
		OnRead: func(c Conn) {
			pc := c.(net.PacketConn)
			var b [2048]byte
			n, from, err := pc.ReadFrom(b[:])
			if errors.Is(err, syscall.EAGAIN) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := pc.WriteTo(b[:n], from); err != nil {
				t.Error(err)
			}
		},
		OnData: func(Conn, []byte) { t.Error("OnRead should take precedence") },
	}})
	opened := make(chan Conn, 1)
	echo := make(chan string, 3)
	client := testEngine(t, EngineConfig{Handler: Handler{
		OnOpen: func(c Conn) { opened <- c },
		OnData: func(c Conn, b []byte) { echo <- string(b) },
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := client.DialWithSession(ctx, "udp4://"+s.Addrs()[0].String(), "client")
	if err != nil {
		t.Fatal(err)
	}
	if receive(t, opened) != c || c.Session() != "client" || c.RemoteAddr().String() != s.Addrs()[0].String() {
		t.Fatal(c)
	}
	if _, err := c.(net.PacketConn).WriteTo(nil, c.RemoteAddr()); !errors.Is(err, net.ErrWriteToConnected) {
		t.Fatal(err)
	}
	for _, want := range []string{"a", "", "bc"} {
		if n, err := c.Write([]byte(want)); err != nil || n != len(want) {
			t.Fatal(n, err)
		}
		if got := receive(t, echo); got != want {
			t.Fatal(got)
		}
	}
}

func TestUDPAsyncRead(t *testing.T) {
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	deadline := time.Now().Add(5 * time.Second)
	peer.SetDeadline(deadline)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	result := make(chan dialResult, 1)
	type packet struct {
		b    string
		from net.Addr
		err  error
	}
	got := make(chan packet, 4)
	closed := make(chan error, 1)
	deferred := false
	client := testEngine(t, EngineConfig{Reactors: 1, Handler: Handler{
		OnOpen: func(c Conn) {
			if c.Session() != "initial" {
				t.Error("missing session")
			}
			c.SetSession("opened")
		},
		OnRead: func(c Conn) {
			if c.Session() != "ready" {
				t.Error("read before dial callback")
			}
			// The first readiness notification must leave the entire datagram
			// available for a later callback, including on IOCP.
			if !deferred {
				deferred = true
				return
			}
			var b [2]byte
			n, from, err := c.(*UDPConn).ReadFrom(b[:])
			if errors.Is(err, syscall.EAGAIN) {
				return
			}
			got <- packet{string(b[:n]), from, err}
		},
		OnClose: func(_ Conn, err error) { closed <- err },
	}})
	address := fmt.Sprintf("udp4://localhost:%d", peer.LocalAddr().(*net.UDPAddr).Port)
	err = client.DialAsyncWithSession(ctx, address, "initial", func(c Conn, err error) {
		if err == nil {
			if c.Session() != "opened" {
				t.Error("missing OnOpen")
			}
			c.SetSession("ready")
		}
		result <- dialResult{c, err}
	})
	if err != nil {
		t.Fatal(err)
	}
	d := receive(t, result)
	if d.err != nil {
		t.Fatal(d.err)
	}
	cancel()
	c := d.conn
	if _, err := c.CopyFrom(bytes.NewReader([]byte("bad"))); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatal(err)
	}
	if _, err := c.CopyTo(io.Discard); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatal(err)
	}
	if n, err := c.Write(make([]byte, 1<<16)); n != 0 || !errors.Is(err, syscall.EMSGSIZE) {
		t.Fatal(n, err)
	}
	parts := make([][]byte, maxVectors+1)
	for i := range parts {
		parts[i] = []byte("x")
	}
	if n, err := c.SendMsg(parts...); n != len(parts) || err != nil {
		t.Fatal(n, err)
	}
	var b [64]byte
	n, from, err := peer.ReadFromUDP(b[:])
	if err != nil || !bytes.Equal(b[:n], bytes.Join(parts, nil)) || from.String() != c.LocalAddr().String() {
		t.Fatal(n, from, err)
	}
	for _, tc := range []struct {
		payload, want string
		err           error
	}{
		{"long", "lo", io.ErrShortBuffer}, {"", "", nil}, {"ok", "ok", nil},
	} {
		if _, err := peer.WriteToUDP([]byte(tc.payload), from); err != nil {
			t.Fatal(err)
		}
		p := receive(t, got)
		if p.b != tc.want || !errors.Is(p.err, tc.err) || p.from == nil || p.from.String() != peer.LocalAddr().String() {
			t.Fatalf("packet %+v", p)
		}
	}
	if err := c.SetReadDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, closed); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}
	if s := client.Stats(); s.Connections != 0 || s.QueuedBytes != 0 || s.MappedBytes != 0 {
		t.Fatal(s)
	}
}

func TestUDPMixedListeners(t *testing.T) {
	e := testEngine(t, EngineConfig{
		Reactors: 1, MultiAddr: []string{"127.0.0.1:0", "udp://:0", "udp4://:0"}, ReadBufferSize: 1,
		Handler: Handler{OnData: func(c Conn, b []byte) {
			if c.LocalAddr().Network() == "tcp" && len(b) > 1 {
				t.Errorf("stream read size %d", len(b))
			}
			if _, err := c.Write(b); err != nil {
				t.Error(err)
			}
		}},
	})
	addrs := e.Addrs()
	if len(addrs) != 3 || addrs[0].Network() != "tcp" || addrs[1].Network() != "udp" || addrs[2].Network() != "udp" {
		t.Fatal(addrs)
	}
	for i := 1; i < len(addrs); i++ {
		addr := addrs[i].(*net.UDPAddr)
		addr.IP = net.IPv4(127, 0, 0, 1)
		if addr.String() == e.Addrs()[i].String() {
			t.Fatal("Addrs did not return a copy")
		}
		c, err := net.DialUDP("udp4", nil, addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		want := bytes.Repeat([]byte("abc"), 2048)
		if _, err := c.Write(want); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, len(want)+1)
		if n, err := c.Read(b); err != nil || !bytes.Equal(b[:n], want) {
			t.Fatal(n, err)
		}
	}
	conn := connect(t, e)
	if _, err := conn.Write([]byte("tcp")); err != nil {
		t.Fatal(err)
	}
	var b [3]byte
	if _, err := io.ReadFull(conn, b[:]); err != nil || string(b[:]) != "tcp" {
		t.Fatal(string(b[:]), err)
	}
}

func TestUDPIPv6(t *testing.T) {
	ip := &net.UDPAddr{IP: net.IPv6loopback}
	peer, err := net.ListenUDP("udp6", ip)
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer peer.Close()
	got := make(chan string, 1)
	e := testEngine(t, EngineConfig{MultiAddr: []string{"udp6://[::1]:0"}, Handler: Handler{
		OnData: func(c Conn, b []byte) {
			if c.Session() == "dial" {
				got <- string(b)
				return
			}
			if _, err := c.Write(b); err != nil {
				t.Error(err)
			}
		},
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := e.DialWithSession(ctx, "udp6://"+e.Addrs()[0].String(), "dial")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("ipv6")); err != nil {
		t.Fatal(err)
	}
	if receive(t, got) != "ipv6" {
		t.Fatal("reply mismatch")
	}
}

func TestUDPStartupRollback(t *testing.T) {
	p, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	addr := "udp4://" + p.LocalAddr().String()
	p.Close()
	cfg := EngineConfig{Reactors: 1, MultiAddr: []string{addr, addr}, Handler: Handler{OnData: func(Conn, []byte) {}}}
	if e, err := NewEngine(cfg); err == nil {
		e.Close()
		t.Fatal("duplicate bind succeeded")
	}
	cfg.MultiAddr = cfg.MultiAddr[:1]
	e := testEngine(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.Dial(ctx, addr); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, bad := range []string{"udp://invalid", "udp4://[::1]:80", "udp6://127.0.0.1:80"} {
		if c, err := e.Dial(context.Background(), bad); err == nil {
			c.Close()
			t.Fatal("accepted", bad)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Dial(context.Background(), addr); !errors.Is(err, ErrEngineClosed) {
		t.Fatal(err)
	}
}

func TestUDPHostName(t *testing.T) {
	// Listen and dial must pick the same family. A UDP dial can succeed even
	// if the other family has no listener at all.
	e := testEngine(t, EngineConfig{MultiAddr: []string{"udp://localhost:0"}, Handler: Handler{
		OnData: func(Conn, []byte) {},
	}})
	a := e.Addrs()[0].(*net.UDPAddr)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := e.Dial(ctx, fmt.Sprintf("udp://localhost:%d", a.Port))
	if err != nil {
		t.Fatal(err)
	}
	if c.RemoteAddr().String() != a.String() {
		t.Fatalf("dialed %s, listener %s", c.RemoteAddr(), a)
	}
}

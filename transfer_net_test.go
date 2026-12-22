package ddio

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// A connection wrapper can expose SyscallConn through embedding but still
// have data transformations that must run on both reads and writes.
type wrappedTCP struct{ *net.TCPConn }

func (w wrappedTCP) Read(b []byte) (int, error) {
	n, err := w.TCPConn.Read(b)
	if n > 0 {
		b[0] = 'r'
	}
	return n, err
}

func (w wrappedTCP) Write(b []byte) (int, error) {
	return w.TCPConn.Write([]byte{'w'})
}

func TestCopyWrappedNetConn(t *testing.T) {
	a, b := externalPair(t, "tcp")
	other := wrappedTCP{a.(*net.TCPConn)}
	ready := make(chan Conn, 1)
	done := make(chan error, 1)
	e := testEngine(t, EngineConfig{
		Reactors: 1, MultiAddr: []string{"127.0.0.1:0"},
		Handler: Handler{
			OnOpen: func(c Conn) { ready <- c },
			OnRead: func(c Conn) {
				_, err := c.CopyTo(other)
				c.Close()
				done <- err
			},
		},
	})
	peer := connect(t, e)
	c := receive(t, ready)
	if _, err := b.Write([]byte{'x'}); err != nil {
		t.Fatal(err)
	}
	if n, err := c.CopyFrom(other); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	var got [1]byte
	if _, err := io.ReadFull(peer, got[:]); err != nil || got[0] != 'r' {
		t.Fatal("wrapper read was bypassed", got, err)
	}
	if _, err := peer.Write([]byte{'x'}); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(b, got[:]); err != nil || got[0] != 'w' {
		t.Fatal("wrapper write was bypassed", got, err)
	}
}

// Neither side of the relay has to close its write half to finish a copy.
func TestCopyFromNetConn(t *testing.T) {
	for _, network := range []string{"tcp", "pipe"} {
		t.Run(network, func(t *testing.T) {
			_, dst, output := transferPair(t, Auto)
			src, peer := externalPair(t, network)
			if err := src.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			if n, err := dst.CopyFrom(src); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal(n, err)
			}
			if err := src.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			wrote := make(chan error, 1)
			go func() {
				_, err := peer.Write([]byte("abc"))
				wrote <- err
			}()
			limited := &io.LimitedReader{R: src, N: 1}
			if n, err := dst.CopyFrom(limited); n != 1 || err != nil || limited.N != 0 {
				t.Fatal(n, err, limited.N)
			}
			for copied := int64(1); copied < 3; {
				n, err := dst.CopyFrom(src)
				if n <= 0 || err != nil {
					t.Fatal(n, err)
				}
				copied += n
			}
			if err := receive(t, wrote); err != nil {
				t.Fatal(err)
			}
			peer.Close()
			if n, err := dst.CopyFrom(src); n != 0 || !errors.Is(err, io.EOF) {
				t.Fatal(n, err)
			}
			if _, err := dst.Write([]byte("!")); err != nil {
				t.Fatal(err)
			}
			var b [4]byte
			if _, err := io.ReadFull(output, b[:]); err != nil || string(b[:]) != "abc!" {
				t.Fatal(string(b[:]), err)
			}
		})
	}
}

func externalPair(t *testing.T, network string) (net.Conn, net.Conn) {
	t.Helper()
	var a, b net.Conn
	if network == "pipe" {
		a, b = net.Pipe()
	} else {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		a, err = net.DialTimeout("tcp4", l.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		b, err = l.Accept()
		if err != nil {
			a.Close()
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		a.Close()
		b.Close()
	})
	for _, conn := range []net.Conn{a, b} {
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	return a, b
}

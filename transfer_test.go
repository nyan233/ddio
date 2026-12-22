package ddio

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

type callbackWriter func([]byte) (int, error)

func (w callbackWriter) Write(p []byte) (int, error) { return w(p) }

type streamSource struct {
	*strings.Reader
	dst io.Writer
}

func (s *streamSource) WriteTo(dst io.Writer) (int64, error) {
	s.dst = dst
	return s.Reader.WriteTo(dst)
}

func TestCopyFromWriterTo(t *testing.T) {
	_, dst, peer := transferPair(t, Auto)
	src := &streamSource{Reader: strings.NewReader("data")}
	if n, err := dst.CopyFrom(src); n != 4 || err != nil {
		t.Fatal(n, err)
	}
	if src.dst != dst {
		t.Fatalf("WriterTo received %T, want the original %T", src.dst, dst)
	}
	var got [4]byte
	if _, err := io.ReadFull(peer, got[:]); err != nil || string(got[:]) != "data" {
		t.Fatal(string(got[:]), err)
	}
}

func TestStreamCopyRejectsDatagrams(t *testing.T) {
	_, stream, _ := transferPair(t, Auto)
	opened := make(chan Conn, 1)
	testEngine(t, EngineConfig{
		MultiAddr: []string{"udp4://127.0.0.1:0"},
		Handler: Handler{
			OnOpen: func(c Conn) { opened <- c },
			OnRead: func(Conn) {},
		},
	})
	packet := receive(t, opened)
	if _, err := stream.CopyFrom(io.LimitReader(packet, 1)); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatal(err)
	}
	if _, err := stream.CopyTo(packet); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatal(err)
	}
}

func TestCopyFromReader(t *testing.T) {
	c, k, _ := scriptedConn(t, 1024)
	src := strings.NewReader("headerbody")
	if n, err := c.CopyFrom(io.LimitReader(src, 6)); n != 6 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := c.CopyFrom(src); n != 4 || err != nil || k.String() != "headerbody" {
		t.Fatal(n, err, k.String())
	}
	if n, err := c.CopyFrom(nil); n != 0 || !errors.Is(err, syscall.EINVAL) {
		t.Fatal(n, err)
	}
	c.Close()
	src.Reset("untouched")
	if n, err := c.CopyFrom(src); n != 0 || !errors.Is(err, ErrConnClosed) || src.Len() != 9 {
		t.Fatal(n, err, src.Len())
	}
}

func TestCopyToWriter(t *testing.T) {
	var got bytes.Buffer
	ready := make(chan struct{}, 1)
	result := make(chan error, 1)
	e := testEngine(t, EngineConfig{
		Reactors: 1, MultiAddr: []string{"127.0.0.1:0"},
		Handler: Handler{OnRead: func(c Conn) {
			if got.Len() < 3 {
				if _, err := c.CopyTo(&got); err != nil && !errors.Is(err, syscall.EAGAIN) {
					c.Close()
					result <- err
				} else if got.Len() == 3 {
					ready <- struct{}{}
				}
				return
			}
			n, err := c.CopyTo(callbackWriter(func(p []byte) (int, error) {
				c.SetSession(string(p)) // foreign code can reenter the connection
				return 0, nil
			}))
			if errors.Is(err, syscall.EAGAIN) {
				return
			}
			if n != 0 || !errors.Is(err, io.ErrShortWrite) || c.Session() != "x" {
				t.Error(n, err, c.Session())
			}
			c.Close()
			result <- nil
		}},
	})
	peer := connect(t, e)
	if _, err := peer.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	receive(t, ready)
	if _, err := peer.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, result); err != nil || got.String() != "abc" {
		t.Fatal(got.String(), err)
	}
}

func transferPair(t *testing.T, backend Backend) (*Engine, Conn, net.Conn) {
	t.Helper()
	opened := make(chan Conn, 1)
	e := testEngine(t, EngineConfig{
		Backend: backend, Reactors: 1, MultiAddr: []string{"127.0.0.1:0"},
		Handler: Handler{
			OnOpen: func(c Conn) { opened <- c },
			OnRead: func(Conn) {},
		},
	})
	peer := slowPeer(t, e)
	return e, receive(t, opened), peer
}

func openTestFile(t *testing.T) *os.File {
	t.Helper()
	// Use the running test binary as a large, read-only fixture.
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestCopyFromFileFIFO(t *testing.T) {
	for _, backend := range []Backend{Auto, Poll} {
		t.Run("backend-"+string(backend), func(t *testing.T) {
			_, c, peer := transferPair(t, backend)
			f := openTestFile(t)
			const offset, count = 31, 2 << 20
			want := make([]byte, count)
			if _, err := f.ReadAt(want, offset); err != nil {
				t.Fatal(err)
			}
			if n, err := c.SendMsg([]byte("he"), nil, []byte("ad")); n != 4 || err != nil {
				t.Fatal(n, err)
			}
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			src := &io.LimitedReader{R: f, N: count}
			if n, err := c.CopyFrom(src); n != count || err != nil || src.N != 0 {
				t.Fatal(n, err, src.N)
			}
			if pos, err := f.Seek(0, io.SeekCurrent); err != nil || pos != offset+count {
				t.Fatal(pos, err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Write([]byte("tail")); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, count+8)
			if _, err := io.ReadFull(peer, got); err != nil || string(got[:4]) != "head" ||
				!bytes.Equal(got[4:4+count], want) || string(got[4+count:]) != "tail" {
				t.Fatal("file range or FIFO mismatch", err)
			}
		})
	}
}

func TestCopyFromFileEOF(t *testing.T) {
	_, c, peer := transferPair(t, Auto)
	f := openTestFile(t)
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	var want [3]byte
	if _, err := f.ReadAt(want[:], info.Size()-3); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(-3, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	src := &io.LimitedReader{R: f, N: 10}
	if n, err := c.CopyFrom(src); n != 3 || err != nil || src.N != 7 {
		t.Fatal(n, err, src.N)
	}
	if n, err := c.CopyFrom(f); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	var b [3]byte
	if _, err := io.ReadFull(peer, b[:]); err != nil || b != want {
		t.Fatal(b, err)
	}
}

func TestCopyBetweenConnections(t *testing.T) {
	for _, backend := range []Backend{Auto, Poll} {
		t.Run("backend-"+string(backend), func(t *testing.T) {
			_, dst, output := transferPair(t, backend)
			opened := make(chan Conn, 1)
			closed := make(chan error, 1)
			e := testEngine(t, EngineConfig{
				Backend: backend, Reactors: 1, MultiAddr: []string{"127.0.0.1:0"},
				Handler: Handler{
					OnOpen: func(c Conn) { opened <- c },
					OnRead: func(src Conn) {
						n, err := dst.CopyFrom(io.LimitReader(src, 4093))
						if n < 0 || n > 4093 || (err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EAGAIN)) {
							t.Error(n, err)
							src.Close()
						}
					},
					OnClose: func(_ Conn, err error) { closed <- err },
				},
			})
			input := connect(t, e)
			src := receive(t, opened)
			if n, err := dst.CopyFrom(io.LimitReader(src, 0)); n != 0 || err != nil {
				t.Fatal(n, err)
			}
			if n, err := dst.CopyTo(dst); n != 0 || !errors.Is(err, syscall.EINVAL) {
				t.Fatal(n, err)
			}
			if n, err := dst.CopyFrom(src); n != 0 || !errors.Is(err, syscall.EAGAIN) {
				t.Fatal(n, err)
			}
			want := bytes.Repeat([]byte("forward"), 24000)
			if _, err := dst.Write([]byte("<")); err != nil {
				t.Fatal(err)
			}
			if _, err := input.Write(want); err != nil {
				t.Fatal(err)
			}
			input.Close()
			if err := receive(t, closed); !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			if n, err := src.CopyTo(dst); n != 0 || !errors.Is(err, ErrConnClosed) {
				t.Fatal(n, err)
			}
			if _, err := dst.SendMsg([]byte(">"), []byte("!")); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(want)+3)
			if _, err := io.ReadFull(output, got); err != nil || got[0] != '<' ||
				!bytes.Equal(got[1:len(got)-2], want) || string(got[len(got)-2:]) != ">!" {
				t.Fatal("relay corrupted the stream", err)
			}
		})
	}
}

func TestCopyToDuplex(t *testing.T) {
	checkCopyDuplex(t, "127.0.0.1:0")
}

func checkCopyDuplex(t *testing.T, secondAddr string) {
	t.Helper()
	opened := make(chan Conn, 2)
	e := testEngine(t, EngineConfig{
		Reactors: 2, MultiAddr: []string{"127.0.0.1:0", secondAddr},
		Handler: Handler{
			OnOpen: func(c Conn) { opened <- c },
			OnRead: func(src Conn) {
				dst, _ := src.Session().(Conn)
				var err error
				if _, unix := src.(*UnixSocketConn); unix && dst != nil {
					_, err = dst.CopyFrom(src)
				} else {
					_, err = src.CopyTo(dst)
				}
				if err != nil && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
					src.Close()
				}
			},
		},
	})
	a := connect(t, e)
	left := receive(t, opened)
	addr := e.Addrs()[1]
	b, err := net.DialTimeout(addr.Network(), addr.String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	right := receive(t, opened)
	if _, err := right.CopyTo(right); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("self-copy of %T: %v", right, err)
	}
	left.SetSession(right)
	right.SetSession(left)
	first := bytes.Repeat([]byte("abc"), 8192)
	second := bytes.Repeat([]byte("xyz"), 8192)
	if _, err := a.Write(first); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(second); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(first))
	if _, err := io.ReadFull(a, got); err != nil || !bytes.Equal(got, second) {
		t.Fatal("right to left", err)
	}
	if _, err := io.ReadFull(b, got); err != nil || !bytes.Equal(got, first) {
		t.Fatal("left to right", err)
	}
}

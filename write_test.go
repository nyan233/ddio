package ddio

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"syscall"
	"testing"
)

// The only substitute is the OS send operation. Exercise the public Write
// contract and capture the exact byte stream accepted by the kernel.
type kernel struct {
	bytes.Buffer
	steps []int
	calls int
}

func (k *kernel) send(_ int, vec [][]byte) (int, error) {
	k.calls++
	p := bytes.Join(vec, nil)
	n := len(p)
	if len(k.steps) > 0 {
		n, k.steps = k.steps[0], k.steps[1:]
		switch n {
		case -1:
			return -1, syscall.EAGAIN
		case -2:
			return -1, syscall.EINTR
		case -3:
			return -1, syscall.EPIPE
		}
	}
	return k.Write(p[:n])
}

func scriptedConn(t *testing.T, limit int) (*TCPConn, *kernel, *Engine) {
	t.Helper()
	e := &Engine{cfg: EngineConfig{MaxWriteBufferSize: limit}, pool: newGlobalPool(1, spanSize*2)}
	k := &kernel{}
	r := &reactor{e: e, pool: &e.pool.locals[0], send: k.send}
	c := newTCPConn(0)
	c.r, c.update = r, syncQueued
	t.Cleanup(func() {
		c.discard()
		if err := e.pool.close(); err != nil {
			t.Error(err)
		}
	})
	return c, k, e
}

func TestPrewriteFIFO(t *testing.T) {
	for _, row := range []struct{ sent, left int }{{0, 300}, {50, 250}, {100, 200}, {150, 150}, {300, 0}} {
		t.Run(fmt.Sprint(row.sent), func(t *testing.T) {
			c, k, e := scriptedConn(t, 301)
			first := bytes.Repeat([]byte("a"), 100)
			second := bytes.Repeat([]byte("b"), 200)
			want := append(append([]byte{}, first...), second...)
			k.steps = []int{-1}
			if n, err := c.Write(first); err != nil || n != 100 {
				t.Fatal(n, err)
			}
			first[0] = '!'
			k.steps = []int{-1}
			if row.sent > 0 {
				k.steps = []int{row.sent, -1}
			}
			if n, err := c.Write(second); err != nil || n != 200 {
				t.Fatal(n, err)
			}
			second[199] = '!'
			if got := e.Stats().QueuedBytes; got != int64(row.left) {
				t.Fatalf("%d queued, want %d", got, row.left)
			}
			k.steps = nil
			c.flush()
			if !bytes.Equal(k.Bytes(), want) || e.Stats().InUseBytes != 0 {
				t.Fatal("reordered, corrupted or retained bytes")
			}
		})
	}
}

func TestSendBudgetAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		steps                []int
		wantN, calls, queued int
		wantErr              error
	}{
		{"short", []int{1, 1, 1, 1}, 6, 4, 2, nil},
		{"interrupted", []int{-2, -2, -2, -2}, 6, 4, 6, nil},
		{"blocked", []int{-1}, 6, 1, 6, nil},
		{"no-progress", []int{0}, 0, 1, 0, io.ErrNoProgress},
		{"broken", []int{2, -3}, 2, 2, 0, syscall.EPIPE},
		{"direct", nil, 6, 1, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, k, e := scriptedConn(t, 7)
			k.steps = tc.steps
			n, err := c.Write([]byte("abcdef"))
			if n != tc.wantN || !errors.Is(err, tc.wantErr) || k.calls != tc.calls || e.Stats().QueuedBytes != int64(tc.queued) {
				t.Fatal(n, err, k.calls, e.Stats())
			}
			if tc.queued == 0 && e.Stats().MappedBytes != 0 {
				t.Fatal("unexpected allocation")
			}
		})
	}
}
func TestWriteLimitClosesConnection(t *testing.T) {
	c, k, _ := scriptedConn(t, 300)
	k.steps = []int{-1, -1}
	if n, err := c.Write(make([]byte, 100)); n != 100 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := c.Write(make([]byte, 200)); n != 0 || !errors.Is(err, ErrWriteBufferFull) {
		t.Fatal(n, err)
	}
	if _, err := c.Write(nil); !errors.Is(err, ErrConnClosed) {
		t.Fatal(err)
	}
}

func TestExclusiveWriteLimit(t *testing.T) {
	for _, limit := range []int{149, 150, 151} {
		c, k, _ := scriptedConn(t, limit)
		k.steps = []int{-1, 150, -1}
		c.Write(make([]byte, 100))
		n, err := c.Write(make([]byte, 200))
		if limit == 151 {
			if err != nil || n != 200 {
				t.Fatal(n, err)
			}
		} else if n != 50 || !errors.Is(err, ErrWriteBufferFull) {
			t.Fatal(n, err)
		}
	}
}
func TestPoolFailureRollsBack(t *testing.T) {
	c, k, e := scriptedConn(t, spanSize*4)
	k.steps = []int{17, -1}
	n, err := c.Write(make([]byte, 3*spanSize))
	if n != 17 || !errors.Is(err, ErrMemoryPoolFull) || e.Stats().InUseBytes != 0 || e.Stats().QueuedBytes != 0 {
		t.Fatal(n, err, e.Stats())
	}
}

func TestVectorBudgetPreservesPrefix(t *testing.T) {
	c, k, _ := scriptedConn(t, 2*spanSize)
	var want bytes.Buffer
	for i := 0; i < maxVectors+1; i++ {
		k.steps = []int{-1}
		p := bytes.Repeat([]byte{byte(i)}, blockSize)
		want.Write(p)
		if _, err := c.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Write([]byte("last")); err != nil {
		t.Fatal(err)
	}
	want.WriteString("last")
	if !bytes.Equal(k.Bytes(), want.Bytes()) {
		t.Fatal("skipped older segments at the vector limit")
	}
}

func TestSendMsgFIFO(t *testing.T) {
	c, k, e := scriptedConn(t, 1024)
	k.steps = []int{-1}
	if _, err := c.Write([]byte("old")); err != nil {
		t.Fatal(err)
	}
	parts := [][]byte{nil, []byte("head"), {}, []byte("body"), []byte("tail")}
	k.steps = []int{5, 3, -1}
	if n, err := c.SendMsg(parts...); err != nil || n != 12 {
		t.Fatal(n, err)
	}
	if k.String() != "oldheadb" || e.Stats().QueuedBytes != 7 || string(parts[1]) != "head" || string(parts[3]) != "body" {
		t.Fatal(k.String(), e.Stats(), parts)
	}
	for _, p := range parts {
		for i := range p {
			p[i] = '!'
		}
	}
	c.flush()
	if k.String() != "oldheadbodytail" || e.Stats().InUseBytes != 0 {
		t.Fatal(k.String(), e.Stats())
	}
}

func TestSendMsgVectorLimit(t *testing.T) {
	c, k, e := scriptedConn(t, 1024)
	if n, err := c.SendMsg(nil, nil); n != 0 || err != nil || k.calls != 0 {
		t.Fatal(n, err, k.calls)
	}
	const direct = maxVectors * writeAttempts
	parts := make([][]byte, direct+3)
	for i := range parts {
		parts[i] = []byte{byte(i)}
	}
	want := bytes.Join(parts, nil)
	if n, err := c.SendMsg(parts...); n != len(want) || err != nil || k.calls != writeAttempts ||
		e.Stats().QueuedBytes != 3 || !bytes.Equal(k.Bytes(), want[:direct]) {
		t.Fatal(n, err, k.calls, e.Stats())
	}
	c.flush()
	if !bytes.Equal(k.Bytes(), want) {
		t.Fatal(k.Bytes())
	}
	k.steps = []int{1, -1}
	if n, err := c.SendMsg([]byte("a"), make([]byte, 1024)); n != 1 || !errors.Is(err, ErrWriteBufferFull) {
		t.Fatal(n, err)
	}
	if _, err := c.SendMsg(); !errors.Is(err, ErrConnClosed) {
		t.Fatal(err)
	}
}

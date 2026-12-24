package ddio

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"syscall"
	"testing"
	"time"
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

func scriptedConn(t testing.TB, limit int) (*TCPConn, *kernel, *Engine) {
	t.Helper()
	return scriptedConnWithConfig(t, EngineConfig{MaxWriteBufferSize: limit})
}

func scriptedConnWithConfig(t testing.TB, cfg EngineConfig) (*TCPConn, *kernel, *Engine) {
	t.Helper()
	cfg.Handler.OnRead = func(Conn) {}
	if err := cfg.defaults(); err != nil {
		t.Fatal(err)
	}
	e := &Engine{cfg: cfg, pool: newGlobalPool(1, spanSize*2)}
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

func TestMinWriteBufferSize(t *testing.T) {
	for _, tc := range []struct{ size, limit, payload, want int }{
		{4 << 10, 0, 1, 4 << 10},
		{32 << 10, 0, 1, 32 << 10},
		{0, 8 << 10, 1, 8 << 10},
		{32 << 10, 8 << 10, 1, 8 << 10},
		{0, 0, 17 << 10, 20 << 10},
		{0, 0, spanSize + 1, spanSize + (16 << 10)},
	} {
		cfg := EngineConfig{MinWriteBufferSize: tc.size, MaxWriteBufferSize: tc.limit}
		c, k, e := scriptedConnWithConfig(t, cfg)
		k.steps = []int{-1}
		if _, err := c.Write(make([]byte, tc.payload)); err != nil {
			t.Fatal(err)
		}
		if s := e.Stats(); s.QueuedBytes != int64(tc.payload) || s.InUseBytes != int64(tc.want) {
			t.Errorf("%+v: got %+v", tc, s)
		}
	}
	cfg := EngineConfig{MinWriteBufferSize: -1, Handler: Handler{OnRead: func(Conn) {}}}
	if err := cfg.defaults(); err == nil {
		t.Fatal("negative MinWriteBufferSize accepted")
	}
}

func TestWriteBufferGrowth(t *testing.T) {
	const size = 16 << 10
	c, k, e := scriptedConn(t, 2*spanSize)
	if _, err := c.Write([]byte("direct")); err != nil || e.Stats().MappedBytes != 0 {
		t.Fatal(err, e.Stats())
	}
	k.steps = []int{-1, -1, -1}
	if _, err := c.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if s := e.Stats(); s.QueuedBytes != 1 || s.InUseBytes != size {
		t.Fatal(s)
	}
	if _, err := c.SendMsg([]byte("b"), make([]byte, size-2)); err != nil {
		t.Fatal(err)
	}
	if s := e.Stats(); s.QueuedBytes != size || s.InUseBytes != size || c.head != c.tail {
		t.Fatal("tail was not reused", s)
	}
	if _, err := c.Write([]byte("c")); err != nil {
		t.Fatal(err)
	}
	if s := e.Stats(); s.QueuedBytes != size+1 || s.InUseBytes != 2*size {
		t.Fatal(s)
	}
	c.flush()
	if s := e.Stats(); s.QueuedBytes != 0 || s.InUseBytes != 0 {
		t.Fatal(s)
	}
}

func TestConcurrentWriteBatch(t *testing.T) {
	c, k, _ := scriptedConn(t, 1024)
	const writers = 8
	done := make(chan error, writers)
	c.mu.Lock()
	for i := 0; i < writers; i++ {
		go func() {
			_, err := c.Write([]byte("abc"))
			done <- err
		}()
	}
	// Force a burst without relying on how long a real syscall takes.
	deadline := time.Now().Add(5 * time.Second)
	for c.writeWaiters.Load() != writers && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	c.mu.Unlock()
	for i := 0; i < writers; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if c.writeWaiters.Load() != 0 || k.calls != 1 || !bytes.Equal(k.Bytes(), bytes.Repeat([]byte("abc"), writers)) {
		t.Fatal("expected one send from the last writer", k.calls, k.String())
	}
}

func TestContendedStreamWrites(t *testing.T) {
	c, k, e := scriptedConn(t, 1024)
	// Keep the reactor idle and model one more writer waiting for the lock.
	c.update = synced
	c.r.inbox = []connCommand{{}}
	c.writeWaiters.Store(1)
	first, second := []byte("one"), []byte("two")
	if n, err := c.Write(first); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := c.SendMsg(second[:1], nil, second[1:]); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	first[0], second[0] = '!', '!'
	if k.calls != 0 || e.Stats().QueuedBytes != 6 || len(c.r.inbox) != 2 || c.r.inbox[1].update != c.base() {
		t.Fatal("expected a single reactor update for the batch", k.calls, e.Stats())
	}
	// The last writer tries the whole prefix. A short send must retain the
	// remainder of the batch ahead of the last writer's bytes.
	c.writeWaiters.Store(0)
	k.steps = []int{4, -1}
	if n, err := c.Write([]byte("!")); n != 1 || err != nil || k.String() != "onet" {
		t.Fatal(n, err, k.String())
	}
	c.flush()
	if k.String() != "onetwo!" || e.Stats().InUseBytes != 0 {
		t.Fatal(k.String(), e.Stats())
	}
}

func TestContendedWriteFallback(t *testing.T) {
	t.Run("batch full", func(t *testing.T) {
		c, k, _ := scriptedConn(t, 2*writeBatch)
		c.writeWaiters.Store(1)
		if _, err := c.Write(make([]byte, writeBatch-1)); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte("!")); err != nil || k.calls != 1 || k.Len() != writeBatch {
			t.Fatal(err, k.calls, k.Len())
		}
	})
	t.Run("limit", func(t *testing.T) {
		c, k, _ := scriptedConn(t, 4)
		c.writeWaiters.Store(1)
		if _, err := c.Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		if n, err := c.Write([]byte("cd")); n != 2 || err != nil || k.calls != 1 || k.String() != "abcd" {
			t.Fatal(n, err, k.calls, k.String())
		}
	})
	t.Run("pool full", func(t *testing.T) {
		c, k, e := scriptedConn(t, 1024)
		e.pool.limit = 0
		c.writeWaiters.Store(1)
		if n, err := c.Write([]byte("ok")); n != 2 || err != nil || k.String() != "ok" {
			t.Fatal(n, err, k.String())
		}
	})
}

// Isolate the cost of queuing a burst behind a blocked socket and freeing
// its segments after delivery. No syscalls or simulated kernel copies.
func BenchmarkWriteQueue(b *testing.B) {
	for _, tc := range []struct{ count, size int }{
		{1, 64}, {16, 1024}, {64, 1024}, {1, 64 << 10},
	} {
		for _, reserve := range []int{4 << 10, 16 << 10} {
			name := fmt.Sprintf("%dx%d/reserve=%dKiB", tc.count, tc.size, reserve>>10)
			b.Run(name, func(b *testing.B) {
				benchWriteQueue(b, tc.count, tc.size, reserve)
			})
		}
	}
}

func benchWriteQueue(b *testing.B, count, size, reserve int) {
	c, _, e := scriptedConnWithConfig(b, EngineConfig{MinWriteBufferSize: reserve})
	part := make([]byte, size)
	total := count * size
	queue := func() {
		for j := 0; j < count; j++ {
			if err := c.appendLocked(buffers{part: part}, size); err != nil {
				b.Fatal(err)
			}
		}
	}
	queue()
	capacity := e.Stats().InUseBytes
	c.consume(total)
	b.SetBytes(int64(total))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		queue()
		c.consume(total)
	}
	b.ReportMetric(float64(capacity), "pool-B/burst")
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
	c, k, e := scriptedConn(t, 2*spanSize)
	var want bytes.Buffer
	for i := 0; i < maxVectors+1; i++ {
		k.steps = []int{-1}
		p := bytes.Repeat([]byte{byte(i)}, e.cfg.MinWriteBufferSize)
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

package ddio

import (
	"errors"
	"strconv"
	"sync"
	"testing"
)

// Every slot, including bit zero, must be reusable without aliasing a live run.
func TestPoolBlockReuse(t *testing.T) {
	g := newGlobalPool(1, spanSize)
	defer g.close()
	p := &g.locals[0]
	var live [spanSize / blockSize]*segment
	for i := range live {
		s, err := p.acquire(blockSize)
		if err != nil {
			t.Fatalf("block %d: %v", i, err)
		}
		live[i] = s
		s.buf[0] = byte(i)
	}
	if _, err := p.acquire(1); !errors.Is(err, ErrMemoryPoolFull) {
		t.Fatalf("full span: %v", err)
	}
	p.release(live[0])
	first, err := p.acquire(blockSize)
	if err != nil {
		t.Fatal(err)
	}
	first.buf[0] = 0xff
	for i := 1; i < len(live); i++ {
		if got := live[i].buf[0]; got != byte(i) {
			t.Fatalf("block %d overwritten with %d", i, got)
		}
		p.release(live[i])
	}
	p.release(first)
	all, err := p.acquire(spanSize)
	if err != nil || len(all.buf) != spanSize {
		t.Fatalf("could not reuse the whole span: %v", err)
	}
	p.release(all)
}

func BenchmarkPoolFIFO(b *testing.B) {
	for _, blocks := range []int{1024, 8192} {
		b.Run(strconv.Itoa(blocks), func(b *testing.B) {
			g := newGlobalPool(1, blocks*blockSize)
			p := &g.locals[0]
			q := make([]*segment, blocks*7/8)
			take := func() *segment {
				s, err := p.acquire(blockSize)
				if err != nil {
					b.Fatal(err)
				}
				return s
			}
			for i := range q {
				q[i] = take()
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				next := take()
				slot := i % len(q)
				p.release(q[slot])
				q[slot] = next
			}
			b.StopTimer()
			for _, s := range q {
				p.release(s)
			}
			if err := g.close(); err != nil {
				b.Fatal(err)
			}
		})
	}
}

func TestSpanBudgetAndTransfer(t *testing.T) {
	p := newGlobalPool(2, spanSize)
	defer p.close()
	a, b := &p.locals[0], &p.locals[1]
	one, err := a.acquire(blockSize)
	if err != nil {
		t.Fatal(err)
	}
	one.buf[0] = 42
	rest, err := a.acquire(spanSize)
	if err != nil || len(rest.buf) != 63*blockSize {
		t.Fatal("non-contiguous allocation", err)
	}
	if _, err := b.acquire(1); !errors.Is(err, ErrMemoryPoolFull) {
		t.Fatal("budget", err)
	}
	a.release(rest)
	if err := p.trim(); err != nil || one.buf[0] != 42 {
		t.Fatal("reclaimed live page", err)
	}
	a.release(one)
	all, err := b.acquire(spanSize)
	if err != nil || len(all.buf) != spanSize {
		t.Fatal("idle span unavailable", err)
	}
	b.release(all)
	if err := p.trim(); err != nil {
		t.Fatal(err)
	}
	if p.stats.reclaimed.Load() != spanSize || p.stats.inUse.Load() != 0 {
		t.Fatal("incorrect trim accounting")
	}
	if err := p.close(); err != nil || p.stats.mapped.Load() != 0 {
		t.Fatal("pool close", err)
	}
}

func TestPoolConcurrentTrim(t *testing.T) {
	g := newGlobalPool(4, 32*spanSize)
	var wg sync.WaitGroup
	for j := 0; j < 16; j++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			local := &g.locals[id%4]
			for i := 0; i < 200; i++ {
				b, err := local.acquire((i%32 + 1) * blockSize)
				if err != nil {
					t.Error(err)
					return
				}
				b.buf[0] = byte(id)
				if i%17 == 0 {
					if err := g.trim(); err != nil {
						t.Error(err)
					}
				}
				if b.buf[0] != byte(id) {
					t.Error("reclaimed active memory")
				}
				local.release(b)
			}
		}(j)
	}
	wg.Wait()
	if err := g.close(); err != nil {
		t.Fatal(err)
	}
}

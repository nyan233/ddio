package ddio

import (
	"errors"
	"sync"
	"testing"
)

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

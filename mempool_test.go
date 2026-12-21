package ddio

import (
	"fmt"
	"testing"
)

func TestStandalonePoolBoundaries(t *testing.T) {
	p := NewBufferPool(13, 7)
	if p.BlockSize() != 8192 || p.Size() != 1<<20 {
		t.Fatal("unexpected size")
	}
	b, ok := p.AllocBuffer(1)
	if !ok {
		t.Fatal("allocate one block")
	}
	b = append(b, "request"...)
	if !p.Grow(&b, 64) || string(b) != "request" || cap(b) != 64*8192 || !p.IsAlloc(b) {
		t.Fatal("grow did not preserve payload")
	}
	stale := b
	p.FreeBuffer(&b)
	if b != nil || p.IsAlloc(stale) || p.IsAlloc(make([]byte, 8192)) {
		t.Fatal("invalid ownership")
	}
	for _, n := range []int{-1, 0, 65} {
		if _, ok := p.AllocBuffer(n); ok {
			t.Fatalf("allocated %d blocks", n)
		}
	}
}

func BenchmarkPoolFIFO(b *testing.B) {
	for _, exponent := range []int{10, 13} {
		b.Run(fmt.Sprint(1<<exponent), func(b *testing.B) {
			p := NewBufferPool(12, exponent)
			q := make([][]byte, (1<<exponent)*7/8)
			for i := range q {
				q[i], _ = p.AllocBuffer(1)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				buf, ok := p.AllocBuffer(1)
				if !ok {
					b.Fatal("unexpected exhaustion")
				}
				slot := i % len(q)
				p.FreeBuffer(&q[slot])
				q[slot] = buf
			}
		})
	}
}

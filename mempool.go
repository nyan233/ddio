package ddio

import (
	"math/bits"
	"sync"
	"unsafe"
)

const (
	DEFAULT_BLOCK     = 4096
	DEFAULT_POOL_SIZE = DEFAULT_BLOCK * 8192
)

// MemoryPool preserves the standalone, fixed-size, Go-owned buffer API.
// Engine queues use recyclable, mapped spans instead (see pool.go).
type MemoryPool struct {
	mu        sync.Mutex
	block     int
	data      []byte
	free      []uint64
	available []int
	length    []uint8 // allocation length at each live head
}

// NewBufferPool takes base-2 exponents for bytes per block and number of blocks.
func NewBufferPool(block, size int) *MemoryPool {
	if block == -1 || size == -1 {
		block, size = 12, 13
	}
	if block < 0 || size < 0 || block >= 31 || size >= 31-block {
		return nil
	}
	n := 1 << size
	groups := (n + 63) / 64
	p := &MemoryPool{block: 1 << block, data: make([]byte, n<<block),
		free: make([]uint64, groups), available: make([]int, groups), length: make([]uint8, n)}
	for i := range p.free {
		p.free[i] = mask(n - i*64)
		p.available[i] = groups - 1 - i
	}
	return p
}

func mask(n int) uint64              { return (uint64(1) << n) - 1 }
func (p *MemoryPool) BlockSize() int { return p.block }
func (p *MemoryPool) Size() int      { return len(p.data) }

// AllocBuffer returns an empty slice with capacity n blocks in a single group.
func (p *MemoryPool) AllocBuffer(n int) ([]byte, bool) {
	if n < 1 || n > 64 {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.available) - 1; i >= 0; i-- {
		g := p.available[i]
		candidates := p.free[g]
		for k := 1; k < n && candidates != 0; k++ {
			candidates &= p.free[g] >> k
		}
		if candidates == 0 {
			continue
		}
		j := bits.TrailingZeros64(candidates)
		p.free[g] &^= mask(n) << j
		if p.free[g] == 0 {
			last := len(p.available) - 1
			p.available[i] = p.available[last]
			p.available = p.available[:last]
		}
		pos := g*64 + j
		p.length[pos] = uint8(n)
		start := pos * p.block
		return p.data[start : start : start+n*p.block], true
	}
	return nil, false
}

func (p *MemoryPool) position(b []byte) (int, bool) {
	if cap(b) == 0 {
		return 0, false
	}
	off := uintptr(unsafe.Pointer(&b[:1][0])) - uintptr(unsafe.Pointer(&p.data[0]))
	if off >= uintptr(len(p.data)) || off%uintptr(p.block) != 0 {
		return 0, false
	}
	i := int(off) / p.block
	return i, int(p.length[i])*p.block == cap(b)
}

func (p *MemoryPool) IsAlloc(b []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.position(b)
	return ok
}

// FreeBuffer requires the original start and capacity, and clears the caller's slice.
func (p *MemoryPool) FreeBuffer(buf *[]byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pos, ok := p.position(*buf)
	if !ok {
		panic("ddio: invalid or already freed buffer")
	}
	g := pos / 64
	if p.free[g] == 0 {
		p.available = append(p.available, g)
	}
	p.free[g] |= mask(int(p.length[pos])) << (pos % 64)
	p.length[pos] = 0
	*buf = nil
}

func (p *MemoryPool) Grow(buf *[]byte, n int) bool {
	if n <= 0 || n > 64 || !p.IsAlloc(*buf) || n*p.block < len(*buf) {
		return false
	}
	next, ok := p.AllocBuffer(n)
	if !ok {
		return false
	}
	next = append(next, (*buf)...)
	p.FreeBuffer(buf)
	*buf = next
	return true
}

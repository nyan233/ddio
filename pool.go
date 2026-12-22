package ddio

import (
	"errors"
	"math/bits"
	"sync"
)

const (
	blockSize = 4096
	spanSize  = 64 * blockSize
)

// All Go pointers stay outside the mapping. A segment owns an entire run
// until the last byte is consumed, even if the first blocks are already sent.
type segment struct {
	next       *segment
	owner      *span
	source     transferSource // non-nil for a kernel transfer instead of a pool run
	buf        []byte
	start, end int
	blocks     uint64
}

type span struct {
	data     []byte
	free     uint64
	slot     int
	cold     bool
	segments [64]segment
}

type globalPool struct {
	mu        sync.Mutex
	locals    []localPool
	all, idle []*span
	limit     int
	stats     counters
	closed    bool
}

type localPool struct {
	mu      sync.Mutex
	global  *globalPool
	partial []*span
	spare   *span
}

func newGlobalPool(n, limit int) *globalPool {
	g := &globalPool{locals: make([]localPool, n), limit: limit / spanSize}
	for i := range g.locals {
		g.locals[i].global = g
	}
	return g
}

func (p *localPool) add(s *span) {
	s.slot = len(p.partial)
	p.partial = append(p.partial, s)
}
func (p *localPool) remove(s *span) {
	last := len(p.partial) - 1
	swap := p.partial[last]
	p.partial[s.slot] = swap
	swap.slot = s.slot
	p.partial[last] = nil
	p.partial = p.partial[:last]
	s.slot = -1
}

func (p *localPool) take(size int) *segment {
	if len(p.partial) == 0 {
		if p.spare == nil {
			return nil
		}
		p.add(p.spare)
		p.spare = nil
	}
	s := p.partial[len(p.partial)-1]
	first := bits.TrailingZeros64(s.free)
	n := bits.TrailingZeros64(^(s.free >> first))
	if want := (size-1)/blockSize + 1; n > want {
		n = want
	}
	blocks := ((uint64(1) << n) - 1) << first
	s.free &^= blocks
	if s.free == 0 {
		p.remove(s)
	}
	b := &s.segments[first]
	end := (first + n) * blockSize
	*b = segment{owner: s, buf: s.data[first*blockSize : end : end], blocks: blocks}
	p.global.stats.inUse.Add(int64(len(b.buf)))
	return b
}

// acquire may return a shorter run. Callers append runs until the payload fits.
func (p *localPool) acquire(size int) (*segment, error) {
	p.mu.Lock()
	b := p.take(size)
	p.mu.Unlock()
	if b != nil {
		return b, nil
	}

	// Lock order on a miss is global -> local. Recheck after another writer
	// may have populated this reactor's cache.
	g := p.global
	g.mu.Lock()
	defer g.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if g.closed {
		return nil, ErrEngineClosed
	}
	if b = p.take(size); b != nil {
		return b, nil
	}
	s, err := g.borrow(p)
	if err != nil {
		return nil, err
	}
	s.cold = false
	p.add(s)
	return p.take(size), nil
}

func (g *globalPool) borrow(requester *localPool) (*span, error) {
	if n := len(g.idle); n > 0 {
		s := g.idle[n-1]
		g.idle = g.idle[:n-1]
		return s, nil
	}
	if len(g.all) < g.limit {
		data, err := mapSpan()
		if err != nil {
			return nil, err
		}
		s := &span{data: data, free: ^uint64(0)}
		g.all = append(g.all, s)
		g.stats.mapped.Add(spanSize)
		return s, nil
	}
	for i := range g.locals {
		other := &g.locals[i]
		if other == requester {
			continue
		}
		if s := other.detach(); s != nil {
			return s, nil
		}
	}
	return nil, ErrMemoryPoolFull
}

func (p *localPool) detach() *span {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.spare
	p.spare = nil
	return s
}

func (p *localPool) release(b *segment) {
	p.mu.Lock()
	s := b.owner
	if s.free == 0 {
		p.add(s)
	}
	s.free |= b.blocks
	p.global.stats.inUse.Add(-int64(len(b.buf)))
	*b = segment{}
	if s.free != ^uint64(0) {
		p.mu.Unlock()
		return
	}
	p.remove(s)
	spare := p.spare
	p.spare = s
	p.mu.Unlock()
	if spare != nil {
		g := p.global
		g.mu.Lock()
		g.idle = append(g.idle, spare)
		g.mu.Unlock()
	}
}

// Trim releases physical pages of wholly idle spans. Mappings stay reusable.
func (e *Engine) Trim() error { return e.pool.trim() }

func (g *globalPool) trim() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return ErrEngineClosed
	}
	for i := range g.locals {
		if s := g.locals[i].detach(); s != nil {
			g.idle = append(g.idle, s)
		}
	}
	var first error
	for _, s := range g.idle {
		if s.cold {
			continue
		}
		if err := discardSpan(s.data); err != nil {
			g.stats.trimFailures.Add(1)
			if first == nil {
				first = err
			}
			continue
		}
		s.cold = true
		g.stats.reclaimed.Add(spanSize)
	}
	return first
}

// Called after all reactors exit, so no new acquisitions or releases can race.
func (g *globalPool) close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stats.inUse.Load() != 0 {
		return errors.New("ddio: pool still in use")
	}
	g.closed = true
	var first error
	for _, s := range g.all {
		if err := unmapSpan(s.data); err != nil {
			if first == nil {
				first = err
			}
		} else {
			g.stats.mapped.Add(-spanSize)
		}
	}
	g.all, g.idle = nil, nil
	for i := range g.locals {
		g.locals[i].partial = nil
		g.locals[i].spare = nil
	}
	return first
}

package ddio

import (
	"container/heap"
	"os"
	"time"
)

// Requested times are protected by the connection lock. Only the reactor
// touches due and index. Updating a deadline never creates a stale heap entry.
type deadlines struct {
	c                *connBase
	read, write, due time.Time
	index            int
}
type timerHeap []*deadlines

func (h timerHeap) Len() int           { return len(h) }
func (h timerHeap) Less(i, j int) bool { return h[i].due.Before(h[j].due) }
func (h timerHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i]; h[i].index = i; h[j].index = j }
func (h *timerHeap) Push(x any)        { d := x.(*deadlines); d.index = len(*h); *h = append(*h, d) }
func (h *timerHeap) Pop() any {
	n := len(*h) - 1
	d := (*h)[n]
	(*h)[n] = nil
	*h = (*h)[:n]
	d.index = -1
	return d
}

func (c *connBase) SetDeadline(t time.Time) error      { return c.setDeadline(t, true, true) }
func (c *connBase) SetReadDeadline(t time.Time) error  { return c.setDeadline(t, true, false) }
func (c *connBase) SetWriteDeadline(t time.Time) error { return c.setDeadline(t, false, true) }
func (c *connBase) setDeadline(t time.Time, read, write bool) error {
	c.mu.Lock()
	defer c.unlockAndNotify()
	if c.isClosing() {
		return ErrConnClosed
	}
	if c.deadlines == nil {
		if t.IsZero() {
			return nil
		}
		c.deadlines = &deadlines{c: c, index: -1}
	}
	if read {
		c.deadlines.read = t
	}
	if write {
		c.deadlines.write = t
	}
	c.requestSyncLocked()
	return nil
}

func (r *reactor) updateTimer(c *connBase) {
	d := c.deadlines
	if d == nil {
		return
	}
	due := d.read
	if due.IsZero() || !d.write.IsZero() && d.write.Before(due) {
		due = d.write
	}
	if due.IsZero() || c.isClosing() {
		if d.index >= 0 {
			heap.Remove(&r.timers, d.index)
		}
		c.deadlines = nil
		return
	}
	d.due = due
	if d.index < 0 {
		heap.Push(&r.timers, d)
	} else {
		heap.Fix(&r.timers, d.index)
	}
}

func (r *reactor) timeout() time.Duration {
	for len(r.timers) > 0 {
		t := r.timers[0]
		if delay := time.Until(t.due); delay > 0 {
			return delay
		}
		c := t.c
		c.mu.Lock()
		r.updateTimer(c) // an extension or cancellation may already be queued
		if t.index >= 0 && time.Until(t.due) <= 0 {
			c.failLocked(os.ErrDeadlineExceeded)
			r.updateTimer(c)
		}
		c.unlockAndNotify()
	}
	return -1
}

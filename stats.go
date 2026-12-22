package ddio

import "sync/atomic"

// Stats is a point-in-time snapshot. MappedBytes includes reclaimed address
// ranges and is not the resident set size. Connections counts each open
// stream and each UDP socket, regardless of how many peers send datagrams.
type Stats struct {
	DirectWrites, BufferedWrites uint64
	Connections                  int64
	QueuedBytes                  int64
	InUseBytes                   int64
	MappedBytes                  int64
	ReclaimedBytes               int64
	TrimFailures                 int64
	WriteInterestChanges         int64
	QueuedHandlers               int64 // ready tasks across all workers, excluding running callbacks
	ParkedHandlers               int64 // reads and closes waiting for a worker queue slot
}

type counters struct {
	connections, queued, inUse, mapped, reclaimed, trimFailures, changes atomic.Int64
}

func (e *Engine) Stats() Stats {
	c := &e.pool.stats
	stats := Stats{
		Connections: c.connections.Load(), QueuedBytes: c.queued.Load(), InUseBytes: c.inUse.Load(),
		MappedBytes: c.mapped.Load(), ReclaimedBytes: c.reclaimed.Load(), TrimFailures: c.trimFailures.Load(),
		WriteInterestChanges: c.changes.Load(),
	}
	for _, r := range e.loops {
		stats.DirectWrites += r.direct.Load()
		stats.BufferedWrites += r.buffered.Load()
	}
	for i := range e.handlers {
		w := &e.handlers[i]
		stats.QueuedHandlers += int64(len(w.tasks))
		stats.ParkedHandlers += w.parked.Load()
	}
	return stats
}

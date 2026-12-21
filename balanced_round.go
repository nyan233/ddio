package ddio

import "sync/atomic"

type RoundBalanced struct{ next atomic.Uint64 }

func (*RoundBalanced) Name() string          { return "round-robin" }
func (b *RoundBalanced) Target(n, _ int) int { return int((b.next.Add(1) - 1) % uint64(n)) }

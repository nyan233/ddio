package ddio

import (
	"fmt"
	"runtime"
	"time"
)

func (cfg *EngineConfig) defaults() error {
	if cfg.Handler.OnRead == nil && cfg.Handler.OnData == nil {
		return fmt.Errorf("ddio: OnRead or OnData required")
	}
	if cfg.Reactors == 0 {
		cfg.Reactors = runtime.GOMAXPROCS(0)
		if cfg.Reactors > 64 {
			cfg.Reactors = 64
		}
	}
	if cfg.Balance == nil {
		cfg.Balance = &RoundBalanced{}
	}
	if cfg.ReadBufferSize == 0 {
		cfg.ReadBufferSize = 16 << 10
	}
	if cfg.MaxWriteBufferSize == 0 {
		cfg.MaxWriteBufferSize = 16 << 20
	}
	if cfg.PoolSize == 0 {
		cfg.PoolSize = 256 << 20
	}
	if cfg.TrimInterval == 0 {
		cfg.TrimInterval = 30 * time.Second
	}
	if cfg.Reactors < 1 || cfg.ReadBufferSize < 1 || cfg.MaxWriteBufferSize < 1 || cfg.PoolSize < spanSize {
		return fmt.Errorf("ddio: invalid reactor count or buffer size (pool requires at least %d bytes)", spanSize)
	}
	return nil
}

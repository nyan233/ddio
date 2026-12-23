package ddio

import (
	"fmt"
	"runtime"
	"time"
)

type Backend string

const (
	Auto   Backend = ""
	Epoll  Backend = "epoll"
	Kqueue Backend = "kqueue"
	Poll   Backend = "poll" // WSAPoll on Windows
	IOCP   Backend = "iocp"
)

// EngineConfig uses defaults for zero values. Without MultiAddr the engine
// can still dial outbound connections.
type EngineConfig struct {
	MultiAddr          []string // host:port or tcp://, udp://, udp4://, udp6://, unix:// addresses
	Handler            Handler
	Backend            Backend
	Reactors           int           // zero uses runtime.GOMAXPROCS(0) at engine creation
	HandlerWorkers     int           // fixed OnData/OnClose workers per engine, zero runs inline
	HandlerQueueSize   int           // ready tasks per worker, default 1024
	EpollOneShot       bool          // use LT + EPOLLONESHOT with workers, ignored by Auto on other backends
	Balance            Balanced      // nil selects round-robin by connection ID
	DisableKeepAlive   bool          // suppress TCP keepalive on accepted and dialed sockets, not Attach
	ReadBufferSize     int           // stream OnData bytes per reactor or worker (default 64 KiB), UDP can grow smaller buffers
	MinWriteBufferSize int           // minimum pool request per new Write or SendMsg segment (default 16 KiB, capped at MaxWriteBufferSize)
	MaxWriteBufferSize int           // exclusive limit on unsent payload per stream (default 16 MiB)
	PoolSize           int           // maximum mapped data capacity in bytes
	TrimInterval       time.Duration // reclaim idle spans, negative disables automatic trimming
	OnError            func(error)   // accept, registration, UDP receive and engine errors
}

func (cfg *EngineConfig) defaults() error {
	if cfg.Handler.OnRead == nil && cfg.Handler.OnData == nil {
		return fmt.Errorf("ddio: OnRead or OnData required")
	}
	if cfg.HandlerWorkers < 0 || cfg.HandlerQueueSize < 0 {
		return fmt.Errorf("ddio: negative handler worker count or queue size")
	}
	if cfg.HandlerWorkers != 0 && cfg.Handler.OnRead != nil {
		return fmt.Errorf("ddio: OnRead requires HandlerWorkers to be zero")
	}
	if cfg.EpollOneShot && (cfg.HandlerWorkers == 0 || (cfg.Backend != Auto && cfg.Backend != Epoll)) {
		return fmt.Errorf("ddio: EpollOneShot requires handler workers and Auto or Epoll")
	}
	if cfg.HandlerWorkers > 0 && cfg.HandlerQueueSize == 0 {
		cfg.HandlerQueueSize = 1024
	}
	if cfg.Reactors == 0 {
		cfg.Reactors = runtime.GOMAXPROCS(0)
	}
	if cfg.ReadBufferSize == 0 {
		cfg.ReadBufferSize = 64 << 10
	}
	if cfg.MinWriteBufferSize == 0 {
		cfg.MinWriteBufferSize = 16 << 10
	}
	if cfg.MaxWriteBufferSize == 0 {
		cfg.MaxWriteBufferSize = 16 << 20
	}
	if cfg.MinWriteBufferSize > cfg.MaxWriteBufferSize {
		cfg.MinWriteBufferSize = cfg.MaxWriteBufferSize
	}
	if cfg.PoolSize == 0 {
		cfg.PoolSize = 256 << 20
	}
	if cfg.TrimInterval == 0 {
		cfg.TrimInterval = 30 * time.Second
	}
	if cfg.Reactors < 1 || cfg.ReadBufferSize < 1 || cfg.MinWriteBufferSize < 1 || cfg.MaxWriteBufferSize < 1 || cfg.PoolSize < spanSize {
		return fmt.Errorf("ddio: invalid reactor count or buffer size (pool requires at least %d bytes)", spanSize)
	}
	return nil
}

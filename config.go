package ddio

import "time"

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
	MultiAddr          []string
	Handler            Handler
	Backend            Backend
	Reactors           int
	Balance            Balanced
	ReadBufferSize     int           // one per reactor, OnData only
	MaxWriteBufferSize int           // exclusive limit on unsent payload per connection
	PoolSize           int           // maximum mapped data capacity in bytes
	TrimInterval       time.Duration // reclaim idle spans, negative disables automatic trimming
	OnError            func(error)   // accept, registration and engine errors
}

package ddio

import (
	"errors"
	"net"
)

var (
	ErrConnClosed         = net.ErrClosed
	ErrEngineClosed       = errors.New("ddio: engine closed")
	ErrWriteBufferFull    = errors.New("ddio: write buffer limit reached")
	ErrMemoryPoolFull     = errors.New("ddio: pool capacity exhausted")
	ErrBackendUnavailable = errors.New("ddio: backend unavailable")
	ErrInvalidTarget      = errors.New("ddio: invalid reactor index")
)

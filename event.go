package ddio

import (
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
)

const batchSize = 256

// Only wake is called from another thread. ID zero is reserved for wakeups.
type poller interface {
	name() Backend
	add(fd int, id uint64) error
	// connect registers a pending socket. Only finishConnect enables reads.
	connect(fd int, id uint64, peer sock.Addr) error
	finishConnect(fd int, id uint64) error
	setWrite(c *streamConn, on bool) error
	remove(fd int)
	wait([]event, time.Duration) (int, error)
	wake() error
	close()
}

// Completion backends rearm after the callback has consumed data. Level-
// triggered backends need no extra syscall.
type readArmer interface {
	addPacket(fd int, id uint64) error
	armRead(fd int, id uint64, packet bool) error
}

type event struct {
	id          uint64
	read, write bool
	err         error
}

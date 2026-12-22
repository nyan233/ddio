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
	// Workers pause read interest until the callback has returned.
	setRead(reactorConn, bool) error
	setWrite(c *streamConn, on bool) error
	remove(fd int)
	wait([]event, time.Duration) (int, error)
	wake() error
	close()
}

// Inline callbacks only need explicit rearming on completion backends.
// In worker mode all backends resume reads through setRead.
type readArmer interface {
	addPacket(fd int, id uint64) error
	armRead(fd int, id uint64, packet bool) error
}

type event struct {
	id          uint64
	read, write bool
	rearm       bool // delivery disabled both interests (epoll one-shot)
	err         error
}

func watchingWrite(conn reactorConn) bool {
	s, ok := conn.(streamSocket)
	return ok && s.stream().watching
}

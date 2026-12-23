package ddio

import (
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
)

const batchSize = 256

// Only wake is called from another thread. Readiness is dispatched by fd.
// Completion backends must discard operations for retired sockets before
// returning an fd, since their notifications can outlive the registration.
type poller interface {
	name() Backend
	add(*connBase) error
	// connect registers a pending socket. Only finishConnect enables reads.
	connect(*connBase, sock.Addr) error
	finishConnect(*connBase) error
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
	addPacket(*connBase) error
	armRead(c *connBase, packet bool) error
}

type event struct {
	fd          int
	read, write bool
	rearm       bool // delivery disabled both interests (epoll one-shot)
	err         error
}

func watchingWrite(conn reactorConn) bool {
	s, ok := conn.(streamSocket)
	return ok && s.stream().watching
}

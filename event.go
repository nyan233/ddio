package ddio

import "time"

// Only wake is called from another thread. ID zero is reserved for wakeups.
type poller interface {
	name() Backend
	add(fd int, id uint64) error
	setWrite(c *TCPConn, on bool) error
	remove(fd int)
	wait([]event, time.Duration) (int, error)
	wake() error
	close()
}

type event struct {
	id          uint64
	read, write bool
	completed   int
	err         error
}

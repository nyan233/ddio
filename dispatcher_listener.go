package ddio

import (
	"errors"
	"net"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
)

func (cfg *EngineConfig) connected(fd int, peer sock.Addr) (streamSocket, error) {
	local, remote, err := sock.Endpoints(fd, peer)
	if err != nil {
		sock.Close(fd)
		return nil, err
	}
	var c streamSocket
	if _, ok := local.(*sock.UnixAddr); ok {
		c = newUnixSocketConn(fd)
	} else {
		c = newTCPConn(fd)
	}
	c.setEndpoints(local, remote, cfg)
	return c, nil
}

func (e *Engine) acceptLoop(l *listener) {
	defer e.workers.Done()
	for {
		s, err := l.accept()
		if err != nil {
			if e.ctx.Err() != nil {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Temporary() {
				e.report(err)
				select {
				case <-e.ctx.Done():
					return
				case <-time.After(20 * time.Millisecond):
					continue
				}
			}
			e.stop(err)
			return
		}
		if err = e.register(s, nil, nil); err != nil && e.ctx.Err() == nil {
			e.report(err)
		}
	}
}

func (e *Engine) register(conn reactorConn, session any, dial *dialAttempt) error {
	c := conn.base()
	if err := e.assign(c, session, dial); err != nil {
		return err
	}
	if !c.r.enqueue(connCommand{conn: conn}) {
		sock.Close(c.fd)
		return ErrEngineClosed
	}
	return nil
}

// Assign each descriptor to exactly one reactor before publishing it.
func (e *Engine) assign(c *connBase, session any, dial *dialAttempt) error {
	id := e.next.Add(1)
	target := int((id - 1) % uint64(len(e.loops)))
	if b := e.cfg.Balance; b != nil {
		e.balanceMu.Lock()
		target = b.Target(len(e.loops), c.fd)
		e.balanceMu.Unlock()
		if target < 0 || target >= len(e.loops) {
			sock.Close(c.fd)
			return ErrInvalidTarget
		}
	}
	c.r, c.id = e.loops[target], id
	if session != nil {
		c.session.Store(session)
	}
	c.dial, c.update = dial, syncQueued
	return nil
}

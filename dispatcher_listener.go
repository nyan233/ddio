package ddio

import (
	"errors"
	"net"
	"net/netip"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
)

func (l *tcpListener) Addr() net.Addr { return net.TCPAddrFromAddrPort(l.addr) }

type socket struct {
	fd            int
	local, remote netip.AddrPort
}

func (cfg *EngineConfig) connected(fd int, peer sock.Addr) (socket, error) {
	s := socket{fd: fd}
	if err := cfg.configure(&s, peer); err != nil {
		sock.Close(fd)
		return socket{}, err
	}
	return s, nil
}

func (cfg *EngineConfig) configure(s *socket, peer sock.Addr) error {
	local, remote, err := sock.Endpoints(s.fd, peer)
	if err != nil {
		return err
	}
	s.local, s.remote = local, remote
	sock.ConfigureTCP(s.fd, cfg.DisableKeepAlive)
	return nil
}

func (e *Engine) acceptLoop(l *tcpListener) {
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

func (e *Engine) register(s socket, session any, dial *dialAttempt) error {
	id := e.next.Add(1)
	target := int((id - 1) % uint64(len(e.loops)))
	if b := e.cfg.Balance; b != nil {
		e.balanceMu.Lock()
		target = b.Target(len(e.loops), s.fd)
		e.balanceMu.Unlock()
		if target < 0 || target >= len(e.loops) {
			sock.Close(s.fd)
			return ErrInvalidTarget
		}
	}
	r := e.loops[target]
	c := &TCPConn{socket: s, r: r, id: id, session: session, dial: dial, dirty: true}
	if !r.enqueue(c) {
		sock.Close(s.fd)
		return ErrEngineClosed
	}
	return nil
}

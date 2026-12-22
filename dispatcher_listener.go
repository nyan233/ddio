package ddio

import (
	"errors"
	"net"
	"net/netip"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
)

type socket struct {
	fd int
	// Group the ports to avoid padding each AddrPort. Only Unix and UDP
	// allocate additional state, keeping the per-TCP-connection footprint flat.
	localIP, remoteIP     netip.Addr
	localPort, remotePort uint16
	extra                 *socketExtra
}

type socketExtra struct {
	local, remote string // Unix paths
	udp           *UDPConn
}

func (c *TCPConn) udp() *UDPConn {
	if c.extra == nil {
		return nil
	}
	return c.extra.udp
}

func (c *TCPConn) publicConn() Conn {
	if u := c.udp(); u != nil {
		return u
	}
	return c
}

func (s *socket) setIPAddrs(local, remote netip.AddrPort) {
	s.localIP, s.remoteIP = local.Addr(), remote.Addr()
	s.localPort, s.remotePort = local.Port(), remote.Port()
}

func unixAddr(name string) *net.UnixAddr {
	return &net.UnixAddr{Net: "unix", Name: name}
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
	if a, ok := local.(*sock.UnixAddr); ok {
		s.extra = &socketExtra{local: a.Name, remote: remote.(*sock.UnixAddr).Name}
		return nil
	}
	s.setIPAddrs(sock.AddrPort(local), sock.AddrPort(remote))
	sock.ConfigureTCP(s.fd, cfg.DisableKeepAlive)
	return nil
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

func (e *Engine) register(s socket, session any, dial *dialAttempt) error {
	c, err := e.newConn(s, session, dial)
	if err != nil {
		return err
	}
	if !c.r.enqueue(c) {
		sock.Close(s.fd)
		return ErrEngineClosed
	}
	return nil
}

func (e *Engine) newConn(s socket, session any, dial *dialAttempt) (*TCPConn, error) {
	id := e.next.Add(1)
	target := int((id - 1) % uint64(len(e.loops)))
	if b := e.cfg.Balance; b != nil {
		e.balanceMu.Lock()
		target = b.Target(len(e.loops), s.fd)
		e.balanceMu.Unlock()
		if target < 0 || target >= len(e.loops) {
			sock.Close(s.fd)
			return nil, ErrInvalidTarget
		}
	}
	r := e.loops[target]
	c := &TCPConn{socket: s, r: r, id: id, session: session, dial: dial, dirty: true}
	if u := c.udp(); u != nil {
		u.c = c
	}
	return c, nil
}

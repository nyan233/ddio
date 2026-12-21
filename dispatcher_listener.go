package ddio

import (
	"context"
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

// Both Accept and Dial hand ownership of the original socket to the reactor.
func (cfg *EngineConfig) connected(fd int, peer sock.Addr) (socket, error) {
	local, remote, err := sock.Endpoints(fd, peer)
	if err != nil {
		sock.Close(fd)
		return socket{}, err
	}
	sock.ConfigureTCP(fd, cfg.DisableKeepAlive)
	return socket{fd: fd, local: local, remote: remote}, nil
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
		if _, err = e.register(s, nil, nil); err != nil && e.ctx.Err() == nil {
			e.report(err)
		}
	}
}

func (e *Engine) register(s socket, session any, ready chan error) (*TCPConn, error) {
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
	c := &TCPConn{socket: s, r: r, id: id, session: session, ready: ready, dirty: true}
	if !r.enqueue(c) {
		sock.Close(s.fd)
		return nil, ErrEngineClosed
	}
	return c, nil
}

// Dial establishes a connection and waits for OnOpen. Do not call it
// synchronously from a callback running on this engine.
func (e *Engine) Dial(ctx context.Context, address string) (Conn, error) {
	return e.DialWithSession(ctx, address, nil)
}

// DialWithSession installs session before OnOpen and the first read.
func (e *Engine) DialWithSession(ctx context.Context, address string, session any) (Conn, error) {
	addr, err := tcpAddress(address)
	if err != nil {
		return nil, err
	}
	if e.ctx.Err() != nil {
		return nil, ErrEngineClosed
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
		case <-e.ctx.Done():
			cancel()
		}
	}()
	s, err := e.cfg.dialSocket(ctx, addr)
	if err != nil {
		return nil, err
	}
	return e.attach(ctx, s, session)
}

func (e *Engine) attach(ctx context.Context, s socket, session any) (Conn, error) {
	done := make(chan error, 1)
	c, err := e.register(s, session, done)
	if err != nil {
		return nil, err
	}
	select {
	case err = <-done:
		if err != nil {
			return nil, err
		}
		return c, nil
	case <-ctx.Done():
		c.terminate(ctx.Err())
		return nil, ctx.Err()
	case <-e.ctx.Done():
		c.terminate(ErrEngineClosed)
		return nil, ErrEngineClosed
	}
}

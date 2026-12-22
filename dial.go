package ddio

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"

	sock "github.com/nyan233/ddio/internal/socket"
)

// Dial accepts the same addresses as EngineConfig.MultiAddr.
// It waits for the reactor to establish the connection and run OnOpen.
// A UDP dial sets the default peer without verifying its reachability.
// Use DialAsync inside callbacks on this engine.
func (e *Engine) Dial(ctx context.Context, address string) (Conn, error) {
	return e.DialWithSession(ctx, address, nil)
}

// DialWithSession installs session before OnOpen and the first read.
func (e *Engine) DialWithSession(ctx context.Context, address string, session any) (Conn, error) {
	return e.waitDial(ctx, func(done func(Conn, error)) error {
		return e.DialAsyncWithSession(ctx, address, session, done)
	})
}

// DialAsync submits a dial without waiting for DNS or the handshake.
// A non-nil return means the request was rejected and done will not run.
// Otherwise done runs exactly once, with either (conn, nil) after OnOpen
// and before the first read, or (nil, err). Like Handler, done must not block.
// Canceling ctx after success does not close the connection.
func (e *Engine) DialAsync(ctx context.Context, address string, done func(Conn, error)) error {
	return e.DialAsyncWithSession(ctx, address, nil, done)
}

// DialAsyncWithSession is DialAsync with session installed before OnOpen.
func (e *Engine) DialAsyncWithSession(ctx context.Context, address string, session any, done func(Conn, error)) error {
	if done == nil {
		return errors.New("ddio: dial callback required")
	}
	network, addr, err := parseAddress(address)
	if err != nil {
		return err
	}
	if e.ctx.Err() != nil {
		return ErrEngineClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if network == "unix" {
		return e.submitUnixDial(addr, session, &dialAttempt{ctx: ctx, done: done})
	}
	if target, err := netip.ParseAddrPort(addr); err == nil && (network != "tcp" || target.Addr() != netip.IPv6Unspecified()) {
		d := &dialAttempt{ctx: ctx, done: done}
		if network != "tcp" {
			return e.submitUDPDial(network, target, session, d)
		}
		return e.submitDial(target, session, d)
	}

	// Name and service resolution can block. Only these requests need a
	// worker, and shutdown must account for it before waiting on workers.
	e.lookupMu.Lock()
	defer e.lookupMu.Unlock()
	if e.ctx.Err() != nil {
		return ErrEngineClosed
	}
	e.workers.Add(1)
	go e.resolveDial(ctx, network, addr, session, done)
	return nil
}

// A dialAttempt is owned by its reactor after submission. Attached sockets
// and connected UDP sockets need open notification but no stream handshake.
type dialAttempt struct {
	ctx  context.Context
	peer sock.Addr
	done func(Conn, error)
	stop func() bool
	race *dialRace
}

// Only one address may reach OnOpen, even when the two families complete
// simultaneously on different reactors.
type dialRace struct {
	won    atomic.Bool
	cancel context.CancelFunc
	done   func(Conn, error)
}

func (d *dialAttempt) claim() error {
	if err := d.ctx.Err(); err != nil {
		return err
	}
	if d.race != nil {
		if !d.race.won.CompareAndSwap(false, true) {
			return context.Canceled
		}
		d.done = d.race.done
		d.race.cancel()
	}
	return nil
}

func (e *Engine) submitDial(target netip.AddrPort, session any, d *dialAttempt) error {
	family, peer, err := sock.Target(target)
	if err != nil {
		return dialError(net.TCPAddrFromAddrPort(target), err)
	}
	fd, err := sock.TCPSocket(family)
	if err != nil {
		return dialError(net.TCPAddrFromAddrPort(target), err)
	}
	d.peer = peer
	return e.register(newTCPConn(fd), session, d)
}

func dialError(target net.Addr, err error) error {
	return &net.OpError{Op: "dial", Net: target.Network(), Addr: target, Err: err}
}

func (d *dialAttempt) dialError(err error) error {
	if a, ok := d.peer.(*sock.UnixAddr); ok {
		return dialError(unixAddr(a.Name), err)
	}
	return dialError(net.TCPAddrFromAddrPort(sock.AddrPort(d.peer)), err)
}

// Keep cancellation prompt even if a handler is still inside OnOpen. If
// cancellation wins the race, a late successful connection has no owner.
func (e *Engine) waitDial(ctx context.Context, submit func(func(Conn, error)) error) (Conn, error) {
	var once sync.Once
	var conn Conn
	var err error
	ready := make(chan struct{})
	complete := func(c Conn, cause error) {
		once.Do(func() {
			conn, err = c, cause
			close(ready)
		})
		if c != nil && conn == nil {
			c.Close()
		}
	}
	if err := submit(complete); err != nil {
		return nil, err
	}
	select {
	case <-ready:
	case <-ctx.Done():
		complete(nil, ctx.Err())
	case <-e.ctx.Done():
		complete(nil, ErrEngineClosed)
	}
	return conn, err
}

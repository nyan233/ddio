package ddio

import sock "github.com/nyan233/ddio/internal/socket"

// openConn runs on the owning reactor. A pending dial has an ID in conns
// so that late events cannot match a reused fd, but is not yet visible to
// handlers or Stats. The inbox delivers both the initial request and cancel.
func (r *reactor) openConn(conn reactorConn, stop bool, err error) {
	c := conn.base()
	c.mu.Lock()
	if c.state.Load() == retired {
		c.mu.Unlock()
		return
	}
	d := c.dial
	outbound := d != nil && d.peer != nil
	registered := r.conns[c.id] == conn
	switch {
	case stop || r.e.ctx.Err() != nil:
		err = ErrEngineClosed
	case d != nil && d.ctx.Err() != nil:
		err = d.ctx.Err()
	case !outbound:
		if !registered {
			err = r.addRead(conn)
			registered = err == nil
		}
	case !registered:
		if err = r.p.connect(c.fd, c.id, d.peer); err == nil {
			r.conns[c.id] = conn
			c.update = synced
			if d.ctx.Done() != nil {
				d.stop = onCancel(d.ctx, c.wakeDial)
			}
			c.mu.Unlock()
			return
		}
		err = d.dialError(err)
	default:
		if err == nil {
			err = r.p.finishConnect(c.fd, c.id)
			if err == sock.ErrConnectPending {
				c.mu.Unlock()
				return
			}
		}
		if err == nil {
			var local, remote sock.Addr
			local, remote, err = sock.Endpoints(c.fd, nil)
			if err == nil {
				conn.(streamSocket).setEndpoints(local, remote, &r.e.cfg)
			}
		}
		if err != nil {
			err = d.dialError(err)
		}
	}

	if d != nil {
		if d.stop != nil {
			d.stop()
		}
		if err == nil {
			err = d.claim()
		}
		c.dial = nil
	}
	c.update = synced
	if err != nil {
		if registered {
			r.p.remove(c.fd)
			delete(r.conns, c.id)
		}
		sock.Close(c.fd)
		c.mu.Unlock()
		c.finish()
		if d != nil {
			d.done(nil, err)
		} else if err != ErrEngineClosed {
			r.e.report(err)
		}
		return
	}
	c.opened = true
	if !outbound {
		r.conns[c.id] = conn
	}
	r.pool.global.stats.connections.Add(1)
	c.mu.Unlock()

	if onOpen := r.e.cfg.Handler.OnOpen; onOpen != nil {
		onOpen(conn)
	}
	if d != nil {
		if c.isClosing() {
			d.done(nil, ErrConnClosed)
		} else {
			d.done(conn, nil)
		}
	}
}

// Only the owning reactor may unregister or close the socket. A cancellation
// already in flight after the dial completes must not close a live connection.
func (c *connBase) wakeDial() {
	c.mu.Lock()
	if c.dial != nil {
		c.requestSyncLocked()
	}
	c.unlockAndNotify()
}

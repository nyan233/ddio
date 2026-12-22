package ddio

import sock "github.com/nyan233/ddio/internal/socket"

// openConn runs on the owning reactor. A pending dial has an ID in conns
// so that late events cannot match a reused fd, but is not yet visible to
// handlers or Stats. The inbox delivers both the initial request and cancel.
func (r *reactor) openConn(c *TCPConn, stop bool, err error) {
	c.mu.Lock()
	if c.finished {
		c.mu.Unlock()
		return
	}
	d := c.dial
	outbound := d != nil && d.peer != nil
	registered := r.conns[c.id] == c
	switch {
	case stop || r.e.ctx.Err() != nil:
		err = ErrEngineClosed
	case d != nil && d.ctx.Err() != nil:
		err = d.ctx.Err()
	case !outbound:
		if !registered {
			err = r.addRead(c)
			registered = err == nil
		}
	case !registered:
		if err = r.p.connect(c.fd, c.id, d.peer); err == nil {
			r.conns[c.id] = c
			c.dirty = false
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
			err = r.e.cfg.configure(&c.socket, nil)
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
	c.dirty = false
	if err != nil {
		if registered {
			r.p.remove(c.fd)
			delete(r.conns, c.id)
		}
		sock.Close(c.fd)
		c.finished = true
		c.session = nil
		c.mu.Unlock()
		if d != nil {
			d.done(nil, err)
		} else if err != ErrEngineClosed {
			r.e.report(err)
		}
		return
	}
	c.opened = true
	if !outbound {
		r.conns[c.id] = c
	}
	r.pool.global.stats.connections.Add(1)
	c.mu.Unlock()

	if onOpen := r.e.cfg.Handler.OnOpen; onOpen != nil {
		onOpen(c.publicConn())
	}
	if d != nil {
		if c.isClosing() {
			d.done(nil, ErrConnClosed)
		} else {
			d.done(c.publicConn(), nil)
		}
	}
}

// Only the owning reactor may unregister or close the socket. A cancellation
// already in flight after the dial completes must not close a live connection.
func (c *TCPConn) wakeDial() {
	c.mu.Lock()
	if c.dial != nil {
		c.notifyLocked()
	}
	c.mu.Unlock()
}

package http

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nyan233/ddio"
)

// ReverseProxy optionally forwards requests without building a net/http
// request or starting a handler goroutine. Only return trusted addresses.
type ReverseProxy struct {
	Target string // TCP address or unix:// path
	// Route runs on the reactor and must not block. It takes precedence
	// over Target. An empty result selects the local handler, or 404 if unset.
	Route           func(*Header) string
	HighWaterBytes  int           // pause reads at this queue size, default 64 KiB
	MaxIdleConns    int           // across all targets, default 128, negative disables reuse
	DialTimeout     time.Duration // default 5s
	IdleConnTimeout time.Duration // default 30s
}

func (p *ReverseProxy) defaults(maxWrite int) error {
	if p.Route == nil && p.Target == "" || !streamAddress(p.Target) {
		return errors.New("ddio/http: reverse proxy requires a stream target or route")
	}
	if p.HighWaterBytes == 0 {
		p.HighWaterBytes = 64 << 10
	}
	if p.MaxIdleConns == 0 {
		p.MaxIdleConns = 128
	}
	if p.DialTimeout == 0 {
		p.DialTimeout = 5 * time.Second
	}
	if p.IdleConnTimeout == 0 {
		p.IdleConnTimeout = 30 * time.Second
	}
	if p.HighWaterBytes < 1 || p.DialTimeout < 0 || p.IdleConnTimeout < 0 {
		return errors.New("ddio/http: invalid proxy limit or timeout")
	}
	if maxWrite > 0 && p.HighWaterBytes >= maxWrite {
		return errors.New("ddio/http: high water must be below MaxWriteBufferSize")
	}
	return nil
}

func (p *ReverseProxy) target(h *Header) string {
	if p == nil {
		return ""
	}
	if p.Route != nil {
		return p.Route(h)
	}
	return p.Target
}

// The pool is keyed by trusted route, never by the incoming Host. Only
// idle transitions need this lock. Active body transfers use the client lock.
type idlePool struct {
	mu     sync.Mutex
	byAddr map[string][]*upstream
	count  int
}

type upstream struct {
	conn  ddio.StreamConn
	addr  string
	owner atomic.Pointer[client]
	index int // idle slice index under idlePool.mu, -1 when checked out
}

func (p *idlePool) remove(u *upstream) {
	list := p.byAddr[u.addr]
	last := len(list) - 1
	list[u.index] = list[last]
	list[u.index].index = u.index
	list[last] = nil
	u.index = -1
	if last == 0 {
		delete(p.byAddr, u.addr)
	} else {
		p.byAddr[u.addr] = list[:last]
	}
	p.count--
}

func (s *client) checkout(addr string) *upstream {
	p := &s.srv.idle
	for {
		p.mu.Lock()
		list := p.byAddr[addr]
		if len(list) == 0 {
			p.mu.Unlock()
			return nil
		}
		u := list[len(list)-1]
		p.remove(u)
		u.owner.Store(s)
		p.mu.Unlock()
		if u.conn.SetDeadline(time.Time{}) == nil {
			s.srv.reused.Add(1)
			return u
		}
		u.owner.Store(nil)
	}
}

func (srv *Server) recycle(u *upstream) {
	// The upstream's reactor is still in OnRead, so it cannot deliver
	// OnClose until we return. Keep poller wakeups out of the pool lock.
	if srv.cfg.Proxy.MaxIdleConns < 0 || u.conn.SetDeadline(time.Now().Add(srv.cfg.Proxy.IdleConnTimeout)) != nil {
		u.owner.Store(nil)
		u.conn.Close()
		return
	}
	p := &srv.idle
	p.mu.Lock()
	u.owner.Store(nil)
	if p.count >= srv.cfg.Proxy.MaxIdleConns {
		p.mu.Unlock()
		u.conn.Close()
		return
	}
	if p.byAddr == nil {
		p.byAddr = make(map[string][]*upstream)
	}
	u.index = len(p.byAddr[u.addr])
	p.byAddr[u.addr] = append(p.byAddr[u.addr], u)
	p.count++
	p.mu.Unlock()
}

// lockOwner returns a locked client. An idle socket becoming readable
// means EOF or unsolicited data. Remove it before another request can use it.
func (srv *Server) lockOwner(u *upstream) *client {
	for {
		s := u.owner.Load()
		if s == nil {
			p := &srv.idle
			p.mu.Lock()
			if u.owner.Load() != nil {
				p.mu.Unlock()
				continue
			}
			if u.index >= 0 {
				p.remove(u)
			}
			p.mu.Unlock()
			u.conn.Close()
			return nil
		}
		s.mu.Lock()
		if s.x != nil && s.x.up == u && u.owner.Load() == s {
			return s
		}
		s.mu.Unlock()
		if u.owner.Load() == s {
			return nil
		}
	}
}

func (s *client) dial(addr string) {
	srv, x := s.srv, s.x
	u := &upstream{addr: addr, index: -1}
	u.owner.Store(s)
	x.up = u
	ctx, cancel := context.WithTimeout(context.Background(), srv.cfg.Proxy.DialTimeout)
	x.cancel = cancel
	srv.dials.Add(1)
	<-srv.ready // a listener can accept before NewEngine returns
	err := srv.engine.DialAsyncWithSession(ctx, addr, u, func(c ddio.Conn, err error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.x == nil || s.x.up != u {
			if c != nil {
				c.Close()
			}
			return
		}
		s.x.cancel()
		s.x.cancel = nil
		if err != nil {
			s.fail(upstreamError)
			return
		}
		u.conn = c.(ddio.StreamConn)
		w := takeWork()
		defer putWork(w)
		w.owned = true
		head, data := s.x.head, s.x.saved
		s.x.head, s.x.saved = nil, nil
		s.sendRequest(w, head, data)
	})
	if err != nil {
		s.fail(upstreamError)
	}
}

// Package ddiorpc registers a plain TCP transport for LittleRPC.
// Import this module for side effects and select "ddio_tcp" at either end.
package ddiorpc

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nyan233/ddio"
	"github.com/nyan233/littlerpc/core/common/transport"
)

const Network = "ddio_tcp"

func init() {
	transport.Manager.RegisterServerEngine(Network, func(cfg transport.NetworkServerConfig) transport.ServerBuilder {
		return &builder{server: true, cfg: cfg}
	})
	transport.Manager.RegisterClientEngine(Network, func() transport.ClientBuilder { return &builder{} })
}

type builder struct {
	server     bool
	cfg        transport.NetworkServerConfig
	mu         sync.Mutex
	engine     *ddio.Engine
	open, read func(transport.ConnAdapter)
	data       func(transport.ConnAdapter, []byte)
	close      func(transport.ConnAdapter, error)
}

func (b *builder) Server() transport.ServerEngine                  { return b }
func (b *builder) Client() transport.ClientEngine                  { return b }
func (b *builder) EventDriveInter() transport.EventDriveInter      { return b }
func (b *builder) OnOpen(f func(transport.ConnAdapter))            { b.open = f }
func (b *builder) OnRead(f func(transport.ConnAdapter))            { b.read = f }
func (b *builder) OnMessage(f func(transport.ConnAdapter, []byte)) { b.data = f }
func (b *builder) OnClose(f func(transport.ConnAdapter, error))    { b.close = f }

type adapter struct {
	ddio.Conn
	mu     sync.Mutex
	source any
	ready  atomic.Bool
}

func (a *adapter) SetSource(s any) {
	a.mu.Lock()
	a.source = s
	a.mu.Unlock()
	a.ready.Store(true)
}
func (a *adapter) Source() any { a.mu.Lock(); defer a.mu.Unlock(); return a.source }
func (a *adapter) Write(p []byte) (int, error) {
	// A transport-only caller may write without attaching RPC state.
	a.ready.Store(true)
	return a.Conn.Write(p)
}

func (b *builder) Start() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.engine != nil {
		return errors.New("ddio_tcp: already running")
	}
	if len(b.cfg.TLSPubPem) > 0 {
		return errors.New("ddio_tcp: TLS unsupported")
	}
	if b.read == nil && b.data == nil {
		return errors.New("ddio_tcp: missing read handler")
	}
	h := ddio.Handler{
		OnOpen: func(c ddio.Conn) {
			a, ok := c.Session().(*adapter)
			if !ok {
				a = &adapter{}
				a.ready.Store(true)
				c.SetSession(a)
			}
			a.Conn = c
			if b.open != nil {
				b.open(a)
			}
		},
		OnClose: func(c ddio.Conn, err error) {
			if b.close != nil {
				b.close(c.Session().(*adapter), err)
			}
		},
	}
	if b.server && b.read == nil {
		h.OnData = func(c ddio.Conn, p []byte) { b.data(c.Session().(*adapter), p) }
	} else {
		h.OnRead = b.handleRead
	}
	e, err := ddio.NewEngine(ddio.EngineConfig{MultiAddr: b.cfg.Addrs, Handler: h,
		ReadBufferSize: transport.ReadBufferSize, MaxWriteBufferSize: transport.MaxWriteBufferSize})
	if err != nil {
		return err
	}
	b.engine = e
	return nil
}

var messages = sync.Pool{New: func() any { return new([transport.ReadBufferSize]byte) }}

// On the client LittleRPC installs Source immediately after NewConn. Leave
// early data in the socket until then. LT will deliver another notification.
func (b *builder) handleRead(c ddio.Conn) {
	a := c.Session().(*adapter)
	if !a.ready.Load() {
		return
	}
	if b.read != nil {
		b.read(a)
		return
	}
	buf := messages.Get().(*[transport.ReadBufferSize]byte)
	defer messages.Put(buf)
	if n, _ := c.Read(buf[:]); n > 0 {
		b.data(a, buf[:n:n])
	}
}

func (b *builder) Stop() error {
	b.mu.Lock()
	e := b.engine
	b.engine = nil
	b.mu.Unlock()
	if e == nil {
		return nil
	}
	return e.Close()
}

func (b *builder) NewConn(cfg transport.NetworkClientConfig) (transport.ConnAdapter, error) {
	if len(cfg.TLSPubPem) > 0 || len(cfg.TLSPriPem) > 0 {
		return nil, errors.New("ddio_tcp: TLS unsupported")
	}
	b.mu.Lock()
	e := b.engine
	b.mu.Unlock()
	if e == nil {
		return nil, ddio.ErrEngineClosed
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a := &adapter{}
	if _, err := e.DialWithSession(ctx, cfg.ServerAddr, a); err != nil {
		return nil, err
	}
	return a, nil
}

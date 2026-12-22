package ddio

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
)

// Engine owns its listeners and a single bounded set of reactors.
type Engine struct {
	cfg          EngineConfig
	ctx          context.Context
	cancel       context.CancelFunc
	pool         *globalPool
	loops        []*reactor
	handlers     []handlerWorker
	handlersDone sync.WaitGroup
	listeners    []*listener
	addrs        []func() net.Addr
	next         atomic.Uint64
	balanceMu    sync.Mutex
	lookupMu     sync.Mutex // serialize starting DNS workers with shutdown
	workers      sync.WaitGroup
	once         sync.Once
	done         chan struct{}
	err          error
}

// NewEngine starts the loops only after all resources have been acquired.
func NewEngine(cfg EngineConfig) (*Engine, error) {
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{cfg: cfg, ctx: ctx, cancel: cancel, pool: newGlobalPool(cfg.Reactors, cfg.PoolSize), done: make(chan struct{})}
	if err := e.init(); err != nil {
		cancel()
		for _, l := range e.listeners {
			l.Close()
		}
		for _, r := range e.loops {
			// A later bind can fail after earlier UDP sockets were registered.
			for _, conn := range r.conns {
				c := conn.base()
				r.p.remove(c.fd)
				sock.Close(c.fd)
			}
			r.p.close()
		}
		e.pool.close()
		return nil, err
	}
	e.startHandlers()
	e.workers.Add(len(e.listeners) + len(e.loops))
	for _, r := range e.loops {
		go r.run()
	}
	for _, l := range e.listeners {
		go e.acceptLoop(l)
	}
	go e.finish()
	return e, nil
}

func (e *Engine) init() error {
	for i := 0; i < e.cfg.Reactors; i++ {
		p, err := openPoller(e.cfg.Backend)
		if err != nil {
			return err
		}
		if e.cfg.EpollOneShot {
			if ep, ok := p.(interface{ enableOneShot() }); ok {
				ep.enableOneShot()
			}
		}
		r := &reactor{e: e, p: p, pool: &e.pool.locals[i], conns: make(map[uint64]reactorConn), drained: make(chan struct{}, 1)}
		if e.cfg.HandlerWorkers > 0 {
			r.parked = make([][]parkedHandler, e.cfg.HandlerWorkers)
		} else if e.cfg.Handler.OnRead == nil {
			r.readBuf = make([]byte, e.cfg.ReadBufferSize)
		}
		e.loops = append(e.loops, r)
	}
	for _, addr := range e.cfg.MultiAddr {
		network, a, err := parseAddress(addr)
		if err != nil {
			return err
		}
		var l *listener
		switch network {
		case "unix":
			l, err = e.cfg.listenUnix(a)
		case "tcp":
			l, err = e.cfg.listenTCP(a)
		default:
			if err := e.listenUDP(network, a); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		e.listeners = append(e.listeners, l)
		e.addrs = append(e.addrs, l.Addr)
	}
	return nil
}

// Addrs returns the bound addresses, including OS-assigned ports.
func (e *Engine) Addrs() []net.Addr {
	out := make([]net.Addr, len(e.addrs))
	for i, addr := range e.addrs {
		out[i] = addr()
	}
	return out
}

func (e *Engine) Backend() Backend { return e.loops[0].p.name() }

func (e *Engine) report(err error) {
	if f := e.cfg.OnError; f != nil {
		f(err)
	}
}

// Stop initiates shutdown and is safe from callbacks.
func (e *Engine) Stop() { e.stop(nil) }
func (e *Engine) stop(err error) {
	e.once.Do(func() {
		e.err = err
		e.lookupMu.Lock()
		e.cancel()
		e.lookupMu.Unlock()
		for _, l := range e.listeners {
			if closeErr := l.Close(); closeErr != nil && e.err == nil {
				e.err = closeErr
			}
		}
		for _, r := range e.loops {
			r.stop()
		}
	})
}

func (e *Engine) finish() {
	if e.cfg.TrimInterval > 0 {
		tick := time.NewTicker(e.cfg.TrimInterval)
		defer tick.Stop()
	loop:
		for {
			select {
			case <-tick.C:
				if err := e.Trim(); err != nil {
					e.report(err)
				}
			case <-e.ctx.Done():
				break loop
			}
		}
	} else {
		<-e.ctx.Done()
	}
	e.workers.Wait()
	// All producers have stopped. Workers drain their own close callbacks
	// (including those parked during shutdown) before the pool is released.
	for i := range e.handlers {
		close(e.handlers[i].tasks)
	}
	e.handlersDone.Wait()
	if err := e.pool.close(); err != nil && e.err == nil {
		e.err = err
	}
	close(e.done)
}

// Wait waits for shutdown. Use Stop instead of Wait or Close inside callbacks.
func (e *Engine) Wait() error  { <-e.done; return e.err }
func (e *Engine) Close() error { e.Stop(); return e.Wait() }

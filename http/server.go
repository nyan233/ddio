package http

import (
	"errors"
	"net"
	stdhttp "net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nyan233/ddio"
)

// The HTTP handler interfaces are shared with net/http. Existing handlers
// and middleware, including ServeMux, can be used directly.
type (
	Handler        = stdhttp.Handler
	HandlerFunc    = stdhttp.HandlerFunc
	Request        = stdhttp.Request
	ResponseWriter = stdhttp.ResponseWriter
)

// ServerConfig configures a plain HTTP/1.1 server. Engine supplies listeners,
// reactors and write limits. The server owns the engine callbacks and Session.
type ServerConfig struct {
	Engine         ddio.EngineConfig
	Handler        Handler       // defaults to net/http.DefaultServeMux for a standalone server
	Proxy          *ReverseProxy // optional streaming routes, unmatched requests go to Handler
	MaxHeaderBytes int           // default 16 KiB per header block
	RequestTimeout time.Duration // first byte through response drain, default 2m
	IdleTimeout    time.Duration // keep-alive, zero disables
}

// Server serves HTTP/1.1 on a ddio engine.
type Server struct {
	cfg                                     ServerConfig
	engine                                  *ddio.Engine
	ready                                   chan struct{}
	idle                                    idlePool
	requests, dials, reused, pauses, copied atomic.Uint64
}

// ServerStats includes both downstream and upstream sockets. CopyBytes
// counts body bytes accepted by CopyFrom, including its portable fallback.
type ServerStats struct {
	ddio.Stats
	Requests, Dials, Reused, ReadPauses, CopyBytes uint64
}

func (srv *Server) Stats() ServerStats {
	return ServerStats{Stats: srv.engine.Stats(), Requests: srv.requests.Load(), Dials: srv.dials.Load(),
		Reused: srv.reused.Load(), ReadPauses: srv.pauses.Load(), CopyBytes: srv.copied.Load()}
}

func (srv *Server) Addrs() []net.Addr { return srv.engine.Addrs() }
func (srv *Server) Stop()             { srv.engine.Stop() }
func (srv *Server) Wait() error       { return srv.engine.Wait() }
func (srv *Server) Close() error      { return srv.engine.Close() }

func streamAddress(addr string) bool {
	scheme, _, ok := strings.Cut(addr, "://")
	return !ok || scheme == "tcp" || scheme == "unix"
}

// ListenAndServe starts a server at addr and waits for it to stop.
// A nil handler uses net/http.DefaultServeMux.
func ListenAndServe(addr string, handler Handler) error {
	if addr == "" {
		addr = ":80"
	}
	srv, err := NewServer(ServerConfig{
		Engine:  ddio.EngineConfig{MultiAddr: []string{addr}},
		Handler: handler,
	})
	if err != nil {
		return err
	}
	return srv.Wait()
}

// NewServer starts listening. A non-nil error leaves no running server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if len(cfg.Engine.MultiAddr) == 0 {
		return nil, errors.New("ddio/http: at least one listener is required")
	}
	h := cfg.Engine.Handler
	if h.OnOpen != nil || h.OnClose != nil || h.OnData != nil || h.OnRead != nil || cfg.Engine.HandlerWorkers != 0 {
		return nil, errors.New("ddio/http: server requires an unused inline handler")
	}
	for _, addr := range cfg.Engine.MultiAddr {
		if !streamAddress(addr) {
			return nil, errors.New("ddio/http: stream listener required")
		}
	}
	if cfg.Proxy != nil {
		proxy := *cfg.Proxy
		if err := proxy.defaults(cfg.Engine.MaxWriteBufferSize); err != nil {
			return nil, err
		}
		cfg.Proxy = &proxy
	} else if cfg.Handler == nil {
		cfg.Handler = stdhttp.DefaultServeMux
	}
	if cfg.MaxHeaderBytes == 0 {
		cfg.MaxHeaderBytes = DefaultMaxHeaderBytes
	}
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = 2 * time.Minute
	}
	if cfg.MaxHeaderBytes < 1 || cfg.RequestTimeout < 0 || cfg.IdleTimeout < 0 {
		return nil, errors.New("ddio/http: invalid limit or timeout")
	}
	srv := &Server{cfg: cfg, ready: make(chan struct{})}
	engine := cfg.Engine
	engine.Handler = ddio.Handler{OnRead: srv.onRead, OnClose: srv.onClose}
	if cfg.IdleTimeout > 0 {
		engine.Handler.OnOpen = func(c ddio.Conn) {
			if c.Session() == nil {
				c.SetDeadline(time.Now().Add(cfg.IdleTimeout))
			}
		}
	}
	e, err := ddio.NewEngine(engine)
	if err != nil {
		return nil, err
	}
	srv.engine = e
	close(srv.ready)
	return srv, nil
}

// Clients that have never sent a byte have no session. A keep-alive client
// keeps only its lock and socket, returning parsers and buffers on completion.
type client struct {
	mu              sync.Mutex
	srv             *Server
	conn            ddio.StreamConn
	x               *exchange
	paused, closing bool
}

// An exchange has one writer per direction. mu serializes callbacks from
// either socket, including dial completion, drain notifications and close.
type exchange struct {
	req, res                              flow
	up                                    *upstream
	cancel                                func()
	local                                 *localRequest
	head, saved                           []byte // pending dial or a pipelined suffix of one read
	closeClient, closeUp, final, finished bool
}

var exchanges = sync.Pool{New: func() any { return new(exchange) }}

func (s *client) begin() {
	x := exchanges.Get().(*exchange)
	x.req.parser.MaxHeaderBytes = s.srv.cfg.MaxHeaderBytes
	x.res.parser.MaxHeaderBytes = s.srv.cfg.MaxHeaderBytes
	s.x = x
	s.conn.SetDeadline(time.Now().Add(s.srv.cfg.RequestTimeout))
}

func (s *client) release() {
	x := s.x
	if x == nil {
		return
	}
	if x.local != nil {
		x.local.stop()
	}
	if x.cancel != nil {
		x.cancel()
	}
	if x.up != nil && x.up.conn != nil {
		x.up.owner.Store(nil)
		x.up.conn.Close()
	}
	s.x = nil
	*x = exchange{}
	exchanges.Put(x)
}

func (s *client) enable(on bool) {
	if s.paused == on {
		s.paused = !on
		s.conn.SetReadEnabled(on)
	}
}

// Issue no more client reads while a dial, the previous response, or a
// downstream drain is outstanding. Pause lazily to keep ordinary GETs from
// changing the poller's read interest twice per round trip.
func (srv *Server) onRead(c ddio.Conn) {
	switch v := c.Session().(type) {
	case *upstream:
		s := srv.lockOwner(v)
		if s == nil {
			return
		}
		defer s.mu.Unlock()
		if !s.x.res.blocked {
			s.read(true)
		}
	case *client:
		v.readClient()
	default:
		s := &client{srv: srv, conn: c.(ddio.StreamConn)}
		c.SetSession(s)
		s.readClient()
	}
}

func (s *client) readClient() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.x != nil && (s.x.cancel != nil || s.x.req.done || s.x.req.blocked || s.x.final) {
		s.enable(false)
		return
	}
	s.read(false)
}

func (srv *Server) onClose(c ddio.Conn, cause error) {
	switch v := c.Session().(type) {
	case *client:
		v.mu.Lock()
		v.closing = true
		v.release()
		v.mu.Unlock()
	case *upstream:
		s := srv.lockOwner(v)
		if s == nil {
			return
		}
		defer s.mu.Unlock()
		s.upstreamClosed(cause)
	}
}

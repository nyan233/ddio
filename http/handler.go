package http

import (
	"context"
	"io"
	"net"
	"sync"
)

// Ctx belongs to a single call to Handler. Use it from that goroutine only.
// All request slices are read-only and must be copied to outlive the call.
// Reply sends a complete response. Stream starts an incremental response.
type Ctx struct {
	client     *client
	header     Header
	meta, body []byte // owned request buffers, never aliases of the reactor's input
	offset     int
	stream     *bodyStream
	running    bool // once dispatched, only the handler may return this Ctx to the pool

	ctx    context.Context
	cancel context.CancelFunc
	response
}

var contexts = sync.Pool{New: func() any { return new(Ctx) }}

func putCtx(c *Ctx) {
	meta, body, head, fields := c.meta, c.body, c.head, c.fields
	*c = Ctx{}
	if cap(meta) <= DefaultMaxHeaderBytes {
		c.meta = meta[:0]
	}
	if cap(body) <= 64<<10 {
		c.body = body[:0]
	}
	if cap(head) <= 4<<10 {
		c.head = head[:0]
	}
	if cap(fields) <= 4<<10 {
		c.fields = fields[:0]
	}
	contexts.Put(c)
}

// Method returns the request method.
func (c *Ctx) Method() []byte { return c.header.Method }

// Target returns the raw request target including any query string.
func (c *Ctx) Target() []byte { return c.header.Target }

// Header returns the first matching field, ignoring case, or nil if absent.
func (c *Ctx) Header(name string) []byte { return c.header.Get(name) }

// VisitHeaders visits all request fields, including duplicates, in wire order.
func (c *Ctx) VisitHeaders(fn func(name, value []byte)) { c.header.Visit(fn) }

// RemoteAddr returns the peer address without formatting it as a string.
func (c *Ctx) RemoteAddr() net.Addr { return c.client.conn.RemoteAddr() }

// Body returns the complete decoded request body. In StreamBody mode it
// returns nil; read from c instead.
func (c *Ctx) Body() []byte {
	if c.stream != nil {
		return nil
	}
	return c.body[:len(c.body):len(c.body)]
}

// Context is created on demand and canceled on return or when the connection closes.
func (c *Ctx) Context() context.Context {
	s := c.client
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.ctx == nil {
		c.ctx, c.cancel = context.WithCancel(context.Background())
		if s.x == nil || s.x.local != c {
			c.cancel()
		}
	}
	return c.ctx
}

// Called with the client locked. A canceled handler may still use its input.
func (c *Ctx) stop() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.stream != nil {
		c.stream.err = io.ErrClosedPipe
		c.stream.ready.Broadcast()
	}
}

// The parsed fields refer to the current read. Own just the bytes exposed by
// Ctx before another read or another goroutine can reuse the workspace.
func (c *Ctx) copyHeader(h *Header) {
	m, t := len(h.Method), len(h.Method)+len(h.Target)
	c.meta = append(c.meta[:0], h.Method...)
	c.meta = append(c.meta, h.Target...)
	c.meta = append(c.meta, h.fields...)
	c.header = Header{Method: c.meta[:m:m], Target: c.meta[m:t:t], fields: c.meta[t:len(c.meta):len(c.meta)], Close: h.Close}
}

func (s *client) serveLocal(w *work, h *Header, data []byte) {
	cfg := &s.srv.cfg
	if cfg.MaxBodyBytes > 0 && h.ContentLength > int64(cfg.MaxBodyBytes) {
		s.fail(bodyTooLarge)
		return
	}
	if expect := h.Get("Expect"); len(expect) > 0 {
		if !equal(expect, "100-continue") {
			s.fail(expectationFailed)
			return
		}
		if h.Chunked || h.ContentLength > 0 {
			if _, err := s.conn.Write(continueResponse); err != nil {
				s.fail(nil)
				return
			}
		}
	}

	c := contexts.Get().(*Ctx)
	c.client = s
	c.copyHeader(h)
	s.x.local = c
	if cfg.StreamBody {
		c.stream = &bodyStream{remaining: cfg.MaxBodyBytes}
		c.stream.ready.L = &s.mu
	}
	s.readBody(w, data)
}

func (s *client) readBody(w *work, data []byte) {
	x := s.x
	c := x.local
	body, rest, err := x.req.collect(data)
	if err != nil {
		s.fail(requestError(err))
		return
	}
	cfg := &s.srv.cfg
	if b := c.stream; b != nil {
		if cfg.MaxBodyBytes > 0 {
			if len(body) > b.remaining {
				s.fail(bodyTooLarge)
				return
			}
			b.remaining -= len(body)
		}
		c.body = append(c.body[:0], body...)
		b.buf = c.body
		if x.req.done {
			b.err = io.EOF
		} else if len(body) != 0 {
			x.req.blocked = true
			s.enable(false)
		}
		b.ready.Signal()
	} else {
		if len(body) > cfg.MaxBodyBytes-len(c.body) {
			s.fail(bodyTooLarge)
			return
		}
		c.body = append(c.body, body...)
	}
	if !x.closeClient && len(rest) > 0 {
		x.saved = w.save(rest)
	}
	if c.running || (!x.req.done && c.stream == nil) {
		return
	}
	c.running = true
	go c.serve()
}

// The connection may have closed while the handler was running.
func (c *Ctx) serve() {
	s := c.client
	completed := false
	defer func() {
		recover()
		s.mu.Lock()
		defer s.mu.Unlock()
		defer putCtx(c)
		if s.x == nil || s.x.local != c {
			return
		}
		s.x.local = nil
		c.stop()
		if !completed || !c.sent || c.err != nil {
			if c.sent {
				s.fail(nil)
			} else {
				s.fail(internalError)
			}
			return
		}
		if c.chunked {
			if _, err := s.conn.Write(chunkEnd); err != nil {
				s.fail(nil)
				return
			}
		}
		s.x.closeClient = s.x.closeClient || !s.x.req.done
		s.finishRequest()
	}()
	s.srv.cfg.Handler(c)
	completed = true
}

// bodyStream is allocated only when the server opts into streaming uploads.
// The client lock protects the one outstanding read and its end condition.
type bodyStream struct {
	ready     sync.Cond
	buf       []byte
	err       error
	remaining int
}

// Read implements io.Reader. In StreamBody mode it waits for the next chunk
// and resumes the reactor when consumed. Otherwise it reads the buffered body.
func (c *Ctx) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b := c.stream
	if b == nil {
		if c.offset == len(c.body) {
			return 0, io.EOF
		}
		n := copy(p, c.body[c.offset:])
		c.offset += n
		return n, nil
	}
	s := c.client
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(b.buf) == 0 && b.err == nil {
		b.ready.Wait()
	}
	if len(b.buf) == 0 {
		return 0, b.err
	}
	n := copy(p, b.buf)
	b.buf = b.buf[n:]
	if len(b.buf) == 0 && b.err == nil {
		s.x.req.blocked = false
		s.enable(true)
	}
	return n, nil
}

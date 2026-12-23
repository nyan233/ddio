package http

import (
	"errors"
	"io"
	"strconv"
	"sync"
	"syscall"

	"github.com/nyan233/ddio"
	sock "github.com/nyan233/ddio/internal/socket"
)

type flow struct {
	parser                          Parser
	limit                           io.LimitedReader
	started, chunked, done, blocked bool
}

// A workspace is borrowed for one callback. Only an incomplete header,
// a pending dial or a pipelined suffix needs storage across callbacks.
type work struct {
	buf   [32 << 10]byte
	head  []byte
	hex   [24]byte
	owned bool
}

var workspaces = sync.Pool{New: func() any { return new(work) }}

func takeWork() *work { return workspaces.Get().(*work) }
func putWork(w *work) {
	w.owned = false
	if cap(w.head) > 2*DefaultMaxHeaderBytes {
		w.head = nil
	}
	workspaces.Put(w)
}

// Only copy the suffix on the first pass over a borrowed read buffer.
// Later pipelined requests can keep slicing the same owned allocation.
func (w *work) save(b []byte) []byte {
	if w.owned {
		return b
	}
	return append([]byte(nil), b...)
}

func (w *work) forward(h *Header, close bool) []byte {
	if !close && !h.strip {
		return h.Raw
	}
	w.head = h.appendForward(w.head[:0], close)
	return w.head
}

func (s *client) read(response bool) {
	src := s.conn
	if response {
		src = s.x.up.conn
	}
	if s.x != nil && s.x.up != nil {
		f := &s.x.req
		if response {
			f = &s.x.res
		}
		if left := f.parser.Remaining(); left > 0 {
			s.copyBody(f, response, left)
			return
		}
	}
	w := takeWork()
	defer putWork(w)
	n, _ := src.Read(w.buf[:])
	// Non-transient errors, including EOF, are delivered through OnClose.
	if n <= 0 {
		return
	}
	if response {
		s.response(w, w.buf[:n])
	} else {
		s.request(w, w.buf[:n])
	}
}

func (s *client) copyBody(f *flow, response bool, left int64) {
	src, dst := s.conn, s.x.up.conn
	if response {
		src, dst = dst, src
	}
	f.limit = io.LimitedReader{R: src, N: left}
	n, err := dst.CopyFrom(&f.limit)
	if err != nil {
		if !sock.WouldBlock(err) && !errors.Is(err, syscall.EINTR) && !errors.Is(err, io.EOF) {
			s.fail(upstreamError)
		}
		return
	}
	if n > 0 {
		s.srv.copied.Add(uint64(n))
		if f.parser.AdvanceBody(n) != nil {
			s.fail(upstreamError)
			return
		}
		f.done = f.parser.Remaining() == 0
	}
	if response {
		s.responseProgress()
	} else {
		s.requestProgress()
	}
}

// collect takes at most one message. A buffer containing many small chunks
// becomes a single outgoing chunk. The first payload stays in place, and any
// subsequent payloads move only over framing that has already been parsed.
func (f *flow) collect(data []byte) (body, rest []byte, err error) {
	rest = data
	for {
		n, k, err := f.parser.Next(rest)
		if err != nil {
			return nil, nil, err
		}
		rest = rest[n:]
		switch k {
		case Body:
			if len(body) == 0 {
				end := len(data) - len(rest)
				body = data[end-len(f.parser.Data) : end]
			} else {
				body = append(body, f.parser.Data...)
			}
		case Trailer:
			// This hop strips Trailer declarations and consumes trailer fields.
		case MessageEnd:
			f.done = true
			return body, rest, nil
		case NeedMore:
			return body, rest, nil
		default:
			return nil, nil, ErrMalformed
		}
	}
}

var (
	chunkEnd     = []byte("0\r\n\r\n")
	lastChunkEnd = []byte("\r\n0\r\n\r\n")
)

func (w *work) send(dst ddio.StreamConn, head, body []byte, chunked, done bool) error {
	if chunked {
		if len(body) > 0 {
			prefix := strconv.AppendUint(w.hex[:0], uint64(len(body)), 16)
			prefix = append(prefix, crlf...)
			suffix := crlf
			if done {
				suffix = lastChunkEnd
			}
			_, err := dst.SendMsg(head, prefix, body, suffix)
			return err
		}
		if done {
			body = chunkEnd
		}
	}
	if len(head) > 0 && len(body) > 0 {
		_, err := dst.SendMsg(head, body)
		return err
	}
	if len(head) > 0 {
		body = head
	}
	if len(body) == 0 {
		return nil
	}
	_, err := dst.Write(body)
	return err
}

func (s *client) request(w *work, data []byte) {
	if s.x == nil {
		s.begin()
	}
	x := s.x
	if x.local != nil {
		if err := s.readBody(w, data); err != nil {
			// A local handler may already have written a response.
			s.fail(nil)
		}
		return
	}
	if x.req.started {
		s.sendRequest(w, nil, data)
		return
	}
	p := &x.req.parser
	n, k, err := p.Next(data)
	if err != nil {
		s.fail(requestError(err))
		return
	}
	if k == NeedMore {
		return
	}
	h := &p.Header
	if string(h.Method) == "CONNECT" || h.upgrade || (h.Target[0] != '/' && !(string(h.Method) == "OPTIONS" && string(h.Target) == "*")) {
		s.fail(notImplemented)
		return
	}
	s.srv.requests.Add(1)
	x.closeClient = h.Close
	addr := s.srv.cfg.Proxy.target(h)
	if addr == "" {
		if s.srv.cfg.Handler == nil {
			s.fail(notFound)
			return
		}
		s.serveLocal(w, h, data[n:])
		return
	}
	if !streamAddress(addr) {
		s.fail(upstreamError)
		return
	}
	x.req.started, x.req.chunked = true, h.Chunked
	x.res.parser.ResetResponse(string(h.Method) == "HEAD")
	x.up = s.checkout(addr)
	if x.up == nil {
		x.head = h.appendForward(nil, false)
		x.saved = w.save(data[n:])
		p.Header = Header{}
		s.dial(addr)
		return
	}
	s.sendRequest(w, w.forward(h, false), data[n:])
}

func (s *client) sendRequest(w *work, head, data []byte) {
	x := s.x
	body, rest, err := x.req.collect(data)
	if err != nil {
		s.fail(requestError(err))
		return
	}
	if err := w.send(x.up.conn, head, body, x.req.chunked, x.req.done); err != nil {
		s.fail(upstreamError)
		return
	}
	if len(rest) != 0 && !x.closeClient {
		x.saved = w.save(rest)
	}
	s.requestProgress()
}

func (s *client) requestProgress() {
	x := s.x
	threshold := s.srv.cfg.Proxy.HighWaterBytes
	if x.req.done {
		threshold = 1
	}
	if x.up.conn.NotifyWhenDrained(threshold, uploadDrained) {
		x.req.blocked = true
		s.srv.pauses.Add(1)
		s.enable(false)
	} else if !x.req.done {
		s.enable(true)
	}
}

func uploadDrained(c ddio.Conn) {
	u := c.Session().(*upstream)
	s := u.owner.Load()
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.x != nil && s.x.up == u {
		s.x.req.blocked = false
		if !s.x.req.done && !s.x.final {
			s.enable(true)
		}
	}
}

func (s *client) response(w *work, data []byte) {
	x := s.x
	f := &x.res
	var head []byte
	for !f.started {
		n, k, err := f.parser.Next(data)
		if err != nil {
			s.fail(upstreamError)
			return
		}
		if k == NeedMore {
			// Informational headers may already be queued downstream.
			s.responseProgress()
			return
		}
		h := &f.parser.Header
		data = data[n:]
		if h.Status == 101 {
			s.fail(upstreamError)
			return
		}
		if h.Status < 200 {
			if _, err := s.conn.Write(w.forward(h, false)); err != nil {
				s.fail(nil)
				return
			}
			f.parser.Next(nil) // end of this informational response
			continue
		}
		x.closeUp = h.Close || !x.req.done || x.req.blocked
		x.closeClient = x.closeClient || !x.req.done || h.UntilEOF
		if !x.req.done {
			s.enable(false)
		}
		f.started = true
		f.chunked = h.Chunked && f.parser.state != end
		head = w.forward(h, x.closeClient)
	}
	body, rest, err := f.collect(data)
	if err != nil {
		s.fail(upstreamError)
		return
	}
	if len(rest) != 0 {
		x.closeUp = true
	}
	x.final = true
	if err := w.send(s.conn, head, body, f.chunked, f.done); err != nil {
		s.fail(nil)
		return
	}
	s.responseProgress()
}

func (s *client) responseProgress() {
	x := s.x
	if x.res.done {
		s.finishResponse()
		return
	}
	if s.conn.NotifyWhenDrained(s.srv.cfg.Proxy.HighWaterBytes, downloadDrained) {
		x.res.blocked = true
		s.srv.pauses.Add(1)
		x.up.conn.SetReadEnabled(false)
	}
}

func (s *client) upstreamClosed(cause error) {
	x := s.x
	if errors.Is(cause, io.EOF) && x.final && x.res.parser.EOF() == nil {
		x.closeUp = true
		s.finishResponse()
		return
	}
	s.fail(upstreamError)
}

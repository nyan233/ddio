package http

import (
	"context"
	"io"
	stdhttp "net/http"
	"net/url"
	"sync"
)

// localRequest bridges nonblocking reads to a handler's blocking Body.Read.
// The connection lock protects one chunk and its end condition. No reactor
// waits for the application. The handler can read while writing its response.
type localRequest struct {
	client *client
	cancel context.CancelFunc
	ready  sync.Cond
	buf    []byte
	err    error
}

func (s *client) serveLocal(w *work, h *Header, data []byte) {
	target := string(h.Target)
	u, err := url.ParseRequestURI(target)
	if err != nil {
		s.fail(badRequest)
		return
	}
	r := &Request{
		Method: string(h.Method), URL: u, RequestURI: target, Host: string(h.Host),
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Close: h.Close,
		RemoteAddr: s.conn.RemoteAddr().String(), Header: make(stdhttp.Header), Body: stdhttp.NoBody,
	}
	h.Visit(func(k, v []byte) {
		if !equal(k, "Host") && !equal(k, "Transfer-Encoding") {
			r.Header.Add(string(k), string(v))
		}
	})
	hasBody := h.Chunked || h.ContentLength > 0
	if expect := h.Get("Expect"); len(expect) > 0 {
		if !equal(expect, "100-continue") {
			s.fail(expectationFailed)
			return
		}
		if hasBody {
			if _, err := s.conn.Write([]byte("HTTP/1.1 100 Continue\r\n\r\n")); err != nil {
				s.fail(nil)
				return
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	local := &localRequest{client: s, cancel: cancel}
	local.ready.L = &s.mu
	s.x.local = local
	if hasBody {
		r.Body = local
		r.ContentLength = h.ContentLength
		if h.Chunked {
			r.TransferEncoding = []string{"chunked"}
		}
	}
	if err := s.readBody(w, data); err != nil {
		s.fail(requestError(err))
		return
	}
	go local.serve(r.WithContext(ctx))
}

// readBody runs on the reactor with the client locked. Keep only a single
// read's payload. Any pipelined suffix belongs to the next request.
func (s *client) readBody(w *work, data []byte) error {
	x := s.x
	body, rest, err := x.req.collect(data)
	if err != nil {
		return err
	}
	l := x.local
	l.buf = append(l.buf[:0], body...)
	if x.req.done {
		l.err = io.EOF
		if !x.closeClient && len(rest) > 0 {
			x.saved = w.save(rest)
		}
	} else if len(body) > 0 {
		x.req.blocked = true
		s.enable(false)
	}
	l.ready.Signal()
	return nil
}

func (l *localRequest) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	s := l.client
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(l.buf) == 0 && l.err == nil {
		l.ready.Wait()
	}
	if len(l.buf) == 0 {
		return 0, l.err
	}
	n := copy(b, l.buf)
	if n == len(l.buf) {
		l.buf = l.buf[:0]
		if l.err == nil {
			s.x.req.blocked = false
			s.enable(true)
		}
	} else {
		l.buf = l.buf[n:]
	}
	return n, nil
}

func (l *localRequest) Close() error {
	s := l.client
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.err == nil {
		s.x.req.blocked = true
		s.enable(false)
	}
	l.closeBody()
	return nil
}

func (l *localRequest) closeBody() {
	l.err = stdhttp.ErrBodyReadAfterClose
	l.buf = nil
	l.ready.Broadcast()
}

func (l *localRequest) stop() {
	l.cancel()
	l.closeBody()
}

func (l *localRequest) serve(r *Request) {
	s := l.client
	writer := &responseWriter{conn: s.conn, head: r.Method == "HEAD", close: r.Close}
	completed := false
	defer func() {
		// A panic or runtime.Goexit must not leave an active exchange behind.
		recover()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.x == nil || s.x.local != l {
			return
		}
		l.stop()
		if !completed || writer.err != nil {
			s.fail(nil)
			return
		}
		s.x.closeClient = writer.close || !s.x.req.done
		s.finishRequest()
	}()
	s.srv.cfg.Handler.ServeHTTP(writer, r)
	writer.finish()
	completed = true
}

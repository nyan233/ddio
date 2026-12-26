package http

import (
	"errors"
	stdhttp "net/http"
	"strconv"
	"time"

	"github.com/nyan233/ddio"
)

func errorResponse(code int) []byte {
	return []byte("HTTP/1.1 " + strconv.Itoa(code) + " " + stdhttp.StatusText(code) + "\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
}

var (
	continueResponse  = []byte("HTTP/1.1 100 Continue\r\n\r\n")
	badRequest        = errorResponse(400)
	notFound          = errorResponse(404)
	bodyTooLarge      = errorResponse(413)
	expectationFailed = errorResponse(417)
	headerTooLarge    = errorResponse(431)
	internalError     = errorResponse(500)
	notImplemented    = errorResponse(501)
	upstreamError     = errorResponse(502)
)

func requestError(err error) []byte {
	switch {
	case errors.Is(err, ErrHeaderTooLarge):
		return headerTooLarge
	case errors.Is(err, ErrUnsupported):
		return notImplemented
	default:
		return badRequest
	}
}

// Never append a second status line to a response already in progress.
func (s *client) fail(reply []byte) {
	if s.closing {
		return
	}
	if len(reply) > 0 && (s.x == nil || !s.x.final) {
		s.conn.Write(reply)
	}
	s.release()
	s.closeClient()
}

func (s *client) closeClient() {
	s.closing = true
	if s.conn.NotifyWhenDrained(1, downloadDrained) {
		s.enable(false)
	} else {
		s.conn.Close()
	}
}

func (s *client) finishResponse() {
	x := s.x
	u := x.up
	x.up = nil
	if x.closeUp {
		u.owner.Store(nil)
		u.conn.Close()
	} else {
		s.srv.recycle(u)
	}
	s.finishRequest()
}

func (s *client) finishRequest() {
	x := s.x
	if x.closeClient {
		s.release()
		s.closeClient()
		return
	}
	x.finished = true
	if s.conn.NotifyWhenDrained(1, downloadDrained) {
		s.enable(false)
		return
	}
	s.nextRequest()
}

func downloadDrained(c ddio.Conn) {
	s := c.Session().(*client)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closing:
		s.closeClient()
	case s.x == nil:
		return
	case s.x.finished:
		s.nextRequest()
	case s.x.res.blocked:
		s.x.res.blocked = false
		s.x.up.conn.SetReadEnabled(true)
	}
}

func (s *client) nextRequest() {
	data := s.x.saved
	s.release()
	s.enable(true)
	if len(data) == 0 {
		var deadline time.Time
		if timeout := s.srv.cfg.IdleTimeout; timeout > 0 {
			deadline = time.Now().Add(timeout)
		}
		s.conn.SetDeadline(deadline)
		return
	}
	w := takeWork()
	defer putWork(w)
	w.owned = true
	s.request(w, data)
}

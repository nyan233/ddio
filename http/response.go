package http

import (
	"errors"
	"io"
	stdhttp "net/http"
	"strconv"
)

var (
	// ErrResponseSent means a final response was already submitted.
	ErrResponseSent = errors.New("ddio/http: response already sent")
	// ErrInvalidResponse indicates an invalid field, status or body.
	ErrInvalidResponse = errors.New("ddio/http: invalid response")
)

type response struct {
	fields, head  []byte
	parts         [3][]byte // reuse the SendMsg vector across pooled responses
	sent, chunked bool
	err           error
}

// AddHeader appends a response field, copying value. Repeated names are
// allowed. Reply and Stream control content type, framing and connection state.
func (c *Ctx) AddHeader(name string, value []byte) error {
	if c.sent {
		return ErrResponseSent
	}
	key := []byte(name)
	if !token(key) || !validValue(value) || hopField(key) ||
		equal(key, "Connection") || equal(key, "Transfer-Encoding") ||
		equal(key, "Content-Length") || equal(key, "Content-Type") {
		return ErrInvalidResponse
	}
	c.fields = append(c.fields, name...)
	c.fields = append(c.fields, ": "...)
	c.fields = append(c.fields, value...)
	c.fields = append(c.fields, crlf...)
	return nil
}

// Reply submits one final response including Content-Length. body may be
// c.Body() and can be reused as soon as Reply returns. An empty contentType
// omits that field. HEAD advertises the corresponding length without a body.
func (c *Ctx) Reply(status int, contentType string, body []byte) error {
	return c.send(status, contentType, body, false)
}

// Stream submits a header immediately and returns a writer for incremental
// output. Each nonempty Write submits one chunk. Returning from the handler
// ends the stream. The writer is valid only within the handler.
func (c *Ctx) Stream(status int, contentType string) (io.Writer, error) {
	if err := c.send(status, contentType, nil, true); err != nil {
		return nil, err
	}
	return chunkWriter{c}, nil
}

func (c *Ctx) send(status int, contentType string, body []byte, stream bool) error {
	if c.sent {
		return ErrResponseSent
	}
	noBody := status == 204 || status == 304
	if status < 200 || status > 599 || !validValue([]byte(contentType)) ||
		((noBody || status == 205) && (len(body) != 0 || stream)) {
		return ErrInvalidResponse
	}
	s := c.client
	// While an upload is still streaming, a parser failure and the first
	// application response must not both send a final status line.
	if c.stream != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.x == nil || s.x.local != c {
			return io.ErrClosedPipe
		}
		s.x.final = true
	}
	c.sent = true
	headOnly := string(c.Method()) == "HEAD"
	c.chunked = stream && !headOnly
	h := c.head[:0]
	if status == 200 {
		h = append(h, "HTTP/1.1 200 OK\r\n"...)
	} else {
		h = append(h, "HTTP/1.1 "...)
		h = strconv.AppendInt(h, int64(status), 10)
		h = append(h, ' ')
		h = append(h, stdhttp.StatusText(status)...)
		h = append(h, crlf...)
	}
	h = append(h, c.fields...)
	if contentType != "" {
		h = append(h, "Content-Type: "...)
		h = append(h, contentType...)
		h = append(h, crlf...)
	}
	if c.header.Close {
		h = append(h, "Connection: close\r\n"...)
	}
	switch {
	case c.chunked:
		h = append(h, "Transfer-Encoding: chunked\r\n"...)
	case !noBody && !stream:
		h = append(h, "Content-Length: "...)
		h = strconv.AppendInt(h, int64(len(body)), 10)
		h = append(h, crlf...)
	}
	c.head = append(h, crlf...)
	if headOnly || len(body) == 0 {
		_, c.err = s.conn.Write(c.head)
	} else {
		c.parts[0], c.parts[1] = c.head, body
		_, c.err = s.conn.SendMsg(c.parts[:2]...)
		c.parts[1] = nil
	}
	return c.err
}

type chunkWriter struct{ c *Ctx }

func (w chunkWriter) Write(p []byte) (int, error) {
	c := w.c
	if c.err != nil {
		return 0, c.err
	}
	if len(p) == 0 || !c.chunked {
		return len(p), nil
	}
	// The header has been submitted and its storage can now be reused.
	prefix := strconv.AppendUint(c.head[:0], uint64(len(p)), 16)
	prefix = append(prefix, crlf...)
	c.parts[0], c.parts[1], c.parts[2] = prefix, p, crlf
	_, c.err = c.client.conn.SendMsg(c.parts[:]...)
	c.parts[1] = nil
	if c.err != nil {
		return 0, c.err
	}
	return len(p), nil
}

package http

import (
	"bytes"
	"fmt"
	stdhttp "net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/nyan233/ddio"
)

// Local handlers write directly into the stream FIFO. A response with
// unknown length uses chunked framing so a handler can flush incrementally.
type responseWriter struct {
	conn                                    ddio.StreamConn
	header                                  stdhttp.Header
	head, close, committed, chunked, noBody bool
	left                                    int64
	err                                     error
	hex                                     [24]byte
}

var responseBuffers = sync.Pool{New: func() any {
	return bytes.NewBuffer(make([]byte, 0, 1024))
}}

func putResponseBuffer(buf *bytes.Buffer) {
	if buf.Cap() <= 4<<10 {
		buf.Reset()
		responseBuffers.Put(buf)
	}
}

func (w *responseWriter) Header() stdhttp.Header {
	if w.header == nil {
		w.header = make(stdhttp.Header)
	}
	return w.header
}

func (w *responseWriter) WriteHeader(code int) {
	if w.committed || w.err != nil {
		return
	}
	header := w.encodeHeader(code)
	if w.err == nil {
		_, w.err = w.conn.Write(header.Bytes())
	}
	putResponseBuffer(header)
}

func (w *responseWriter) encodeHeader(code int) *bytes.Buffer {
	if code < 100 || code > 599 || code == 101 {
		panic("ddio/http: unsupported status code")
	}
	h := w.Header()
	w.committed = code >= 200
	w.noBody = code < 200 || code == 204 || code == 304
	w.left = -1
	if w.committed {
		w.close = w.close || strings.EqualFold(h.Get("Connection"), "close")
		h.Del("Transfer-Encoding")
		h.Del("Connection")
		if w.close {
			h.Set("Connection", "close")
		}
		if code == 204 {
			h.Del("Content-Length")
		}
		if v := h.Get("Content-Length"); v != "" {
			if n, ok := number([]byte(v), 10); ok {
				w.left = n
				h["Content-Length"] = h["Content-Length"][:1]
			} else {
				h.Del("Content-Length")
			}
		}
		w.chunked = !w.noBody && !w.head && w.left < 0
		if w.chunked {
			h.Set("Transfer-Encoding", "chunked")
		}
	}
	buf := responseBuffers.Get().(*bytes.Buffer)
	if code == stdhttp.StatusOK {
		buf.WriteString("HTTP/1.1 200 OK\r\n")
	} else {
		fmt.Fprintf(buf, "HTTP/1.1 %d %s\r\n", code, stdhttp.StatusText(code))
	}
	w.err = h.Write(buf)
	buf.WriteString("\r\n")
	return buf
}

func (w *responseWriter) Write(b []byte) (int, error) {
	var header *bytes.Buffer
	if !w.committed && w.err == nil {
		if len(b) > 0 && w.header.Get("Content-Type") == "" {
			w.Header().Set("Content-Type", stdhttp.DetectContentType(b))
		}
		// An implicit 200 and its first payload are ready at the same time.
		// Submit them together without delaying explicit WriteHeader or Flush.
		header = w.encodeHeader(200)
		defer putResponseBuffer(header)
	}
	skipBody := len(b) == 0 || w.head
	tooLong := w.left >= 0 && int64(len(b)) > w.left
	if header != nil && w.err == nil && (skipBody || tooLong) {
		_, w.err = w.conn.Write(header.Bytes())
	}
	if w.err != nil {
		return 0, w.err
	}
	if skipBody {
		return len(b), nil
	}
	if w.noBody {
		return 0, stdhttp.ErrBodyNotAllowed
	}
	if tooLong {
		return 0, stdhttp.ErrContentLength
	}
	if w.left >= 0 {
		w.left -= int64(len(b))
	}
	switch {
	case w.chunked:
		prefix := strconv.AppendUint(w.hex[:0], uint64(len(b)), 16)
		prefix = append(prefix, crlf...)
		if header != nil {
			header.Write(prefix)
			prefix = header.Bytes()
		}
		_, w.err = w.conn.SendMsg(prefix, b, crlf)
	case header == nil:
		_, w.err = w.conn.Write(b)
	case len(b) <= header.Cap()-header.Len():
		// A small copy avoids setting up a vector for a short response.
		header.Write(b)
		_, w.err = w.conn.Write(header.Bytes())
	default:
		_, w.err = w.conn.SendMsg(header.Bytes(), b)
	}
	if w.err != nil {
		return 0, w.err
	}
	return len(b), nil
}

// Flush commits the header. Writes are submitted to ddio immediately.
func (w *responseWriter) Flush() { w.WriteHeader(200) }

func (w *responseWriter) finish() {
	if !w.committed {
		if w.header.Get("Content-Length") == "" {
			w.Header().Set("Content-Length", "0")
		}
		w.WriteHeader(200)
	}
	if w.err == nil && w.chunked {
		_, w.err = w.conn.Write(chunkEnd)
	}
	if !w.head && !w.noBody && w.left > 0 {
		w.close = true
	}
}

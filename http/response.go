package http

import (
	"bytes"
	"fmt"
	stdhttp "net/http"
	"strconv"
	"strings"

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
	if header := w.encodeHeader(code); w.err == nil {
		_, w.err = w.conn.Write(header)
	}
}

func (w *responseWriter) encodeHeader(code int) []byte {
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
			}
			h.Del("Content-Length")
			if w.left >= 0 {
				h.Set("Content-Length", v)
			}
		}
		w.chunked = !w.noBody && !w.head && w.left < 0
		if w.chunked {
			h.Set("Transfer-Encoding", "chunked")
		}
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "HTTP/1.1 %d %s\r\n", code, stdhttp.StatusText(code))
	if err := h.Write(&buf); err != nil {
		w.err = err
		return nil
	}
	buf.WriteString("\r\n")
	return buf.Bytes()
}

func (w *responseWriter) Write(b []byte) (int, error) {
	var header []byte
	if !w.committed && w.err == nil {
		if len(b) > 0 && w.header.Get("Content-Type") == "" {
			w.Header().Set("Content-Type", stdhttp.DetectContentType(b))
		}
		// An implicit 200 and its first payload are ready at the same time.
		// Submit them together without delaying explicit WriteHeader or Flush.
		header = w.encodeHeader(200)
		if w.err == nil && (len(b) == 0 || w.head || w.left >= 0 && int64(len(b)) > w.left) {
			_, w.err = w.conn.Write(header)
		}
	}
	if w.err != nil {
		return 0, w.err
	}
	if len(b) == 0 || w.head {
		return len(b), nil
	}
	if w.noBody {
		return 0, stdhttp.ErrBodyNotAllowed
	}
	if w.left >= 0 {
		if int64(len(b)) > w.left {
			return 0, stdhttp.ErrContentLength
		}
		w.left -= int64(len(b))
	}
	if w.chunked {
		prefix := strconv.AppendUint(w.hex[:0], uint64(len(b)), 16)
		prefix = append(prefix, crlf...)
		_, w.err = w.conn.SendMsg(header, prefix, b, crlf)
	} else if header != nil {
		_, w.err = w.conn.SendMsg(header, b)
	} else {
		_, w.err = w.conn.Write(b)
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

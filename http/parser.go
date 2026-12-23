// Package http provides an HTTP/1.1 server and incremental parser for ddio.
// The parser has no socket or goroutine dependency.
package http

import (
	"bytes"
	"errors"
	"io"
	"math"
)

const DefaultMaxHeaderBytes = 16 << 10

var (
	ErrMalformed      = errors.New("ddio/http: malformed HTTP/1.1 message")
	ErrHeaderTooLarge = errors.New("ddio/http: header or framing limit exceeded")
	ErrUnsupported    = errors.New("ddio/http: unsupported HTTP feature")
)

// Event identifies the result of one Next call.
type Event uint8

const (
	NeedMore Event = iota
	Headers
	Body
	Trailer
	MessageEnd
)

type phase uint8

const (
	start phase = iota
	fixed
	chunkSize
	chunkData
	chunkCRLF
	trailers
	untilEOF
	end
)

// Parser reads one direction of a stream. Its zero value parses requests.
// Header (on Headers) and Data (on Body or Trailer) borrow memory only until
// the next call. Copy anything needed beyond that or the input's lifetime.
type Parser struct {
	MaxHeaderBytes int
	Header         Header
	Data           []byte

	state          phase
	response, head bool
	left           int64
	fragment       []byte
	trailerBytes   int
}

// ResetResponse starts parsing responses. Set head for a response to HEAD.
// Informational responses each produce their own MessageEnd event.
func (p *Parser) ResetResponse(head bool) {
	*p = Parser{MaxHeaderBytes: p.MaxHeaderBytes, response: true, head: head}
}

// Remaining returns the number of fixed-length body bytes still to read,
// or zero when the next bytes must go through Next.
func (p *Parser) Remaining() int64 {
	if p.state == fixed {
		return p.left
	}
	return 0
}

// AdvanceBody accounts for bytes passed directly between sockets. Never
// transfer more than Remaining, even if another request is already readable.
func (p *Parser) AdvanceBody(n int64) error {
	if p.state != fixed || n < 0 || n > p.left {
		return ErrMalformed
	}
	p.left -= n
	if p.left == 0 {
		p.state = end
	}
	return nil
}

// EOF completes a close-delimited response. A partial header, chunk or
// fixed-length body is an error. Call Next(nil) to collect MessageEnd.
func (p *Parser) EOF() error {
	if p.state == untilEOF {
		p.state = end
	}
	if p.state == end || p.state == start && len(p.fragment) == 0 {
		return nil
	}
	return io.ErrUnexpectedEOF
}

// Next consumes a prefix of b. Advance b by n and call Next again, even
// with an empty slice, until NeedMore. MessageEnd consumes zero or more
// bytes and resets the parser for the next message. Stop on any error.
// Body excludes chunk framing. Trailer contains one field without CRLF.
func (p *Parser) Next(b []byte) (n int, event Event, err error) {
	p.Header = Header{}
	p.Data = nil
	limit := p.MaxHeaderBytes
	if limit <= 0 {
		limit = DefaultMaxHeaderBytes
	}
	for {
		if p.state == end {
			p.state = start
			p.fragment = nil
			p.trailerBytes = 0
			return n, MessageEnd, nil
		}
		if n == len(b) {
			return n, NeedMore, nil
		}
		switch p.state {
		case start:
			raw, used, err := p.take(b[n:], headerEnd, limit)
			n += used
			if raw == nil {
				return n, NeedMore, err
			}
			// Do not reuse fragmented header storage for a chunk line.
			// A forwarding caller can gather the header and initial payload.
			p.fragment = nil
			h := &p.Header
			if err := h.parse(raw, p.response); err != nil {
				return n, NeedMore, err
			}
			switch {
			case p.response && (p.head || h.Status < 200 || h.Status == 204 || h.Status == 304):
				p.state = end
			case h.Chunked:
				p.state = chunkSize
			case h.ContentLength > 0:
				p.state, p.left = fixed, h.ContentLength
			case p.response && h.ContentLength < 0:
				h.Close, h.UntilEOF = true, true
				p.state = untilEOF
			default:
				p.state = end
			}
			return n, Headers, nil

		case untilEOF:
			p.Data = b[n:]
			return len(b), Body, nil
		case fixed, chunkData:
			size := len(b) - n
			if int64(size) > p.left {
				size = int(p.left)
			}
			p.Data = b[n : n+size : n+size]
			p.left -= int64(size)
			if p.left == 0 {
				if p.state == fixed {
					p.state = end
				} else {
					p.state = chunkCRLF
				}
			}
			return n + size, Body, nil

		case chunkSize, chunkCRLF, trailers:
			max := limit
			if p.state == chunkCRLF {
				max = 2
			} else if p.state == trailers {
				max -= p.trailerBytes
			} else if max > 4096 {
				max = 4096
			}
			line, used, err := p.take(b[n:], crlf, max)
			n += used
			if line == nil {
				return n, NeedMore, err
			}
			line = line[:len(line)-2]
			switch p.state {
			case chunkSize:
				size, ext, _ := bytes.Cut(line, []byte(";"))
				length, ok := number(size, 16)
				if !ok || !validValue(ext) {
					return n, NeedMore, ErrMalformed
				}
				p.state, p.left = chunkData, length
				if length == 0 {
					p.state = trailers
				}
			case chunkCRLF:
				p.state = chunkSize
			case trailers:
				if len(line) == 0 {
					p.state = end
					continue
				}
				if _, _, ok := splitField(line); !ok {
					return n, NeedMore, ErrMalformed
				}
				p.trailerBytes += len(line) + 2
				p.Data = line
				return n, Trailer, nil
			}
		}
	}
}

var (
	crlf      = []byte("\r\n")
	headerEnd = []byte("\r\n\r\n")
)

// take borrows a complete block directly. For a fragmented one, only
// inspect the delimiter overlap and new input. Never stash a body prefix.
func (p *Parser) take(b, delim []byte, limit int) ([]byte, int, error) {
	buf := p.fragment
	space := limit - len(buf)
	if space <= 0 {
		return nil, 0, ErrHeaderTooLarge
	}
	if len(b) > space {
		b = b[:space]
	}
	end := 0
	if len(buf) > 0 {
		for i := len(delim) - 1; i > 0; i-- {
			if bytes.HasSuffix(buf, delim[:i]) && bytes.HasPrefix(b, delim[i:]) {
				end = len(delim) - i
				break
			}
		}
	}
	if end == 0 {
		if before, _, ok := bytes.Cut(b, delim); ok {
			end = len(before) + len(delim)
		}
	}
	if end == 0 {
		if len(b) == space {
			return nil, len(b), ErrHeaderTooLarge
		}
		p.fragment = append(buf, b...)
		return nil, len(b), nil
	}
	if len(buf) == 0 {
		return b[:end:end], end, nil
	}
	raw := append(buf, b[:end]...)
	p.fragment = raw[:0]
	return raw, end, nil
}

func number(b []byte, base int64) (int64, bool) {
	var n int64
	for _, c := range b {
		var d int64
		switch {
		case '0' <= c && c <= '9':
			d = int64(c - '0')
		case base == 16 && 'a' <= c|32 && c|32 <= 'f':
			d = int64((c|32)-'a') + 10
		default:
			return 0, false
		}
		if n > (math.MaxInt64-d)/base {
			return 0, false
		}
		n = n*base + d
	}
	return n, len(b) > 0
}

package http

import "bytes"

// Header contains the start line and framing of a request or response.
// Raw includes the final empty line. ContentLength is -1 when absent.
// A HEAD response can advertise a length without delivering any Body.
type Header struct {
	Raw, Method, Target, Host []byte
	Status                    int
	ContentLength             int64
	Chunked, Close, UntilEOF  bool

	fields, connection []byte
	strip, upgrade     bool
}

// Get returns the first field with this name, ignoring case. Use Visit
// when repeated values matter. Both methods borrow the original input.
func (h *Header) Get(name string) []byte {
	for b := h.fields; len(b) != 0; {
		var key, value []byte
		key, value, b = nextField(b)
		if equal(key, name) {
			return value
		}
	}
	return nil
}

// Visit visits the fields in wire order.
func (h *Header) Visit(fn func(name, value []byte)) {
	for b := h.fields; len(b) != 0; {
		var key, value []byte
		key, value, b = nextField(b)
		fn(key, value)
	}
}

func (h *Header) parse(raw []byte, response bool) error {
	line, fields, _ := bytes.Cut(raw, crlf)
	h.Raw, h.fields, h.ContentLength = raw, fields[:len(fields)-2], -1
	first, tail, ok := bytes.Cut(line, []byte(" "))
	second, last, space := bytes.Cut(tail, []byte(" "))
	if !ok || !space {
		return ErrMalformed
	}
	if response {
		code, valid := number(second, 10)
		if string(first) != "HTTP/1.1" || !valid || len(second) != 3 || code < 100 || code > 599 || !validValue(last) {
			return ErrMalformed
		}
		h.Status = int(code)
	} else {
		if !token(first) || len(second) == 0 || string(last) != "HTTP/1.1" {
			return ErrMalformed
		}
		for _, c := range second {
			if c <= ' ' || c == 127 || c == '#' {
				return ErrMalformed
			}
		}
		h.Method, h.Target = first, second
	}
	for b := h.fields; len(b) > 0; {
		var key, value []byte
		key, value, b = nextField(b)
		if key == nil {
			return ErrMalformed
		}
		switch {
		case equal(key, "Host"):
			if h.Host != nil || len(value) == 0 || bytes.IndexAny(value, " \t,/@?#\\") >= 0 {
				return ErrMalformed
			}
			h.Host = value
		case equal(key, "Content-Length"):
			if h.ContentLength >= 0 || h.Chunked {
				return ErrMalformed
			}
			length, ok := number(value, 10)
			if !ok {
				return ErrMalformed
			}
			h.ContentLength = length
		case equal(key, "Transfer-Encoding"):
			if h.ContentLength >= 0 || h.Chunked {
				return ErrMalformed
			}
			if !equal(value, "chunked") {
				return ErrUnsupported
			}
			h.Chunked = true
		case equal(key, "Connection"):
			if h.connection != nil || len(value) == 0 || len(value) > 256 {
				return ErrMalformed
			}
			h.connection, h.strip = value, true
			for {
				name, rest, more := bytes.Cut(value, []byte(","))
				name = trim(name)
				if !token(name) || equal(name, "Host") || equal(name, "Content-Length") || equal(name, "Transfer-Encoding") {
					return ErrMalformed
				}
				if equal(name, "close") {
					h.Close = true
				}
				if !more {
					break
				}
				value = rest
			}
		case hopField(key):
			h.strip = true
			if equal(key, "Upgrade") {
				h.upgrade = true
			}
		}
	}
	if !response && h.Host == nil {
		return ErrMalformed
	}
	if response && (h.Status < 200 || h.Status == 204) && (h.Chunked || h.ContentLength >= 0) {
		return ErrMalformed
	}
	return nil
}

func nextField(b []byte) (key, value, rest []byte) {
	line, rest, _ := bytes.Cut(b, crlf)
	key, value, ok := splitField(line)
	if !ok {
		return nil, nil, nil
	}
	return key, value, rest
}

func splitField(line []byte) (key, value []byte, ok bool) {
	key, value, ok = bytes.Cut(line, []byte(":"))
	return key, trim(value), ok && token(key) && validValue(value)
}

func token(b []byte) bool {
	for _, c := range b {
		if c >= '0' && c <= '9' || c|32 >= 'a' && c|32 <= 'z' {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', 39, '*', '+', '-', '.', '^', '_', 96, '|', '~':
		default:
			return false
		}
	}
	return len(b) > 0
}

func validValue(b []byte) bool {
	for _, c := range b {
		if c < ' ' && c != '\t' || c == 127 {
			return false
		}
	}
	return true
}

func equal(b []byte, name string) bool {
	return len(b) == len(name) && bytes.EqualFold(b, []byte(name))
}

func trim(b []byte) []byte { return bytes.Trim(b, " \t") }

func hopField(key []byte) bool {
	return equal(key, "Connection") || equal(key, "Keep-Alive") || equal(key, "Proxy-Connection") ||
		equal(key, "TE") || equal(key, "Trailer") || equal(key, "Upgrade") ||
		equal(key, "Proxy-Authorization") || equal(key, "Proxy-Authenticate")
}

func nominated(names, key []byte) bool {
	for len(names) != 0 {
		name, rest, _ := bytes.Cut(names, []byte(","))
		if bytes.EqualFold(trim(name), key) {
			return true
		}
		names = rest
	}
	return false
}

// appendForward drops hop-specific fields, including ones nominated by
// Connection. Chunked messages are re-encoded by the outgoing hop.
func (h *Header) appendForward(dst []byte, close bool) []byte {
	if !h.strip && !close {
		return append(dst, h.Raw...)
	}
	dst = append(dst, h.Raw[:len(h.Raw)-len(h.fields)-2]...)
	for b := h.fields; len(b) > 0; {
		line, rest, _ := bytes.Cut(b, crlf)
		name, _, _ := bytes.Cut(line, []byte(":"))
		if !hopField(name) && !nominated(h.connection, name) {
			dst = append(dst, line...)
			dst = append(dst, crlf...)
		}
		b = rest
	}
	if close {
		dst = append(dst, "Connection: close\r\n"...)
	}
	return append(dst, crlf...)
}

package http

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

const get = "GET /hello?q=1 HTTP/1.1\r\nHost: local\r\nAccept: */*\r\n\r\n"
const post = "POST / HTTP/1.1\r\nHost: app\r\nContent-Length: 5\r\n\r\n"
const chunked = "PUT / HTTP/1.1\r\nHost: app\r\nTransfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n"
const chunks = "3;ext=1\r\nabc\r\nA\r\n0123456789\r\n0\r\nX-End: yes\r\n\r\n"

func TestRequestFragments(t *testing.T) {
	wire := []byte(post + "hello" + chunked + chunks + get)
	for size := 1; size <= len(wire); size++ {
		var p Parser
		var body, trailer bytes.Buffer
		var heads, ends int
		for data := wire; len(data) > 0; {
			n := size
			if n > len(data) {
				n = len(data)
			}
			b := data[:n]
			data = data[n:]
			for {
				used, kind, err := p.Next(b)
				if err != nil {
					t.Fatalf("size %d, left %q: %v", size, b, err)
				}
				b = b[used:]
				if kind == NeedMore {
					if len(b) != 0 {
						t.Fatal("leftover bytes")
					}
					break
				}
				switch kind {
				case Headers:
					heads++
					h := &p.Header
					if heads == 3 && (string(h.Method) != "GET" || string(h.Target) != "/hello?q=1" || string(h.Host) != "local" || string(h.Get("aCcEPT")) != "*/*") {
						t.Fatalf("%+v", h)
					}
				case Body:
					body.Write(p.Data)
				case Trailer:
					trailer.Write(p.Data)
				case MessageEnd:
					ends++
				}
			}
		}
		if heads != 3 || ends != 3 || body.String() != "helloabc0123456789" || trailer.String() != "X-End: yes" || p.fragment != nil {
			t.Fatalf("size=%d headers=%d ends=%d body=%q trailer=%q", size, heads, ends, body.String(), trailer.String())
		}
	}
}

func TestDirectBody(t *testing.T) {
	var p Parser
	n, k, err := p.Next([]byte(post + "hello" + get))
	if err != nil || k != Headers || n != len(post) || p.Remaining() != 5 {
		t.Fatal(n, k, err)
	}
	if p.AdvanceBody(6) == nil || p.AdvanceBody(-1) == nil || p.AdvanceBody(3) != nil || p.Remaining() != 2 {
		t.Fatal(p.Remaining())
	}
	if err := p.EOF(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if p.AdvanceBody(2) != nil {
		t.Fatal("advance")
	}
	if n, k, err := p.Next([]byte(get)); n != 0 || k != MessageEnd || err != nil {
		t.Fatal(n, k, err)
	}
}

func TestResponseFraming(t *testing.T) {
	var p Parser
	p.ResetResponse(true)
	b := []byte("HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 999\r\n\r\nHTTP/1.1 304 Not Modified\r\n\r\n")
	for _, code := range []int{100, 200, 304} {
		n, k, err := p.Next(b)
		if err != nil || k != Headers || p.Header.Status != code || p.Remaining() != 0 {
			t.Fatal(n, k, err, code)
		}
		b = b[n:]
		if n, k, err = p.Next(b); err != nil || k != MessageEnd || n != 0 {
			t.Fatal(n, k, err)
		}
	}
	p.ResetResponse(false)
	if _, k, err := p.Next([]byte("HTTP/1.1 200 OK\r\n\r\n")); k != Headers || err != nil || !p.Header.UntilEOF {
		t.Fatal(k, err)
	}
	if _, k, err := p.Next([]byte("end")); k != Body || err != nil || string(p.Data) != "end" {
		t.Fatal(k, err)
	}
	if err := p.EOF(); err != nil {
		t.Fatal(err)
	}
	if _, k, err := p.Next(nil); k != MessageEnd || err != nil {
		t.Fatal(k, err)
	}
}

func TestParserLimits(t *testing.T) {
	for _, wire := range []string{
		"GET / HTTP/1.1\r\n\r\n", "GET / HTTP/1.1\r\nHost: x\r\nHost: y\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: x\r\n X: y\r\n\r\n",
		strings.Replace(post, "5", "9223372036854775808", 1), strings.Replace(post, "5", "-1", 1),
		strings.Replace(post, "5", "5\r\nContent-Length: 5", 1),
		strings.Replace(post, "5", "5\r\nTransfer-Encoding: chunked", 1),
		strings.Replace(get, "Accept: */*", "Connection: Host", 1),
		chunked + "xyz\r\n", chunked + "1\r\na\nX", chunked + "8000000000000000\r\n", chunked + "0\r\ntrailer\r\n",
	} {
		var p Parser
		for b := []byte(wire); ; {
			n, k, err := p.Next(b)
			if err != nil {
				break
			}
			if k == NeedMore || k == MessageEnd {
				t.Fatalf("accepted %q", wire)
			}
			b = b[n:]
		}
	}
	p := Parser{MaxHeaderBytes: len(get)}
	if _, _, err := p.Next([]byte(get + get)); err != nil {
		t.Fatal(err)
	}
	p = Parser{MaxHeaderBytes: len(get) - 1}
	for i := range get[:len(get)-1] {
		_, _, err := p.Next([]byte(get[i : i+1]))
		if (i == len(get)-2) != errors.Is(err, ErrHeaderTooLarge) {
			t.Fatal(i, err)
		}
	}
}

func TestForwardFields(t *testing.T) {
	var p Parser
	wire := "GET / HTTP/1.1\r\nHost: origin\r\nConnection: keep-alive, x-local\r\nX-Local: remove\r\nKeep-Alive: timeout=30\r\nX-A: a\r\nX-A: b\r\n\r\n"
	_, _, err := p.Next([]byte(wire))
	if err != nil {
		t.Fatal(err)
	}
	want := "GET / HTTP/1.1\r\nHost: origin\r\nX-A: a\r\nX-A: b\r\nConnection: close\r\n\r\n"
	if got := string(p.Header.appendForward(nil, true)); got != want {
		t.Fatalf("%q", got)
	}
}

func BenchmarkParser(b *testing.B) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"GET", []byte(get)}, {"Fixed64K", append([]byte(strings.Replace(post, "5", "65536", 1)), make([]byte, 65536)...)},
		{"Chunked", []byte(chunked + chunks)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var p Parser
				for data := tc.data; ; {
					n, k, err := p.Next(data)
					if err != nil || k == NeedMore {
						b.Fatal(err)
					}
					if k == MessageEnd {
						break
					}
					data = data[n:]
				}
			}
		})
	}
}

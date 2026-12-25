package http

import (
	"bytes"
	"errors"
	stdhttp "net/http"
	"testing"

	"github.com/nyan233/ddio"
)

type recordingStream struct {
	ddio.StreamConn
	out    bytes.Buffer
	writes int
	err    error
}

func (s *recordingStream) Write(p []byte) (int, error) {
	return s.SendMsg(p)
}

func (s *recordingStream) SendMsg(parts ...[]byte) (int, error) {
	s.writes++
	if s.err != nil {
		return 0, s.err
	}
	n := s.out.Len()
	for _, part := range parts {
		s.out.Write(part)
	}
	return s.out.Len() - n, nil
}

func TestResponseFirstWrite(t *testing.T) {
	for _, tc := range []struct {
		name, length string
		head         bool
		wantErr      error
		first, final string
	}{
		{"fixed", "5", false, nil, "abc", "abcde"},
		{"chunked", "", false, nil, "3\r\nabc\r\n", "3\r\nabc\r\n2\r\nde\r\n0\r\n\r\n"},
		{"head", "3", true, nil, "", ""},
		{"oversize", "2", false, stdhttp.ErrContentLength, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := new(recordingStream)
			w := responseWriter{conn: s, head: tc.head}
			if tc.length != "" {
				w.Header().Set("Content-Length", tc.length)
			}
			n, err := w.Write([]byte("abc"))
			if err != tc.wantErr || (err == nil && n != 3) || (err != nil && n != 0) {
				t.Fatalf("first write = %d, %v", n, err)
			}
			header, body, ok := bytes.Cut(s.out.Bytes(), []byte("\r\n\r\n"))
			if !ok || !bytes.HasPrefix(header, []byte("HTTP/1.1 200 OK\r\n")) || string(body) != tc.first || s.writes != 1 {
				t.Fatalf("%d submissions: %q", s.writes, s.out.String())
			}
			if !tc.head && err == nil {
				if n, err := w.Write([]byte("de")); err != nil || n != 2 {
					t.Fatalf("second write = %d, %v", n, err)
				}
			}
			w.finish()
			_, body, _ = bytes.Cut(s.out.Bytes(), []byte("\r\n\r\n"))
			if string(body) != tc.final {
				t.Fatalf("final body = %q", body)
			}
		})
	}
}

func TestResponseWriteError(t *testing.T) {
	s := &recordingStream{err: errors.New("closed")}
	w := responseWriter{conn: s}
	for i := 0; i < 2; i++ {
		if n, err := w.Write([]byte("abc")); n != 0 || err != s.err {
			t.Fatalf("write = %d, %v", n, err)
		}
	}
	w.finish()
	if s.writes != 1 {
		t.Fatalf("retried a failed write %d times", s.writes)
	}
}

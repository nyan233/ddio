package http

import (
	"bytes"
	"errors"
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

func TestReply(t *testing.T) {
	for _, tc := range []struct {
		method             string
		status             int
		body, length, want string
	}{
		{"GET", 201, "abc", "3", "abc"},
		{"HEAD", 200, "abc", "3", ""},
		{"POST", 200, "", "0", ""},
		{"GET", 204, "", "", ""},
		{"GET", 304, "", "", ""},
	} {
		s := new(recordingStream)
		c := &Ctx{client: &client{conn: s}, header: Header{Method: []byte(tc.method), Close: true}}
		v := []byte("one")
		if err := c.AddHeader("X-Test", v); err != nil {
			t.Fatal(err)
		}
		v[0] = 'X'
		if err := c.AddHeader("X-Test", []byte("two")); err != nil {
			t.Fatal(err)
		}
		if err := c.Reply(tc.status, "text/plain", []byte(tc.body)); err != nil {
			t.Fatal(err)
		}
		head, body, ok := bytes.Cut(s.out.Bytes(), headerEnd)
		if !ok || !bytes.Contains(head, []byte("X-Test: one\r\nX-Test: two\r\n")) ||
			!bytes.Contains(head, []byte("Connection: close")) || string(body) != tc.want || s.writes != 1 {
			t.Fatalf("%s %d: %q", tc.method, tc.status, s.out.String())
		}
		if tc.length == "" {
			if bytes.Contains(head, []byte("Content-Length")) {
				t.Fatal(s.out.String())
			}
		} else if !bytes.Contains(head, []byte("Content-Length: "+tc.length)) {
			t.Fatal(s.out.String())
		}
		if c.Reply(200, "", nil) != ErrResponseSent || c.AddHeader("X-Late", nil) != ErrResponseSent || s.writes != 1 {
			t.Fatal("accepted a late response")
		}
	}
}

func TestResponseValidation(t *testing.T) {
	s := new(recordingStream)
	c := &Ctx{client: &client{conn: s}}
	for _, k := range []string{"", "bad key", "X-Test\r\nX-Injected", "coNTent-Length", "Transfer-Encoding", "Trailer", "Connection", "Content-Type", "Upgrade"} {
		if err := c.AddHeader(k, nil); err != ErrInvalidResponse {
			t.Fatalf("accepted %q", k)
		}
	}
	if c.AddHeader("X-Test", []byte("bad\nline")) != ErrInvalidResponse || c.Reply(200, "bad\rtype", nil) != ErrInvalidResponse {
		t.Fatal("invalid field accepted")
	}
	for _, status := range []int{0, 100, 101, 204, 205, 304, 600} {
		if c.Reply(status, "", []byte("body")) != ErrInvalidResponse {
			t.Fatalf("accepted response %d", status)
		}
	}
	if s.writes != 0 {
		t.Fatal("invalid response submitted")
	}
	s.err = errors.New("closed")
	if err := c.Reply(200, "", nil); err != s.err {
		t.Fatal(err)
	}
	if err := c.Reply(200, "", nil); err != ErrResponseSent || s.writes != 1 {
		t.Fatal("retried failed write")
	}
}

func TestStreamWrite(t *testing.T) {
	for _, m := range []string{"HEAD", "GET"} {
		s := new(recordingStream)
		c := &Ctx{client: &client{conn: s}, header: Header{Method: []byte(m)}}
		w, err := c.Stream(201, "text/plain")
		if err != nil || s.writes != 1 {
			t.Fatal(err, s.writes)
		}
		for _, part := range []string{"abc", "", "de"} {
			if n, err := w.Write([]byte(part)); n != len(part) || err != nil {
				t.Fatal(n, err)
			}
		}
		if _, err := c.Stream(200, ""); err != ErrResponseSent {
			t.Fatal(err)
		}
		head, b, _ := bytes.Cut(s.out.Bytes(), headerEnd)
		if m == "HEAD" {
			if len(b) != 0 || s.writes != 1 {
				t.Fatal(s.out.String())
			}
			continue
		}
		if !bytes.Contains(head, []byte("Transfer-Encoding: chunked")) || string(b) != "3\r\nabc\r\n2\r\nde\r\n" || s.writes != 3 {
			t.Fatal(s.out.String())
		}
		s.err = errors.New("closed")
		if _, err := w.Write([]byte("x")); err != s.err {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("x")); err != s.err || s.writes != 4 {
			t.Fatal(err, s.writes)
		}
	}
}

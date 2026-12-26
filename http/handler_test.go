package http

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"testing"
	"time"
)

func TestHandlerDoesNotBlockReactor(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	defer closeIfOpen(release)
	cfg := ServerConfig{Handler: func(c *Ctx) {
		if string(c.Method()) == "POST" {
			close(started)
			<-release
			c.Reply(200, "text/plain", c.Body())
			return
		}
		c.Reply(204, "", nil)
	}}
	cfg.Engine.Reactors = 1
	srv := server(t, cfg)
	slow := dialServer(t, srv)
	if _, err := io.WriteString(slow, post+"hello"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not start")
	}
	fast := dialServer(t, srv)
	fast.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(fast, get); err != nil {
		t.Fatal(err)
	}
	readResponse(t, bufio.NewReader(fast), "GET", 204)
	close(release)
	if got := readResponse(t, bufio.NewReader(slow), "POST", 200); string(got) != "hello" {
		t.Fatalf("slow request body = %q", got)
	}
}

func TestHandlerPipeline(t *testing.T) {
	srv := server(t, ServerConfig{Handler: func(c *Ctx) {
		if string(c.Target()) != "/hello?q=1" {
			c.Reply(404, "", nil)
			return
		}
		if string(c.Header("host")) != "local" || string(c.Header("Accept")) != "*/*" || c.RemoteAddr() == nil || c.Context().Err() != nil {
			t.Error("unexpected request")
		}
		c.Reply(201, "text/plain", []byte("hello"))
	}})
	c := dialServer(t, srv)
	_, err := io.WriteString(c, "HEAD"+get[3:]+get+"GET /missing HTTP/1.1\r\nHost: app\r\nConnection: close\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(c)
	readResponse(t, r, "HEAD", 201)
	if b := readResponse(t, r, "GET", 201); string(b) != "hello" {
		t.Fatal(string(b))
	}
	readResponse(t, r, "GET", 404)
	if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if st := srv.Stats(); st.Requests != 3 || st.Dials != 0 {
		t.Fatal(st)
	}
}

func TestHandlerStreaming(t *testing.T) {
	const size = 256 << 10
	payload := bytes.Repeat([]byte("abcd"), size/4)
	for _, chunk := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunked=%t", chunk), func(t *testing.T) {
			srv := server(t, ServerConfig{StreamBody: true, Handler: func(c *Ctx) {
				c.AddHeader("X-Test", []byte("stream"))
				var prefix [3]byte
				if _, err := io.ReadFull(c, prefix[:]); err != nil {
					t.Error(err)
					return
				}
				if c.Body() != nil {
					t.Error("streamed input exposed as a buffered body")
				}
				w, err := c.Stream(200, "application/octet-stream")
				if err != nil {
					t.Error(err)
					return
				}
				w.Write(prefix[:])
				if _, err := io.Copy(w, c); err != nil {
					t.Error(err)
				}
			}})
			c := dialServer(t, srv)
			rc := bufio.NewReader(c)
			framing := fmt.Sprintf("Content-Length: %d", len(payload)+3)
			if chunk {
				framing = "Transfer-Encoding: chunked"
			}
			fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: local\r\nExpect: 100-continue\r\n%s\r\n\r\n", framing)
			readResponse(t, rc, "POST", 100)
			if chunk {
				fmt.Fprintf(c, "%x\r\n", len(payload)+3)
			}
			io.WriteString(c, "abc")
			resp, err := stdhttp.ReadResponse(rc, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var got [3]byte
			if _, err := io.ReadFull(resp.Body, got[:]); err != nil || string(got[:]) != "abc" || resp.Header.Get("X-Test") != "stream" {
				t.Fatal(got, err)
			}
			if _, err := c.Write(payload); err != nil {
				t.Fatal(err)
			}
			if chunk {
				io.WriteString(c, "\r\n0\r\n\r\n")
			}
			b, err := io.ReadAll(resp.Body)
			if err != nil || !bytes.Equal(b, payload) {
				t.Fatal(len(b), err)
			}
		})
	}
}

func TestMixedHandlers(t *testing.T) {
	addr := origin(t, func(w stdhttp.ResponseWriter, r *stdhttp.Request) { io.WriteString(w, "remote") })
	srv := server(t, ServerConfig{
		Handler: func(c *Ctx) { c.Reply(200, "", []byte("local")) },
		Proxy: &ReverseProxy{Route: func(h *Header) string {
			if string(h.Target) == "/remote" {
				return addr
			}
			return ""
		}},
	})
	c := dialServer(t, srv)
	io.WriteString(c, get+"GET /remote HTTP/1.1\r\nHost: app\r\n\r\n"+get)
	reader := bufio.NewReader(c)
	for _, want := range []string{"local", "remote", "local"} {
		if got := readResponse(t, reader, "GET", 200); string(got) != want {
			t.Fatalf("%q != %q", got, want)
		}
	}
	if st := srv.Stats(); st.Requests != 3 || st.Dials != 1 {
		t.Fatal(st)
	}
}

func TestHandlerCanceledDuringUpload(t *testing.T) {
	done := make(chan error, 1)
	started := make(chan struct{})
	srv := server(t, ServerConfig{StreamBody: true, Handler: func(c *Ctx) {
		close(started)
		_, err := io.ReadAll(c)
		<-c.Context().Done()
		done <- err
	}})
	c := dialServer(t, srv)
	io.WriteString(c, post+"he")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not start")
	}
	c.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("unexpected EOF not detected")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("handler left blocked")
	}
}

func TestBufferedBodies(t *testing.T) {
	srv := server(t, ServerConfig{Handler: func(c *Ctx) {
		if string(c.Header("host")) != "app" || string(c.Target()) != "/" || (string(c.Method()) != "POST" && string(c.Method()) != "PUT") {
			t.Error("lost request metadata")
		}
		var values []string
		c.VisitHeaders(func(k, v []byte) {
			if string(k) == "X-Test" {
				values = append(values, string(v))
			}
		})
		if fmt.Sprint(values) != "[a b]" {
			t.Errorf("fields %q", values)
		}
		if c.Context() != c.Context() {
			t.Error("unstable context")
		}
		got, err := io.ReadAll(c)
		if err != nil || !bytes.Equal(got, c.Body()) {
			t.Error("inconsistent buffered body", err)
		}
		c.AddHeader("X-Copy", c.Header("x-test"))
		if err := c.Reply(200, "application/octet-stream", c.Body()); err != nil {
			t.Error(err)
		}
	}})
	conn := dialServer(t, srv)
	r := bufio.NewReader(conn)
	p := bytes.Repeat([]byte("xyz"), 41<<10)
	for _, chunk := range []bool{false, true} {
		framing := fmt.Sprintf("Content-Length: %d", len(p))
		if chunk {
			framing = "Transfer-Encoding: chunked"
		}
		fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: app\r\nX-Test: a\r\nX-Test: b\r\nExpect: 100-continue\r\n%s\r\n\r\n", framing)
		readResponse(t, r, "POST", 100)
		if chunk {
			fmt.Fprintf(conn, "3\r\nxyz\r\n%x;ext=1\r\n", len(p)-3)
		}
		start := 0
		if chunk {
			start = 3
		}
		if _, err := conn.Write(p[start:]); err != nil {
			t.Fatal(err)
		}
		if chunk {
			io.WriteString(conn, "\r\n0\r\nX-End: ok\r\n\r\n")
		}
		if b := readResponse(t, r, "POST", 200); !bytes.Equal(b, p) {
			t.Fatal("incorrect fragmented body", len(b))
		}
	}
	// Two complete messages in the same read, including a trailer.
	fields := "X-Test: a\r\nX-Test: b\r\n"
	wire := "PUT / HTTP/1.1\r\nHost: app\r\n" + fields + "Transfer-Encoding: chunked\r\n\r\n" + chunks +
		"POST / HTTP/1.1\r\nHost: app\r\n" + fields + "Content-Length: 5\r\n\r\nhello"
	io.WriteString(conn, wire)
	for _, want := range []string{"abc0123456789", "hello"} {
		resp, err := stdhttp.ReadResponse(r, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.Header.Get("X-Copy") != "a" || string(b) != want {
			t.Fatal(resp.Header, string(b), err)
		}
	}
}

func TestBodyLimitAndExpect(t *testing.T) {
	srv := server(t, ServerConfig{MaxBodyBytes: 5, Handler: func(c *Ctx) {
		if string(c.Body()) != "hello" {
			t.Error("handler received invalid request")
		}
		c.Reply(200, "", c.Body())
	}})
	for _, tc := range []struct {
		wire   string
		status int
	}{
		{"Expect: 100-continue\r\nContent-Length: 6\r\n\r\n", 413},
		{"Expect: unknown\r\nContent-Length: 5\r\n\r\n", 417},
		{"Transfer-Encoding: chunked\r\n\r\n3\r\nfoo\r\n3\r\nbar\r\n0\r\n\r\n", 413},
		{"Transfer-Encoding: chunked\r\n\r\nZ\r\n", 400},
		{"Content-Length: 5\r\n\r\nhello", 200},
	} {
		conn := dialServer(t, srv)
		io.WriteString(conn, "POST / HTTP/1.1\r\nHost: app\r\n"+tc.wire)
		readResponse(t, bufio.NewReader(conn), "POST", tc.status)
		conn.Close()
	}
}

func TestHandlerFailure(t *testing.T) {
	srv := server(t, ServerConfig{Handler: func(c *Ctx) {
		switch string(c.Target()) {
		case "/fail":
			panic("before reply")
		case "/sent":
			c.Reply(200, "", []byte("ok"))
			panic("after reply")
		}
	}})
	for _, uri := range []string{"/fail", "/sent", "/missing"} {
		conn := dialServer(t, srv)
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: app\r\n\r\n", uri)
		r := bufio.NewReader(conn)
		status := 500
		if uri == "/sent" {
			status = 200
		}
		readResponse(t, r, "GET", status)
		if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
			t.Fatal("expected close after a single response", err)
		}
	}
}

func TestCanceledHandlerKeepsInput(t *testing.T) {
	started, done, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	exited := make(chan struct{})
	defer closeIfOpen(release)
	srv := server(t, ServerConfig{Handler: func(c *Ctx) {
		if string(c.Method()) == "GET" {
			c.Reply(204, "", nil)
			return
		}
		ctx := c.Context()
		close(started)
		<-ctx.Done()
		if string(c.Body()) != "hello" || string(c.Header("Host")) != "app" {
			t.Error("canceled input reused")
		}
		close(done)
		<-release
		if string(c.Body()) != "hello" || string(c.Method()) != "POST" {
			t.Error("input released before return")
		}
		close(exited)
	}})
	conn := dialServer(t, srv)
	io.WriteString(conn, post+"hello")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not start")
	}
	conn.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not observe disconnect")
	}
	other := dialServer(t, srv)
	io.WriteString(other, get)
	readResponse(t, bufio.NewReader(other), "GET", 204)
	close(release)
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled handler did not exit")
	}
}

func TestStreamThenPipeline(t *testing.T) {
	srv := server(t, ServerConfig{Handler: func(c *Ctx) {
		w, err := c.Stream(200, "text/plain")
		if err != nil {
			t.Error(err)
			return
		}
		w.Write(c.Method())
		w.Write(c.Body())
	}})
	conn := dialServer(t, srv)
	io.WriteString(conn, "HEAD"+get[3:]+post+"hello"+get)
	r := bufio.NewReader(conn)
	readResponse(t, r, "HEAD", 200)
	if got := string(readResponse(t, r, "POST", 200)); got != "POSThello" {
		t.Fatal(got)
	}
	if got := string(readResponse(t, r, "GET", 200)); got != "GET" {
		t.Fatal(got)
	}
}

func TestStreamBodyLimit(t *testing.T) {
	started := make(chan struct{})
	done := make(chan error, 1)
	srv := server(t, ServerConfig{StreamBody: true, MaxBodyBytes: 5, Handler: func(c *Ctx) {
		var p [3]byte
		if _, err := io.ReadFull(c, p[:]); err != nil {
			t.Error(err)
		}
		close(started)
		_, err := io.ReadAll(c)
		done <- err
	}})
	conn := dialServer(t, srv)
	io.WriteString(conn, chunked+"3\r\nabc\r\n")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("stream not consumed")
	}
	io.WriteString(conn, "3\r\ndef\r\n0\r\n\r\n")
	readResponse(t, bufio.NewReader(conn), "PUT", 413)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("excess body accepted")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not wake up")
	}
}

func TestLongHandlerPipeline(t *testing.T) {
	srv := server(t, ServerConfig{Handler: func(c *Ctx) {
		c.Reply(200, "text/plain", c.Target())
	}})
	const n = 900
	conn := dialServer(t, srv)
	var buf bytes.Buffer
	for i := 0; i < n; i++ {
		fmt.Fprintf(&buf, "GET /%d HTTP/1.1\r\nHost: x\r\n\r\n", i)
	}
	if _, err := buf.WriteTo(conn); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	for i := 0; i < n; i++ {
		if got := readResponse(t, r, "GET", 200); string(got) != fmt.Sprintf("/%d", i) {
			t.Fatalf("response %d = %q", i, got)
		}
	}
}

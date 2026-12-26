package http

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	std "net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nyan233/ddio"
)

func server(t testing.TB, cfg ServerConfig) *Server {
	t.Helper()
	cfg.Engine.MultiAddr = []string{"127.0.0.1:0"}
	if cfg.Engine.Reactors == 0 {
		cfg.Engine.Reactors = 2
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
	})
	return srv
}

func dialServer(t testing.TB, srv *Server) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", srv.Addrs()[0].String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(15 * time.Second))
	return c
}

func origin(t testing.TB, h std.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.Listener.Addr().String()
}

func readResponse(t testing.TB, r *bufio.Reader, method string, status int) []byte {
	t.Helper()
	res, err := std.ReadResponse(r, &std.Request{Method: method})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != status {
		t.Fatalf("%s: body length=%d err=%v", res.Status, len(body), err)
	}
	return body
}

func TestServerPipelineAndRoutes(t *testing.T) {
	a := origin(t, func(w std.ResponseWriter, r *std.Request) {
		if r.Host != "app" && r.Host != "local" || r.Header.Get("X-Remove") != "" {
			t.Errorf("unexpected headers: %q %v", r.Host, r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		w.Write([]byte(r.Method + " "))
		w.(std.Flusher).Flush()
		w.Write(body)
	})
	b := origin(t, func(w std.ResponseWriter, r *std.Request) { io.WriteString(w, "second") })
	for _, backend := range []ddio.Backend{ddio.Auto, ddio.Poll} {
		srv := server(t, ServerConfig{Engine: ddio.EngineConfig{Backend: backend}, Proxy: &ReverseProxy{Route: func(h *Header) string {
			if string(h.Target) == "/second" {
				return b
			}
			return a
		}}})
		c := dialServer(t, srv)
		r := bufio.NewReader(c)
		wire := post + "hello" + chunked + chunks + "HEAD / HTTP/1.1\r\nHost: app\r\n\r\n" + get + "GET /second HTTP/1.1\r\nHost: app\r\nConnection: close, X-Remove\r\nX-Remove: true\r\n\r\n"
		if _, err := io.WriteString(c, wire); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ method, want string }{{"POST", "POST hello"}, {"PUT", "PUT abc0123456789"}, {"HEAD", ""}, {"GET", "GET "}, {"GET", "second"}} {
			if got := string(readResponse(t, r, tc.method, 200)); got != tc.want {
				t.Fatalf("%q != %q", got, tc.want)
			}
		}
		if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
			t.Fatalf("expected close: %v", err)
		}
		if st := srv.Stats(); st.Requests != 5 || st.Dials != 2 || st.Reused != 3 {
			t.Fatal(st)
		}
	}
}

// Neither peer releases its suffix until the other has received the prefix.
func TestServerStreamsBothWays(t *testing.T) {
	const size = 1 << 20
	const prefix = "start"
	upload := bytes.Repeat([]byte("abC0"), size/4)
	download := bytes.Repeat([]byte("uV34"), size/4)
	for _, chunked := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunked=%t", chunked), func(t *testing.T) {
			first := make(chan struct{})
			resume := make(chan struct{})
			addr := origin(t, func(w std.ResponseWriter, r *std.Request) {
				var buf [len(prefix)]byte
				if _, err := io.ReadFull(r.Body, buf[:]); err != nil || string(buf[:]) != prefix {
					t.Errorf("prefix %q: %v", buf, err)
					return
				}
				close(first)
				if b, err := io.ReadAll(r.Body); err != nil || !bytes.Equal(b, upload) {
					t.Errorf("upload len=%d err=%v", len(b), err)
					return
				}
				if !chunked {
					w.Header().Set("Content-Length", fmt.Sprint(len(prefix)+size))
				}
				io.WriteString(w, prefix)
				w.(std.Flusher).Flush()
				<-resume
				w.Write(download)
			})
			srv := server(t, ServerConfig{Proxy: &ReverseProxy{Target: addr}})
			c := dialServer(t, srv)
			defer closeIfOpen(resume)
			if chunked {
				fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: app\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s", len(prefix)+size, prefix)
			} else {
				fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: app\r\nContent-Length: %d\r\n\r\n%s", len(prefix)+size, prefix)
			}
			select {
			case <-first:
			case <-time.After(4 * time.Second):
				t.Fatal("upstream did not receive prefix")
			}
			if _, err := c.Write(upload); err != nil {
				t.Fatal(err)
			}
			if chunked {
				io.WriteString(c, "\r\n0\r\n\r\n")
			}
			resp, err := std.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var buf [len(prefix)]byte
			if _, err := io.ReadFull(resp.Body, buf[:]); err != nil || string(buf[:]) != prefix {
				t.Fatal(buf, err)
			}
			close(resume)
			if b, err := io.ReadAll(resp.Body); err != nil || !bytes.Equal(b, download) {
				t.Fatalf("download len=%d err=%v", len(b), err)
			}
			// The five-byte prefixes may arrive separately from their headers.
			if st := srv.Stats(); !chunked && st.CopyBytes < 2*size || chunked && st.CopyBytes != 0 {
				t.Fatal(st)
			}
		})
	}
}

func closeIfOpen(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func TestServerSlowReceiver(t *testing.T) {
	const size = 12 << 20
	body := bytes.Repeat([]byte("abcdefgh"), size/8)
	up := origin(t, func(w std.ResponseWriter, r *std.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		w.Write(body)
	})
	const threshold = 32 << 10
	srv := server(t, ServerConfig{Proxy: &ReverseProxy{Target: up, HighWaterBytes: threshold}, Engine: ddio.EngineConfig{MaxWriteBufferSize: 256 << 10}})
	c := dialServer(t, srv)
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: app\r\nConnection: close\r\n\r\n")
	deadline := time.Now().Add(5 * time.Second)
	for srv.Stats().ReadPauses == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	st := srv.Stats()
	if st.ReadPauses == 0 || st.QueuedBytes > threshold+(64<<10) {
		t.Fatalf("unexpected backpressure: %+v", st)
	}
	if got := readResponse(t, bufio.NewReader(c), "GET", 200); !bytes.Equal(got, body) {
		t.Fatalf("corrupt download (%d bytes), stats=%+v", len(got), srv.Stats())
	}
	t.Logf("slow receiver: %+v, completed: %+v", st, srv.Stats())
}

func TestServerFailures(t *testing.T) {
	srv := server(t, ServerConfig{MaxHeaderBytes: 100, Proxy: &ReverseProxy{Target: "invalid"}})
	for _, tc := range []struct {
		data string
		want int
	}{
		{get, 502},
		{strings.Repeat("x", 101), 431},
		{"GET / HTTP/1.1\r\n\r\n", 400},
		{"CONNECT app:443 HTTP/1.1\r\nHost: app\r\n\r\n", 501},
	} {
		c := dialServer(t, srv)
		io.WriteString(c, tc.data)
		readResponse(t, bufio.NewReader(c), "GET", tc.want)
	}
}

func TestServerConcurrentClients(t *testing.T) {
	addr := origin(t, func(w std.ResponseWriter, r *std.Request) { io.WriteString(w, r.URL.Path) })
	srv := server(t, ServerConfig{Proxy: &ReverseProxy{Target: addr, MaxIdleConns: 5}, Engine: ddio.EngineConfig{Reactors: 4}})
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		c := dialServer(t, srv)
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := bufio.NewReader(c)
			for j := 0; j < 32; j++ {
				path := fmt.Sprintf("/%d/%d", id, j)
				if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: app\r\n\r\n", path); err != nil {
					t.Error(err)
					return
				}
				resp, err := std.ReadResponse(r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || string(body) != path {
					t.Errorf("expected %q, got %q %v", path, body, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	if st := srv.Stats(); st.Requests != 24*32 || st.Reused == 0 {
		t.Fatal(st)
	}
}

func TestServerContinueAndBoundary(t *testing.T) {
	body := bytes.Repeat([]byte("foo"), 128<<10)
	up := origin(t, func(w std.ResponseWriter, r *std.Request) {
		if r.Method == "POST" {
			data, err := io.ReadAll(r.Body) // net/http emits 100 Continue on first read
			if err != nil || !bytes.Equal(data, body) {
				t.Errorf("bad upload length=%d err=%v", len(data), err)
			}
		}
		io.WriteString(w, r.Method)
	})
	srv := server(t, ServerConfig{Proxy: &ReverseProxy{Target: up}})
	c := dialServer(t, srv)
	r := bufio.NewReader(c)
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: app\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", len(body))
	readResponse(t, r, "POST", 100)
	if _, err := c.Write(append(body, get...)); err != nil {
		t.Fatal(err)
	}
	if got := string(readResponse(t, r, "POST", 200)); got != "POST" {
		t.Fatal(got)
	}
	if got := string(readResponse(t, r, "GET", 200)); got != "GET" {
		t.Fatal(got)
	}
	if st := srv.Stats(); st.CopyBytes != uint64(len(body)) || st.Requests != 2 {
		t.Fatal(st)
	}
}

func TestServerUpstreamFraming(t *testing.T) {
	for _, tc := range []struct {
		name, wire string
		status     int
		want       string
	}{
		{"untilEOF", "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\nstream", 200, "stream"},
		{"badHeader", "HTTP/1.1 200 OK\r\nContent-Length: NaN\r\n\r\n", 502, ""},
		{"early", "HTTP/1.1 413 Content Too Large\r\nContent-Length: 3\r\n\r\nbig", 413, "big"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := origin(t, func(w std.ResponseWriter, r *std.Request) {
				c, _, err := w.(std.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				io.WriteString(c, tc.wire)
			})
			srv := server(t, ServerConfig{Proxy: &ReverseProxy{Target: up}})
			c := dialServer(t, srv)
			r := bufio.NewReader(c)
			if tc.name == "early" {
				io.WriteString(c, post) // no body sent yet
			} else {
				io.WriteString(c, get)
			}
			if got := string(readResponse(t, r, "GET", tc.status)); got != tc.want {
				t.Fatal(got)
			}
			if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
				t.Fatal("expected close", err)
			}
		})
	}
}

func TestServerRequestTimeout(t *testing.T) {
	srv := server(t, ServerConfig{RequestTimeout: 50 * time.Millisecond})
	c := dialServer(t, srv)
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: ")
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var b [1]byte
	if _, err := c.Read(b[:]); !errors.Is(err, io.EOF) {
		t.Fatal("incomplete header should time out", err)
	}
	if srv.Stats().Dials != 0 {
		t.Fatal("dialed before complete header")
	}
}

func TestServerConfig(t *testing.T) {
	for _, cfg := range []ServerConfig{
		{Engine: ddio.EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Handler: ddio.Handler{OnRead: func(ddio.Conn) {}}}},
		{Engine: ddio.EngineConfig{MultiAddr: []string{"127.0.0.1:0"}}, MaxBodyBytes: -1},
		{}, {Engine: ddio.EngineConfig{MultiAddr: []string{"udp://127.0.0.1:0"}}},
		{Proxy: &ReverseProxy{Target: "udp4://127.0.0.1:1"}, Engine: ddio.EngineConfig{MultiAddr: []string{"127.0.0.1:0"}}},
		{Engine: ddio.EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, HandlerWorkers: 2}},
		{Engine: ddio.EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, MaxWriteBufferSize: 1024}, Proxy: &ReverseProxy{Target: "x", HighWaterBytes: 1024}},
	} {
		if srv, err := NewServer(cfg); err == nil {
			srv.Close()
			t.Fatalf("accepted %+v", cfg)
		}
	}
}

func TestServerSlowUpstream(t *testing.T) {
	const size = 12 << 20
	const threshold = 32 << 10
	resume := make(chan struct{})
	addr := origin(t, func(w std.ResponseWriter, r *std.Request) {
		<-resume
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n != size {
			t.Errorf("short upload: %d %v", n, err)
		}
		w.WriteHeader(204)
	})
	srv := server(t, ServerConfig{Proxy: &ReverseProxy{Target: addr, HighWaterBytes: threshold}, Engine: ddio.EngineConfig{MaxWriteBufferSize: 256 << 10}})
	c := dialServer(t, srv)
	defer closeIfOpen(resume)
	written := make(chan error, 1)
	go func() {
		if _, err := fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: app\r\nContent-Length: %d\r\n\r\n", size); err != nil {
			written <- err
			return
		}
		var block [32 << 10]byte
		for n := 0; n < size; n += len(block) {
			if _, err := c.Write(block[:]); err != nil {
				written <- err
				return
			}
		}
		written <- nil
	}()
	deadline := time.Now().Add(5 * time.Second)
	for srv.Stats().ReadPauses == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	st := srv.Stats()
	if st.ReadPauses == 0 || st.QueuedBytes > threshold+(64<<10) {
		t.Fatalf("unexpected backpressure: %+v", st)
	}
	close(resume)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	readResponse(t, bufio.NewReader(c), "POST", 204)
}

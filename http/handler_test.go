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

func TestServeMux(t *testing.T) {
	mux := stdhttp.NewServeMux()
	mux.HandleFunc("/hello", func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if r.Host != "local" || r.URL.Query().Get("q") != "1" || r.Header.Get("Accept") != "*/*" || r.RemoteAddr == "" {
			t.Errorf("unexpected request: %+v", r)
		}
		w.Header().Set("Content-Length", "5")
		w.WriteHeader(201)
		io.WriteString(w, "hello")
	})
	srv := server(t, ServerConfig{Handler: mux})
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
			srv := server(t, ServerConfig{Handler: HandlerFunc(func(w ResponseWriter, r *Request) {
				defer r.Body.Close()
				w.Header().Set("X-Test", "stream")
				var prefix [3]byte
				if _, err := io.ReadFull(r.Body, prefix[:]); err != nil {
					t.Error(err)
					return
				}
				w.Write(prefix[:])
				w.(stdhttp.Flusher).Flush()
				if _, err := io.Copy(w, r.Body); err != nil {
					t.Error(err)
				}
			})})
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
		Handler: HandlerFunc(func(w ResponseWriter, r *Request) { io.WriteString(w, "local") }),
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
	srv := server(t, ServerConfig{Handler: HandlerFunc(func(w ResponseWriter, r *Request) {
		close(started)
		_, err := io.ReadAll(r.Body)
		<-r.Context().Done()
		done <- err
	})})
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

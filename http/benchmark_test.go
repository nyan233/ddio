package http

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	std "net/http"
	"runtime"
	"sync"
	"testing"
	"time"
)

// Include header construction and submission, excluding socket I/O.
func BenchmarkReply(b *testing.B) {
	for _, size := range []int{256, 8192} {
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			data := bytes.Repeat([]byte{'a'}, size)
			s := new(recordingStream)
			cl := &client{conn: s}
			s.out.Grow(len(data) + 256)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.out.Reset()
				c := contexts.Get().(*Ctx)
				c.client = cl
				c.AddHeader("X-Request-ID", []byte("00112233445566778899aabbccddeeff"))
				c.AddHeader("Cache-Control", []byte("no-store"))
				if err := c.Reply(200, "application/json", data); err != nil {
					b.Fatal(err)
				}
				putCtx(c)
			}
			b.ReportMetric(float64(s.writes)/float64(b.N), "submits/op")
		})
	}
}

// BenchmarkHandler compares ddio/http and net/http using
// persistent connections. Reported allocations include the load generator.
func BenchmarkHandler(b *testing.B) {
	for _, size := range []int{256, 8192} {
		body := bytes.Repeat([]byte{'a'}, size)
		head := fmt.Sprintf("POST /echo HTTP/1.1\r\nHost: local\r\nContent-Length: %d\r\n\r\n", size)
		req := append([]byte(head), body...)
		for _, stack := range []string{"ddio-http", "net-http"} {
			b.Run(fmt.Sprintf("%dB/%s", size, stack), func(b *testing.B) {
				var addr string
				if stack == "net-http" {
					length := fmt.Sprint(size)
					pool := sync.Pool{New: func() any { p := make([]byte, size); return &p }}
					addr = origin(b, func(w std.ResponseWriter, r *std.Request) {
						p := pool.Get().(*[]byte)
						defer pool.Put(p)
						if _, err := io.ReadFull(r.Body, *p); err != nil {
							b.Error(err)
							return
						}
						w.Header()["Date"] = nil
						w.Header().Set("Content-Length", length)
						w.Header().Set("Content-Type", "application/octet-stream")
						w.Write(*p)
					})
				} else {
					cfg := ServerConfig{Handler: func(c *Ctx) {
						if err := c.Reply(200, "application/octet-stream", c.Body()); err != nil {
							b.Error(err)
						}
					}}
					cfg.Engine.Reactors = runtime.GOMAXPROCS(0)
					addr = server(b, cfg).Addrs()[0].String()
				}
				b.ReportAllocs()
				b.SetBytes(int64(size))
				b.ResetTimer()
				start := time.Now()
				b.RunParallel(func(pb *testing.PB) {
					c, err := net.DialTimeout("tcp", addr, 3*time.Second)
					if err != nil {
						b.Error(err)
						return
					}
					defer c.Close()
					c.SetDeadline(time.Now().Add(time.Minute))
					r := bufio.NewReader(c)
					buf := make([]byte, size)
					for pb.Next() {
						if _, err := c.Write(req); err != nil {
							b.Error(err)
							return
						}
						resp, err := std.ReadResponse(r, nil)
						if err != nil {
							b.Error(err)
							return
						}
						_, err = io.ReadFull(resp.Body, buf)
						resp.Body.Close()
						if err != nil || resp.StatusCode != 200 || resp.ContentLength != int64(size) || !bytes.Equal(buf, body) {
							b.Errorf("echo status=%s length=%d err=%v", resp.Status, resp.ContentLength, err)
							return
						}
					}
				})
				elapsed := time.Since(start)
				b.StopTimer()
				b.ReportMetric(float64(b.N)/elapsed.Seconds(), "req/s")
			})
		}
	}
}

// Run the origin, server and load generator on loopback. The throughput
// metric counts only response payloads. All three share the same CPU budget.
func BenchmarkReverseProxy(b *testing.B) {
	for _, size := range []int{64, 1 << 20} {
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			data := bytes.Repeat([]byte{'a'}, size)
			length := fmt.Sprint(size)
			addr := origin(b, func(w std.ResponseWriter, r *std.Request) {
				w.Header().Set("Content-Length", length)
				w.Write(data)
			})
			srv := server(b, ServerConfig{Proxy: &ReverseProxy{Target: addr}})
			listen := srv.Addrs()[0].String()
			b.SetBytes(int64(size))
			b.ResetTimer()
			start := time.Now()
			b.RunParallel(func(pb *testing.PB) {
				c, err := net.DialTimeout("tcp", listen, 3*time.Second)
				if err != nil {
					b.Error(err)
					return
				}
				defer c.Close()
				r := bufio.NewReader(c)
				for pb.Next() {
					if _, err := io.WriteString(c, get); err != nil {
						b.Error(err)
						return
					}
					resp, err := std.ReadResponse(r, nil)
					if err != nil {
						b.Error(err)
						return
					}
					n, err := io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if err != nil || n != int64(size) || resp.StatusCode != 200 {
						b.Errorf("body n=%d status=%d err=%v", n, resp.StatusCode, err)
						return
					}
				}
			})
			elapsed := time.Since(start)
			b.StopTimer()
			b.ReportMetric(float64(b.N)/elapsed.Seconds(), "req/s")
			b.ReportMetric(float64(srv.Stats().CopyBytes)/float64(b.N), "copy-B/op")
		})
	}
}

package http

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	std "net/http"
	"testing"
	"time"
)

// Include header construction and submission, excluding socket I/O.
func BenchmarkResponseWriter(b *testing.B) {
	for _, size := range []int{256, 8192} {
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			data := bytes.Repeat([]byte{'a'}, size)
			length := fmt.Sprint(size)
			s := new(recordingStream)
			s.out.Grow(len(data) + 256)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.out.Reset()
				w := responseWriter{conn: s}
				w.Header().Set("X-Request-ID", "00112233445566778899aabbccddeeff")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", length)
				if _, err := w.Write(data); err != nil {
					b.Fatal(err)
				}
				w.finish()
			}
			b.ReportMetric(float64(s.writes)/float64(b.N), "submits/op")
		})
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

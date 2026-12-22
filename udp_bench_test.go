package ddio

import (
	"fmt"
	"net"
	"testing"
	"time"
)

// BenchmarkUDPReceivePerPacket sends each datagram with an ordinary Write.
// The sender waits for all OnData callbacks before starting the next burst.
func BenchmarkUDPReceivePerPacket(b *testing.B) {
	benchmarkUDPReceive(b, nil)
}

func benchmarkUDPReceive(b *testing.B, segment func(*testing.B, *net.UDPConn, int)) {
	const size = 128
	for _, burst := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("burst-%d", burst), func(b *testing.B) {
			done := make(chan struct{}, 1)
			left := burst
			e, err := NewEngine(EngineConfig{
				MultiAddr: []string{"udp4://127.0.0.1:0"}, Reactors: 1, Backend: nativeBackend,
				Handler: Handler{OnData: func(_ Conn, p []byte) {
					if len(p) != size {
						b.Errorf("received %d bytes, want %d", len(p), size)
					}
					left--
					if left == 0 {
						left = burst
						done <- struct{}{}
					}
				}},
			})
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			sender, err := net.DialUDP("udp4", nil, e.Addrs()[0].(*net.UDPAddr))
			if err != nil {
				b.Fatal(err)
			}
			defer sender.Close()
			writes := burst
			if segment != nil && burst > 1 {
				segment(b, sender, size)
				writes = 1
			}
			payload := make([]byte, size*burst/writes)
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			b.SetBytes(int64(size * burst))
			b.ReportAllocs()
			b.ResetTimer()
			start := time.Now()
			for i := 0; i < b.N; i++ {
				for j := 0; j < writes; j++ {
					if n, err := sender.Write(payload); err != nil || n != len(payload) {
						b.Fatalf("sent %d bytes, want %d, error %v", n, len(payload), err)
					}
				}
				select {
				case <-done:
				case <-timer.C:
					b.Fatal("incomplete UDP burst")
				}
				if !timer.Stop() {
					<-timer.C
				}
				timer.Reset(5 * time.Second)
			}
			b.ReportMetric(float64(b.N*burst)/time.Since(start).Seconds(), "packets/s")
			b.StopTimer()
		})
	}
}

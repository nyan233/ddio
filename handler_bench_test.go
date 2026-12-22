package ddio

import (
	"io"
	"net"
	"testing"
	"time"
)

// One outstanding 64-byte request. Receive waits on a local channel, echo
// waits on TCP, and backlog forces multiple write wakeups to a slow peer.
func BenchmarkTCPHandler(b *testing.B) {
	for _, tc := range []struct {
		name     string
		response int
	}{
		{"receive", 0}, {"echo", 64}, {"backlog", 4 << 20},
	} {
		b.Run(tc.name, func(b *testing.B) {
			cfg := EngineConfig{MultiAddr: []string{"127.0.0.1:0"}, Backend: nativeBackend, Reactors: 1}
			b.Run("inline", func(b *testing.B) { benchTCPHandler(b, cfg, tc.response) })
			cfg.HandlerWorkers = 1
			b.Run("worker", func(b *testing.B) { benchTCPHandler(b, cfg, tc.response) })
			if nativeBackend == Epoll {
				cfg.EpollOneShot = true
				b.Run("oneshot", func(b *testing.B) { benchTCPHandler(b, cfg, tc.response) })
			}
		})
	}
}

func benchTCPHandler(b *testing.B, cfg EngineConfig, response int) {
	var request [64]byte
	reply := make([]byte, response)
	received := make(chan struct{}, 1)
	var n int
	cfg.Handler.OnData = func(c Conn, buf []byte) {
		n += len(buf)
		if n == len(request) {
			n = 0
			if response == 0 {
				received <- struct{}{}
			} else if _, err := c.Write(reply); err != nil {
				b.Error(err)
			}
		}
	}
	e, err := NewEngine(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	peer, err := net.DialTimeout("tcp", e.Addrs()[0].String(), 5*time.Second)
	if err != nil {
		b.Fatal(err)
	}
	defer peer.Close()
	if response > flushBudget {
		if err := peer.(*net.TCPConn).SetReadBuffer(64 << 10); err != nil {
			b.Fatal(err)
		}
	}
	peer.SetDeadline(time.Now().Add(time.Minute))
	timeout := time.NewTimer(time.Minute)
	defer timeout.Stop()
	buf := make([]byte, response)
	b.SetBytes(int64(len(request) + response))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := peer.Write(request[:]); err != nil {
			b.Fatal(err)
		}
		if response == 0 {
			select {
			case <-received:
			case <-timeout.C:
				b.Fatal("receive timed out")
			}
		} else if _, err := io.ReadFull(peer, buf); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if response > flushBudget {
		b.ReportMetric(float64(e.Stats().BufferedWrites)/float64(b.N), "queued/op")
	}
}

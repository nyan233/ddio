package ddio

import (
	"io"
	"net"
	"runtime"
	"testing"
	"time"
)

// All writers share one TCP connection. Limit each writer to one outstanding
// burst so a faster producer cannot turn the test into a queue overflow.
func BenchmarkTCPStreamWrite(b *testing.B) {
	const burst = 32
	for _, mode := range []string{"send", "duplex"} {
		b.Run(mode, func(b *testing.B) {
			var payload [640]byte
			total := int64(b.N) * burst * int64(len(payload))
			opened := make(chan Conn, 1)
			drained := make(chan struct{})
			var read int64
			var buf [64 << 10]byte
			e := testEngine(b, EngineConfig{
				MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1,
				Handler: Handler{
					OnOpen: func(c Conn) { opened <- c },
					OnRead: func(c Conn) {
						n, _ := c.Read(buf[:])
						read += int64(n)
						if n > 0 && read == total {
							close(drained)
						}
					},
				},
			})
			peer := connect(b, e)
			peer.SetDeadline(time.Now().Add(time.Minute))
			c := receive(b, opened)
			acks := make(chan struct{}, runtime.GOMAXPROCS(0))
			done := make(chan error, 1)
			go func() {
				defer close(acks)
				var batch [burst * len(payload)]byte
				for i := 0; i < b.N; i++ {
					if _, err := io.ReadFull(peer, batch[:]); err != nil {
						done <- err
						return
					}
					if mode == "duplex" {
						if _, err := peer.Write(batch[:]); err != nil {
							done <- err
							return
						}
					}
					acks <- struct{}{}
				}
				done <- nil
			}()
			b.SetBytes(burst * int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			start := time.Now()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					for j := 0; j < burst; j++ {
						if n, err := c.Write(payload[:]); n != len(payload) || err != nil {
							b.Error(n, err)
							peer.Close()
							return
						}
					}
					if _, ok := <-acks; !ok {
						return
					}
				}
			})
			if err := <-done; err != nil {
				b.Fatal(err)
			}
			if mode == "duplex" {
				receive(b, drained)
			}
			elapsed := time.Since(start)
			b.StopTimer()
			writes := float64(b.N) * burst
			b.ReportMetric(float64(elapsed.Nanoseconds())/writes, "ns/write")
			b.ReportMetric(float64(e.Stats().BufferedWrites)/writes, "queued/write")
		})
	}
}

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

// Command capacity runs the read/write echo workload described in docs/refactor.md.
// Run the server and clients as separate processes to isolate RSS.
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/nyan233/ddio"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:9000", "comma-separated server addresses")
	connect := flag.String("connect", "", "client mode, comma-separated targets")
	backend := flag.String("backend", "", "epoll, kqueue, iocp or poll")
	reactors := flag.Int("reactors", 0, "server reactor count")
	total := flag.Int("connections", 1000, "established connections per client process")
	active := flag.Int("active", 50, "active connections per second")
	rounds := flag.Int("rounds", 10, "fixed and rotating rounds per phase")
	idle := flag.Duration("idle", time.Second, "initial idle period")
	flag.Parse()
	if *connect != "" {
		if *total < 1 || *active < 1 || *total%*active != 0 || *rounds < 1 {
			log.Fatal("connections must be a positive multiple of active, rounds must be positive")
		}
		runClient(strings.Split(*connect, ","), *total, *active, *rounds, *idle)
		return
	}
	e, err := ddio.NewEngine(ddio.EngineConfig{
		MultiAddr: strings.Split(*listen, ","), Reactors: *reactors, Backend: ddio.Backend(*backend),
		DisableKeepAlive: true,
		Handler: ddio.Handler{OnData: func(c ddio.Conn, p []byte) {
			if _, err := c.Write(p); err != nil {
				log.Print(err)
			}
		}},
		OnError: func(err error) { log.Print(err) },
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("pid=%d go=%s page=%d backend=%s listen=%v", os.Getpid(), runtime.Version(), os.Getpagesize(), e.Backend(), e.Addrs())
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				e.Stop()
				return
			case <-tick.C:
				report(e)
			}
		}
	}()
	if err = e.Wait(); err != nil {
		log.Fatal(err)
	}
	report(e)
}

func report(e *ddio.Engine) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	var rss []string
	if runtime.GOOS == "linux" {
		for _, file := range []string{"status", "smaps_rollup"} {
			b, err := os.ReadFile("/proc/self/" + file)
			if err != nil {
				log.Print(err)
				continue
			}
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "VmHWM:") || strings.HasPrefix(line, "Rss:") {
					rss = append(rss, strings.Join(strings.Fields(line), " "))
				}
			}
		}
	}
	log.Printf("%+v heap=%d stacks=%d goroutines=%d gcPause=%s %s", e.Stats(), m.HeapAlloc, m.StackInuse, runtime.NumGoroutine(), time.Duration(m.PauseTotalNs), strings.Join(rss, " "))
}

func runClient(targets []string, total, active, rounds int, idle time.Duration) {
	conns := make([]echoConn, total)
	dialer := net.Dialer{Timeout: 5 * time.Second, KeepAlive: -1}
	for i := range conns {
		c, err := dialer.Dial("tcp", targets[i%len(targets)])
		if err != nil {
			log.Fatalf("dial %d: %v", i, err)
		}
		conns[i] = c
	}
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	log.Printf("connected=%d active=%d", total, active)
	time.Sleep(idle)
	for round := 0; round < rounds*2; round++ {
		start := time.Now()
		offset := 0
		if round >= rounds {
			offset = (round - rounds) * active % total
		}
		p99 := echoRound(conns[offset:offset+active], offset, round)
		fmt.Printf("round=%d offset=%d ok=%d p99=%s elapsed=%s\n", round, offset, active, p99, time.Since(start))
		time.Sleep(time.Until(start.Add(time.Second)))
	}
}

type echoConn interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

// echoRound staggers one checked 64-byte request per active socket over a second.
func echoRound(conns []echoConn, offset, round int) time.Duration {
	start := time.Now()
	results := make(chan time.Duration, len(conns))
	for i := 0; i < len(conns); i++ {
		time.Sleep(time.Until(start.Add(time.Second * time.Duration(i) / time.Duration(len(conns)))))
		go func(i, index int) {
			c := conns[i]
			var send, recv [64]byte
			binary.BigEndian.PutUint64(send[:], uint64(index))
			binary.BigEndian.PutUint64(send[8:], uint64(round))
			t := time.Now()
			if err := c.SetDeadline(t.Add(5 * time.Second)); err != nil {
				log.Fatal(err)
			}
			if n, err := c.Write(send[:]); err != nil || n != len(send) {
				log.Fatalf("write at %d: %d bytes, %v", index, n, err)
			}
			if _, err := io.ReadFull(c, recv[:]); err != nil || !bytes.Equal(send[:], recv[:]) {
				log.Fatalf("echo at %d: %v", index, err)
			}
			results <- time.Since(t)
		}(i, offset+i)
	}
	lat := make([]time.Duration, len(conns))
	for i := range lat {
		lat[i] = <-results
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	return lat[(len(conns)*99-1)/100]
}

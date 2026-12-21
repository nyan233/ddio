//go:build linux && c1m

package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nyan233/ddio"
	"golang.org/x/sys/unix"
)

const maxRSS = 1_000_000_000

type loadProfile struct {
	total, active, ports, idle, fixed, sweeps int
}

// TestC1M is opt-in. The test process owns only the server. Its child holds
// the client sockets, so client RSS and kernel memory never enter the budget.
func TestC1M(t *testing.T) {
	var p loadProfile
	switch os.Getenv("DDIO_C1M") {
	case "full":
		p = loadProfile{1_000_000, 5_000, 128, 300, 600, 2}
	case "smoke":
		p = loadProfile{2000, 500, 4, 1, 2, 1}
	case "":
		t.Skip("set DDIO_C1M=smoke or full")
	default:
		t.Fatal("unknown DDIO_C1M profile")
	}
	if ports := os.Getenv("DDIO_CLIENT_PORTS"); ports != "" {
		runLoad(t, p, strings.Split(ports, ","))
		return
	}
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	if lim.Cur < uint64(p.total+p.ports+128) {
		t.Fatalf("file limit %d too small for %d connections", lim.Cur, p.total)
	}
	listen := make([]string, p.ports)
	for i := range listen {
		listen[i] = "127.0.0.1:0"
	}
	var closes, failures, echoed atomic.Int64
	var draining atomic.Bool
	e, err := ddio.NewEngine(ddio.EngineConfig{MultiAddr: listen, Reactors: 4, Backend: ddio.Epoll,
		DisableKeepAlive: true,
		Handler: ddio.Handler{OnData: func(c ddio.Conn, b []byte) {
			n, err := c.Write(b)
			if err != nil {
				failures.Add(1)
				return
			}
			echoed.Add(int64(n))
		}, OnClose: func(c ddio.Conn, err error) {
			if closes.Add(1) == 1 && !draining.Load() {
				t.Logf("unexpected close id=%d cause=%v", c.ID(), err)
			}
		}},
		OnError: func(err error) {
			if failures.Add(1) == 1 {
				t.Log(err)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	var ports []string
	for _, a := range e.Addrs() {
		ports = append(ports, strconv.Itoa(a.(*net.TCPAddr).Port))
	}
	t.Logf("go=%s page=%d fd_limit=%d backend=%s reactors=4 ports=%d keepalive=off", runtime.Version(), os.Getpagesize(), lim.Cur, e.Backend(), p.ports)

	var peak int64
	check := func(phase string, want int, verbose bool) {
		t.Helper()
		s := e.Stats()
		hwm := procBytes(t, "status", "VmHWM:")
		if hwm > peak {
			peak = hwm
		}
		if verbose {
			rss := procBytes(t, "smaps_rollup", "Rss:")
			if rss > peak {
				peak = rss
			}
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			t.Logf("%s connections=%d rss=%d hwm=%d heap=%d stacks=%d gc_pause=%v goroutines=%d queued=%d mapped=%d in_use=%d direct=%d buffered=%d write_changes=%d",
				phase, s.Connections, rss, hwm, mem.HeapAlloc, mem.StackInuse, time.Duration(mem.PauseTotalNs), runtime.NumGoroutine(), s.QueuedBytes, s.MappedBytes, s.InUseBytes, s.DirectWrites, s.BufferedWrites, s.WriteInterestChanges)
		}
		if s.Connections != int64(want) || closes.Load() != 0 || failures.Load() != 0 || peak > maxRSS {
			t.Fatalf("%s connected=%d want=%d closes=%d failures=%d peak=%d limit=%d", phase, s.Connections, want, closes.Load(), failures.Load(), peak, maxRSS)
		}
	}
	check("baseline", 0, true)
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestC1M$", "-test.timeout=40m")
	cmd.Env = append(os.Environ(), "DDIO_CLIENT_PORTS="+strings.Join(ports, ","))
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() {
		cancel()
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
	}()
	events := bufio.NewScanner(out)
	next := func() string {
		t.Helper()
		if !events.Scan() {
			t.Fatalf("load generator stopped at %d connections: %v, %v", e.Stats().Connections, events.Err(), cmd.Wait())
		}
		line := events.Text()
		if strings.HasPrefix(line, "--- FAIL:") {
			for events.Scan() {
				t.Logf("client: %s", events.Text())
			}
			t.Fatalf("generator failed at %d connections: %v", e.Stats().Connections, cmd.Wait())
		}
		return line
	}
	advance := func() {
		t.Helper()
		if _, err := fmt.Fprintln(in, "ok"); err != nil {
			t.Fatal(err)
		}
	}
	for n := p.total / 10; n <= p.total; n += p.total / 10 {
		if msg := next(); msg != fmt.Sprintf("connected %d", n) {
			t.Fatal(msg)
		}
		deadline := time.Now().Add(15 * time.Second)
		for e.Stats().Connections < int64(n) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		check("ramp", n, true)
		if n != p.total {
			advance()
		}
	}
	t.Logf("C1M_READY connections=%d peak_bytes=%d", p.total, peak)
	for i := 1; i <= p.idle; i++ {
		time.Sleep(time.Second)
		check("idle", p.total, i%30 == 0 || i == p.idle)
	}
	advance()
	rounds := p.fixed + p.sweeps*(p.total/p.active)
	var worst time.Duration
	start := time.Now()
	for i := 0; i < rounds; i++ {
		msg := next()
		var round int
		var nanos int64
		if _, err := fmt.Sscanf(msg, "round %d %d", &round, &nanos); err != nil || round != i {
			t.Fatal(msg)
		}
		if time.Duration(nanos) > worst {
			worst = time.Duration(nanos)
		}
		phase := "fixed"
		if i >= p.fixed {
			phase = "rotating"
		}
		check(fmt.Sprintf("%s-%d", phase, i+1), p.total, (i+1)%30 == 0 || i+1 == rounds)
	}
	elapsed := time.Since(start)
	expected := int64(rounds) * int64(p.active)
	if echoed.Load() != expected*64 {
		t.Fatalf("echoed %d bytes, expected %d", echoed.Load(), expected*64)
	}
	time.Sleep(time.Second)
	check("return-to-idle", p.total, true)
	draining.Store(true)
	advance()
	for events.Scan() {
		t.Log(events.Text())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if closes.Load() != int64(p.total) || e.Stats().Connections != 0 {
		t.Fatalf("incomplete shutdown: closes=%d", closes.Load())
	}
	t.Logf("C1M_RESULT connections=%d active=%d idle_s=%d fixed_rounds=%d rotations=%d echoes=%d errors=0 active_time=%s worst_round_p99=%s peak_bytes=%d limit_bytes=%d", p.total, p.active, p.idle, p.fixed, p.sweeps, expected, elapsed, worst, peak, maxRSS)
}

func procBytes(t *testing.T, file, key string) int64 {
	t.Helper()
	b, err := os.ReadFile("/proc/self/" + file)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, key) {
			var kib int64
			if _, err := fmt.Sscanf(line[len(key):], "%d kB", &kib); err != nil || kib <= 0 {
				t.Fatal(line)
			}
			return kib * 1024
		}
	}
	t.Fatalf("no %s in %s", key, file)
	return 0
}

func runLoad(t *testing.T, p loadProfile, ports []string) {
	if len(ports) != p.ports {
		t.Fatal("wrong number of loopback listeners")
	}
	in := bufio.NewScanner(os.Stdin)
	barrier := func() {
		if !in.Scan() || in.Text() != "ok" {
			t.Fatal("server stopped")
		}
	}
	dialer := net.Dialer{Timeout: 10 * time.Second, KeepAlive: -1}
	conns := make([]net.Conn, p.total)
	for i := range conns {
		c, err := dialer.Dial("tcp4", "127.0.0.1:"+ports[i%len(ports)])
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		conns[i] = c
		if (i+1)%(p.total/10) == 0 {
			fmt.Println("connected", i+1)
			barrier()
		}
	}
	for round := 0; round < p.fixed+p.sweeps*(p.total/p.active); round++ {
		start := time.Now()
		offset := 0
		if round >= p.fixed {
			offset = (round - p.fixed) * p.active % p.total
		}
		p99 := echoRound(conns[offset:offset+p.active], offset, round)
		time.Sleep(time.Until(start.Add(time.Second)))
		fmt.Println("round", round, p99.Nanoseconds())
	}
	barrier()
	for _, c := range conns {
		c.Close()
	}
}

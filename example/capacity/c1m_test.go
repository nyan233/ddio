//go:build c1m && (linux || windows)

package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nyan233/ddio"
	sock "github.com/nyan233/ddio/internal/socket"
)

const maxRSS = 1_000_000_000

type loadProfile struct {
	total, active, ports, idle, fixed, sweeps int
}

// Check available host memory more often than the 10% logging interval.
func (p loadProfile) batchSize() int {
	if p.total == 1_000_000 {
		return 20_000
	}
	return p.total / 10
}

type processUsage struct {
	rss, peak int64
	cpu       time.Duration
	lowMemory bool
}

// TestC1M is opt-in. The test process owns only the server. Its child holds
// the client sockets, so client RSS and kernel memory never enter the budget.
func TestC1M(t *testing.T) {
	var p loadProfile
	switch os.Getenv("DDIO_C1M") {
	case "full":
		p = loadProfile{1_000_000, 5_000, 128, 300, 600, 2}
	case "sample":
		total, err := strconv.Atoi(os.Getenv("DDIO_CONNECTIONS"))
		if err != nil || total < 5000 || total > 1_000_000 || total%5000 != 0 {
			t.Fatal("sample requires DDIO_CONNECTIONS from 5000 to 1000000 in steps of 5000")
		}
		p = loadProfile{total, 5_000, 128, 30, 30, 1}
	case "smoke":
		p = loadProfile{2000, 500, 4, 1, 2, 1}
	case "":
		t.Skip("set DDIO_C1M=smoke, sample or full")
	default:
		t.Fatal("unknown DDIO_C1M profile")
	}
	if ports := os.Getenv("DDIO_CLIENT_PORTS"); ports != "" {
		runLoad(t, p, strings.Split(ports, ","))
		return
	}
	halfIdle := 0
	if raw := os.Getenv("DDIO_C1M_HALF_IDLE"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 0 {
			t.Fatal("DDIO_C1M_HALF_IDLE must be a nonnegative number of seconds")
		}
		halfIdle = seconds
	}
	checkLimits(t, p)
	host := serverHost(t)
	listen := make([]string, p.ports)
	for i := range listen {
		listen[i] = net.JoinHostPort(host, "0")
	}
	var closes, failures, echoed atomic.Int64
	var draining atomic.Bool
	echo := func(c ddio.Conn, b []byte) {
		n, err := c.Write(b)
		if err != nil {
			failures.Add(1)
			return
		}
		echoed.Add(int64(n))
	}
	handler := ddio.Handler{OnClose: func(c ddio.Conn, err error) {
		if closes.Add(1) == 1 && !draining.Load() {
			t.Logf("unexpected close id=%d cause=%v", c.ID(), err)
		}
	}}
	mode := os.Getenv("DDIO_C1M_READ")
	switch mode {
	case "", "OnData":
		mode = "OnData"
		handler.OnData = echo
	case "OnRead":
		buffers := sync.Pool{New: func() any { return new([16 << 10]byte) }}
		handler.OnRead = func(c ddio.Conn) {
			b := buffers.Get().(*[16 << 10]byte)
			if n, _ := c.Read(b[:]); n > 0 {
				echo(c, b[:n])
			}
			buffers.Put(b)
		}
	default:
		t.Fatal("DDIO_C1M_READ must be OnRead or OnData")
	}
	var workers int
	if raw := os.Getenv("DDIO_C1M_WORKERS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			t.Fatal("DDIO_C1M_WORKERS must be a nonnegative integer")
		}
		workers = n
	}
	var oneShot bool
	if raw := os.Getenv("DDIO_C1M_ONESHOT"); raw != "" {
		on, err := strconv.ParseBool(raw)
		if err != nil {
			t.Fatal("DDIO_C1M_ONESHOT must be a boolean")
		}
		oneShot = on
	}
	e, err := ddio.NewEngine(ddio.EngineConfig{MultiAddr: listen, Reactors: 4,
		DisableKeepAlive: true, Handler: handler,
		HandlerWorkers: workers, EpollOneShot: oneShot,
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
	if e.Backend() != expectedBackend {
		t.Fatalf("Auto selected %s, want %s", e.Backend(), expectedBackend)
	}
	var ports []string
	for _, a := range e.Addrs() {
		ports = append(ports, strconv.Itoa(a.(*net.TCPAddr).Port))
	}
	t.Logf("go=%s page=%d cpus=%d backend=%s read=%s reactors=4 workers=%d oneshot=%t host=%s ports=%d keepalive=off", runtime.Version(), os.Getpagesize(), runtime.NumCPU(), e.Backend(), mode, workers, oneShot && e.Backend() == ddio.Epoll, host, p.ports)

	var peak int64
	var usage processUsage
	check := func(phase string, want int, verbose bool) {
		t.Helper()
		s := e.Stats()
		usage = measure(t, verbose)
		if usage.peak > peak {
			peak = usage.peak
		}
		if verbose {
			if usage.rss > peak {
				peak = usage.rss
			}
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			t.Logf("%s connections=%d rss=%d hwm=%d cpu_time=%v heap=%d stacks=%d gc_pause=%v goroutines=%d queued=%d mapped=%d in_use=%d direct=%d buffered=%d write_changes=%d",
				phase, s.Connections, usage.rss, usage.peak, usage.cpu, mem.HeapAlloc, mem.StackInuse, time.Duration(mem.PauseTotalNs), runtime.NumGoroutine(), s.QueuedBytes, s.MappedBytes, s.InUseBytes, s.DirectWrites, s.BufferedWrites, s.WriteInterestChanges)
		}
		if s.Connections != int64(want) || closes.Load() != 0 || failures.Load() != 0 || peak > maxRSS {
			t.Fatalf("%s connected=%d want=%d closes=%d failures=%d peak=%d limit=%d", phase, s.Connections, want, closes.Load(), failures.Load(), peak, maxRSS)
		}
	}
	check("baseline", 0, true)
	lastTime, lastCPU := time.Now(), usage.cpu
	logCPU := func(phase string) {
		now := time.Now()
		wall, cpu := now.Sub(lastTime), usage.cpu-lastCPU
		cores := float64(cpu) / float64(wall)
		t.Logf("CPU phase=%s wall=%s cpu=%s cores=%.4f machine_pct=%.3f", phase, wall, cpu, cores, 100*cores/float64(runtime.NumCPU()))
		lastTime, lastCPU = now, usage.cpu
	}
	idle := func(phase string, connections, seconds int) {
		for i := 1; i <= seconds; i++ {
			time.Sleep(time.Second)
			check(phase, connections, i%30 == 0 || i == seconds)
		}
		logCPU(phase)
	}
	ctx, cancel := context.WithCancel(context.Background())
	portEnv := "DDIO_CLIENT_PORTS=" + strings.Join(ports, ",")
	args := []string{"-test.run=^TestC1M$", "-test.timeout=40m"}
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), portEnv)
	if host != "127.0.0.1" {
		// Only the generator runs in WSL. The test and metrics stay native.
		wsl := []string{"--exec", "env", portEnv, "DDIO_WINDOWS_HOST=" + host,
			"DDIO_C1M=" + os.Getenv("DDIO_C1M"), "DDIO_CONNECTIONS=" + os.Getenv("DDIO_CONNECTIONS"),
			"prlimit", fmt.Sprintf("--nofile=%d:", p.total+p.ports+128), os.Getenv("DDIO_WSL_CLIENT")}
		cmd = exec.CommandContext(ctx, "wsl.exe", append(wsl, args...)...)
	}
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
	advance := func(command string) {
		t.Helper()
		if _, err := fmt.Fprintln(in, command); err != nil {
			t.Fatal(err)
		}
	}
	target := p.total
	for n := p.batchSize(); n <= p.total; n += p.batchSize() {
		if msg := next(); msg != fmt.Sprintf("connected %d", n) {
			t.Fatal(msg)
		}
		deadline := time.Now().Add(15 * time.Second)
		for e.Stats().Connections < int64(n) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		check("ramp", n, n%(p.total/10) == 0)
		if n == p.total {
			break
		}
		if n == target/2 && halfIdle > 0 {
			logCPU("first-ramp")
			idle("halfway-idle", n, halfIdle)
		}
		// For a sample, measure what fits before reporting the shortfall.
		// Never reduce the number of connections in the full acceptance run.
		if usage.lowMemory && os.Getenv("DDIO_C1M") == "sample" && n%p.active == 0 {
			t.Logf("low host memory: sampling %d of %d connections", n, target)
			p.total = n
			break
		}
		advance("ok")
	}
	logCPU("ramp")
	t.Logf("C1M_READY connections=%d peak_bytes=%d", p.total, peak)
	idle("idle", p.total, p.idle)
	advance("start")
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
		endPhase := i+1 == p.fixed || i+1 == rounds
		check(fmt.Sprintf("%s-%d", phase, i+1), p.total, (i+1)%30 == 0 || endPhase)
		if endPhase {
			logCPU(phase)
		}
	}
	elapsed := time.Since(start)
	expected := int64(rounds) * int64(p.active)
	if echoed.Load() != expected*64 {
		t.Fatalf("echoed %d bytes, expected %d", echoed.Load(), expected*64)
	}
	time.Sleep(time.Second)
	check("return-to-idle", p.total, true)
	draining.Store(true)
	advance("ok")
	for events.Scan() {
		t.Log(events.Text())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if s := e.Stats(); closes.Load() != int64(p.total) || s.Connections != 0 || s.QueuedHandlers != 0 || s.ParkedHandlers != 0 {
		t.Fatalf("incomplete shutdown: closes=%d stats=%+v", closes.Load(), s)
	}
	if p.total != target {
		t.Fatalf("partial sample: connections=%d target=%d echoes=%d peak_bytes=%d", p.total, target, expected, peak)
	}
	t.Logf("C1M_RESULT connections=%d active=%d idle_s=%d fixed_rounds=%d rotations=%d echoes=%d errors=0 active_time=%s worst_round_p99=%s peak_bytes=%d limit_bytes=%d", p.total, p.active, p.idle, p.fixed, p.sweeps, expected, elapsed, worst, peak, maxRSS)
}

func runLoad(t *testing.T, p loadProfile, ports []string) {
	if len(ports) != p.ports {
		t.Fatal("wrong number of loopback listeners")
	}
	in := bufio.NewScanner(os.Stdin)
	barrier := func() string {
		if !in.Scan() {
			t.Fatal("server stopped")
		}
		return in.Text()
	}
	dial, workers := newLoadDialer()
	conns := make([]echoConn, p.total)
	batch := p.batchSize()
	for start := 0; start < p.total; start += batch {
		runBatch(t, workers, start, start+batch, func(i int) error {
			c, err := dial(ports[i%len(ports)])
			conns[i] = c
			return err
		})
		fmt.Println("connected", start+batch)
		switch barrier() {
		case "start":
			p.total = start + batch
		case "ok":
		default:
			t.Fatal("unexpected ramp command")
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
	if barrier() != "ok" {
		t.Fatal("unexpected shutdown command")
	}
	runBatch(t, workers, 0, len(conns), func(i int) error { return conns[i].Close() })
}

func runBatch(t *testing.T, workers, start, end int, fn func(int) error) {
	t.Helper()
	done := make(chan error, workers)
	var stop atomic.Bool
	for w := 0; w < workers; w++ {
		go func(first int) {
			for i := first; i < end && !stop.Load(); i += workers {
				if err := fn(i); err != nil {
					stop.Store(true)
					done <- fmt.Errorf("connection %d: %w", i, err)
					return
				}
			}
			done <- nil
		}(start + w)
	}
	for w := 0; w < workers; w++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

// The Windows and WSL generators keep just a blocking socket per idle
// connection. Only active clients need a goroutine and I/O buffers.
type loadSocket int

func (c loadSocket) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	n, err := sock.Read(int(c), b)
	for err == syscall.EINTR {
		n, err = sock.Read(int(c), b)
	}
	if n == 0 && err == nil {
		err = io.EOF
	}
	if n < 0 {
		n = 0
	}
	return n, err
}

func (c loadSocket) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	n, err := sock.Write(int(c), b)
	for err == syscall.EINTR {
		n, err = sock.Write(int(c), b)
	}
	if n < 0 {
		n = 0
	}
	return n, err
}

func (c loadSocket) Close() error { return sock.Close(int(c)) }

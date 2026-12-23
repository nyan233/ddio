//go:build c1m

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/nyan233/ddio"
	dhttp "github.com/nyan233/ddio/http"
)

type serverSample struct {
	dhttp.ServerStats
	RSS, Peak  int64
	Goroutines int
}

// Run the server alone in a child. The origin and all client sockets
// stay in the parent, outside the server's RSS measurements.
func runHTTPServer(t *testing.T, upstream string, ports int) {
	listen := make([]string, ports)
	for i := range listen {
		listen[i] = "127.0.0.1:0"
	}
	srv, err := dhttp.NewServer(dhttp.ServerConfig{
		Engine: ddio.EngineConfig{MultiAddr: listen, Reactors: 4, DisableKeepAlive: true},
		Proxy:  &dhttp.ReverseProxy{Target: upstream, MaxIdleConns: 256},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for i, a := range srv.Addrs() {
		listen[i] = a.String()
	}
	out := json.NewEncoder(os.Stdout)
	if err := out.Encode(listen); err != nil {
		t.Fatal(err)
	}
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		if input.Text() == "stop" {
			return
		}
		m := measure(t, true)
		if err := out.Encode(serverSample{srv.Stats(), m.rss, m.peak, runtime.NumGoroutine()}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHTTPCapacity(t *testing.T) {
	const ports, active, rounds = 128, 5000, 6
	if upstream := os.Getenv("DDIO_HTTP_ORIGIN"); upstream != "" {
		runHTTPServer(t, upstream, ports)
		return
	}
	raw := os.Getenv("DDIO_HTTP_CONNECTIONS")
	if raw == "" {
		t.Skip("set DDIO_HTTP_CONNECTIONS to run the local HTTP capacity sample")
	}
	total, err := strconv.Atoi(raw)
	if err != nil || total < active || total > 1000000 || total%active != 0 {
		t.Fatal("choose 5000 to 1000000 connections in steps of 5000")
	}
	p := loadProfile{total: total, ports: ports, active: active}
	checkLimits(t, p)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "64")
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, r.URL.Path[1:])
	}))
	defer origin.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHTTPCapacity$", "-test.timeout=15m")
	cmd.Env = append(os.Environ(), "DDIO_HTTP_ORIGIN="+origin.Listener.Addr().String())
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			cmd.Wait()
		}
	}()
	decoder := json.NewDecoder(out)
	var addrs []string
	if err := decoder.Decode(&addrs); err != nil || len(addrs) != ports {
		t.Fatal("server startup", err)
	}
	sample := func() serverSample {
		t.Helper()
		if _, err := fmt.Fprintln(in, "sample"); err != nil {
			t.Fatal(err)
		}
		var m serverSample
		if err := decoder.Decode(&m); err != nil {
			t.Fatal(err)
		}
		if m.RSS > maxRSS || m.Peak > maxRSS {
			t.Fatalf("server RSS over budget: %+v", m)
		}
		return m
	}
	t.Logf("start %+v", sample())
	cs := make([]net.Conn, total)
	d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: -1}
	for i := range cs {
		cs[i], err = d.Dial("tcp4", addrs[i%ports])
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		if (i+1)%(total/10) == 0 {
			t.Logf("ramp %d %+v", i+1, sample())
		}
	}
	time.Sleep(2 * time.Second)
	idle := sample()
	if idle.Connections != int64(total) || idle.Dials != 0 {
		t.Fatalf("idle: %+v", idle)
	}
	t.Logf("idle %+v", idle)
	latencies := make([]time.Duration, active)
	for round := 0; round < rounds; round++ {
		start := time.Now().Add(20 * time.Millisecond)
		runBatch(t, active, 0, active, func(i int) error {
			index := i * (total / active)
			if round == rounds-1 {
				index = (index + 1) % total
			}
			c := cs[index]
			id := fmt.Sprintf("%056d%08d", index, round)
			query := "GET /" + id + " HTTP/1.1\r\nHost: test\r\n\r\n"
			time.Sleep(time.Until(start.Add(time.Duration(i) * time.Second / active)))
			now := time.Now()
			if err := c.SetDeadline(now.Add(10 * time.Second)); err != nil {
				return err
			}
			if _, err := io.WriteString(c, query); err != nil {
				return err
			}
			res, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			b, err := io.ReadAll(res.Body)
			if err != nil {
				return err
			}
			if res.StatusCode != 200 || string(b) != id {
				return fmt.Errorf("conn %d got %s %q", index, res.Status, b)
			}
			latencies[i] = time.Since(now)
			return nil
		})
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		m := sample()
		t.Logf("round=%d active=%d p99=%s %+v", round, active, latencies[active*99/100-1], m)
		if m.Connections < int64(total) || m.Requests != uint64((round+1)*active) {
			t.Fatal("unexpected connection or request count")
		}
	}
	runBatch(t, 1, 0, total, func(i int) error { return cs[i].Close() })
	fmt.Fprintln(in, "stop")
	io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

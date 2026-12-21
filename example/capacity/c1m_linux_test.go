//go:build c1m

package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nyan233/ddio"
	sock "github.com/nyan233/ddio/internal/conn_handler"
	"golang.org/x/sys/unix"
)

const expectedBackend = ddio.Epoll

func serverHost(*testing.T) string { return "127.0.0.1" }

func checkLimits(t *testing.T, p loadProfile) {
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	if lim.Cur < uint64(p.total+p.ports+128) {
		t.Fatalf("file limit %d too small for %d connections", lim.Cur, p.total)
	}
	t.Logf("fd_limit=%d", lim.Cur)
}

func measure(t *testing.T, verbose bool) processUsage {
	var r unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &r); err != nil {
		t.Fatal(err)
	}
	u := processUsage{cpu: time.Duration(r.Utime.Nano() + r.Stime.Nano()), peak: procBytes(t, "status", "VmHWM:")}
	if verbose {
		u.rss = procBytes(t, "smaps_rollup", "Rss:")
	}
	return u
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

func newLoadDialer() (func(string) (echoConn, error), int) {
	host := os.Getenv("DDIO_WINDOWS_HOST")
	if host == "" {
		d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: -1}
		return func(port string) (echoConn, error) { return d.Dial("tcp4", "127.0.0.1:"+port) }, 1
	}
	// Keep just the connected fd for each idle WSL client.
	return func(port string) (echoConn, error) {
		addr, err := netip.ParseAddrPort(net.JoinHostPort(host, port))
		if err != nil || !addr.Addr().Is4() || !addr.Addr().IsPrivate() {
			return nil, fmt.Errorf("invalid WSL host %q", host)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		fd, err := sock.DialTCP(ctx, unix.AF_INET, &unix.SockaddrInet4{Addr: addr.Addr().As4(), Port: int(addr.Port())})
		if err != nil {
			return nil, err
		}
		_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
		if err = unix.SetNonblock(fd, false); err != nil {
			unix.Close(fd)
			return nil, err
		}
		return loadSocket(fd), nil
	}, 6
}

func (c loadSocket) SetDeadline(deadline time.Time) error {
	d := time.Until(deadline)
	if d <= 0 {
		return os.ErrDeadlineExceeded
	}
	tv := unix.NsecToTimeval(d.Nanoseconds())
	for _, opt := range []int{unix.SO_SNDTIMEO, unix.SO_RCVTIMEO} {
		if err := unix.SetsockoptTimeval(int(c), unix.SOL_SOCKET, opt, &tv); err != nil {
			return err
		}
	}
	return nil
}

//go:build c1m

package main

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nyan233/ddio"
	sock "github.com/nyan233/ddio/internal/socket"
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
		fd, err := dialLoadSocket(addr, time.Now().Add(10*time.Second))
		if err != nil {
			return nil, err
		}
		sock.ConfigureTCP(fd, true)
		if err = unix.SetNonblock(fd, false); err != nil {
			unix.Close(fd)
			return nil, err
		}
		return loadSocket(fd), nil
	}, 6
}

// The external load generator uses a fixed number of blocking workers and
// retains only an fd per connection. It does not run a ddio client engine.
func dialLoadSocket(addr netip.AddrPort, deadline time.Time) (int, error) {
	family, peer, err := sock.Target(addr)
	if err != nil {
		return -1, err
	}
	fd, err := sock.TCPSocket(family)
	if err != nil {
		return -1, err
	}
	fds := []unix.PollFd{sock.NewPollFD(fd, sock.PollWrite)}
	err = sock.StartConnect(fd, peer)
	for err == nil {
		left := time.Until(deadline)
		if left <= 0 {
			err = os.ErrDeadlineExceeded
			break
		}
		n, pollErr := unix.Poll(fds, int(left/time.Millisecond)+1)
		if pollErr == unix.EINTR || (pollErr == nil && n == 0) {
			continue
		}
		if pollErr != nil {
			err = pollErr
			break
		}
		err = sock.CheckConnect(fd)
		if err == nil {
			return fd, nil
		}
		if err == sock.ErrConnectPending {
			err = nil
		}
	}
	unix.Close(fd)
	return -1, err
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

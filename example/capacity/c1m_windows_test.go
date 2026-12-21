//go:build c1m

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/nyan233/ddio"
	"golang.org/x/sys/windows"
)

const expectedBackend = ddio.IOCP

var (
	kernel32     = windows.NewLazySystemDLL("kernel32.dll")
	memoryInfo   = kernel32.NewProc("K32GetProcessMemoryInfo")
	memoryStatus = kernel32.NewProc("GlobalMemoryStatusEx")
)

// PROCESS_MEMORY_COUNTERS_EX uses SIZE_T for all but the first two fields.
type memoryCounters struct {
	size, pageFaults                         uint32
	peak, workingSet                         uintptr
	peakPaged, paged, peakNonPaged, nonPaged uintptr
	pagefile, peakPagefile, private          uintptr
}

func measure(t *testing.T, verbose bool) processUsage {
	free, err := checkHeadroom()
	if err != nil {
		t.Fatal(err)
	}
	h := windows.CurrentProcess()
	var m memoryCounters
	m.size = uint32(unsafe.Sizeof(m))
	if ok, _, err := memoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(m.size)); ok == 0 {
		t.Fatal(err)
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		t.Fatal(err)
	}
	// Kernel and user are durations in 100 ns ticks, not timestamps.
	ticks := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	if verbose {
		t.Logf("private_bytes=%d peak_commit=%d host_headroom=%d", m.private, m.peakPagefile, free)
	}
	return processUsage{rss: int64(m.workingSet), peak: int64(m.peak), cpu: time.Duration(ticks(kernel)+ticks(user)) * 100, lowMemory: free < 2560<<20}
}

// The server budget excludes kernel sockets and the load generator. Bound
// their impact on the host separately, including between ramp checkpoints.
func checkHeadroom() (uint64, error) {
	var m struct { // MEMORYSTATUSEX
		length, load                             uint32
		total, available, limit, commitAvailable uint64
		virtual, virtualAvailable, extended      uint64
	}
	m.length = uint32(unsafe.Sizeof(m))
	if ok, _, err := memoryStatus.Call(uintptr(unsafe.Pointer(&m))); ok == 0 {
		return 0, err
	}
	if m.available < 2<<30 || m.commitAvailable < 2<<30 {
		return 0, fmt.Errorf("low host memory: available=%d commit_available=%d", m.available, m.commitAvailable)
	}
	if m.available < m.commitAvailable {
		return m.available, nil
	}
	return m.commitAvailable, nil
}

func checkLimits(t *testing.T, _ loadProfile) {
	if _, err := checkHeadroom(); err != nil {
		t.Fatal(err)
	}
}

func serverHost(t *testing.T) string {
	if os.Getenv("DDIO_WSL_CLIENT") == "" {
		return "127.0.0.1"
	}
	// Restrict the listener to the private NAT interface shared with WSL.
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, nic := range ifaces {
		if !strings.HasPrefix(nic.Name, "vEthernet (WSL") {
			continue
		}
		addrs, err := nic.Addrs()
		if err != nil {
			t.Fatal(err)
		}
		for _, addr := range addrs {
			if ip, ok := addr.(*net.IPNet); ok && ip.IP.To4() != nil && ip.IP.IsPrivate() {
				return ip.IP.String()
			}
		}
	}
	t.Fatal("no private WSL IPv4 interface")
	return ""
}

func (c loadSocket) SetDeadline(deadline time.Time) error {
	const soSendTimeout = 0x1005
	ms := int(time.Until(deadline).Milliseconds())
	if ms < 1 {
		return os.ErrDeadlineExceeded
	}
	for _, opt := range []int{soSendTimeout, windows.SO_RCVTIMEO} {
		if err := windows.SetsockoptInt(windows.Handle(c), windows.SOL_SOCKET, opt, ms); err != nil {
			return err
		}
	}
	return nil
}

func newLoadDialer() (func(string) (echoConn, error), int) {
	// Bind distinct loopback endpoints to avoid exhausting the dynamic port
	// pool. Vary the subnet between runs to avoid previous TIME_WAIT sockets.
	subnet := byte(1 + os.Getpid()%254)
	var counter atomic.Uint32
	return func(port string) (echoConn, error) {
		target, err := strconv.Atoi(port)
		if err != nil {
			return nil, err
		}
		const perIP = 25000
		for {
			next := int(counter.Add(1) - 1)
			if next >= 254*perIP {
				return nil, errors.New("exhausted loopback endpoints")
			}
			if next%2000 == 0 {
				if _, err := checkHeadroom(); err != nil {
					return nil, err
				}
			}
			fd, err := windows.WSASocket(windows.AF_INET, windows.SOCK_STREAM, 0, nil, 0, windows.WSA_FLAG_OVERLAPPED|windows.WSA_FLAG_NO_HANDLE_INHERIT)
			if err != nil {
				return nil, err
			}
			src := &windows.SockaddrInet4{Addr: [4]byte{127, subnet, 0, byte(1 + next/perIP)}, Port: 20000 + next%perIP}
			if err = windows.Bind(fd, src); err != nil {
				windows.Closesocket(fd)
				if errors.Is(err, windows.WSAEADDRINUSE) || errors.Is(err, windows.WSAEACCES) {
					continue
				}
				return nil, err
			}
			if err = windows.Connect(fd, &windows.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}, Port: target}); err != nil {
				windows.Closesocket(fd)
				return nil, err
			}
			return loadSocket(fd), nil
		}
	}, 6
}

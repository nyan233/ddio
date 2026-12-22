package ddio

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// A Unix path is literal, including '?' and ':'. Do not run it through the
// historical TCP weight parser or the DNS resolver.
func parseAddress(addr string) (network, address string, err error) {
	switch {
	case strings.HasPrefix(addr, "unix://"):
		addr = strings.TrimPrefix(addr, "unix://")
	case strings.HasPrefix(addr, "/"), strings.HasPrefix(addr, "@"):
		// Allow reusing a bound UnixAddr.String() directly.
	default:
		if scheme, target, ok := strings.Cut(addr, "://"); ok {
			switch scheme {
			case "udp", "udp4", "udp6":
				_, _, err = net.SplitHostPort(target)
				return scheme, target, err
			}
		}
		address, err = tcpAddress(addr)
		return "tcp", address, err
	}
	if addr == "" || strings.IndexByte(addr, 0) >= 0 {
		return "", "", &net.AddrError{Err: "invalid Unix socket name", Addr: addr}
	}
	return "unix", addr, nil
}

// Accept plain host:port and the historical tcp://host:port?level=N form.
// Listener weights no longer multiply the reactor count.
func tcpAddress(addr string) (string, error) {
	addr = strings.TrimPrefix(addr, "tcp://")
	host, query, hasQuery := strings.Cut(addr, "?")
	if hasQuery {
		level, err := strconv.Atoi(strings.TrimPrefix(query, "level="))
		if !strings.HasPrefix(query, "level=") || err != nil || level < 1 || level > 10 {
			return "", fmt.Errorf("ddio: invalid listener weight in %q", addr)
		}
	}
	if i := strings.LastIndexByte(host, ':'); i >= 0 && net.ParseIP(host[:i]) != nil && strings.Contains(host[:i], ":") {
		host = net.JoinHostPort(host[:i], host[i+1:])
	}
	_, _, err := net.SplitHostPort(host)
	return host, err
}

func timeoutMillis(d time.Duration) int {
	if d < 0 {
		return -1
	}
	if d > 24*time.Hour {
		return 86400000
	}
	return int((d + time.Millisecond - 1) / time.Millisecond)
}

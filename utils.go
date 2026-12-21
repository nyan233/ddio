package ddio

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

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

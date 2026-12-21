//go:build unix

package ddio

import (
	"context"
	"net"
	"net/netip"
	"time"

	sock "github.com/nyan233/ddio/internal/conn_handler"
)

func (cfg *EngineConfig) dialSocket(ctx context.Context, addr string) (socket, error) {
	if err := ctx.Err(); err != nil {
		return socket{}, err
	}
	if target, err := netip.ParseAddrPort(addr); err == nil && target.Addr() != netip.IPv6Unspecified() {
		return cfg.dialTCP(ctx, target)
	}
	host, service, err := net.SplitHostPort(addr)
	if err != nil {
		return socket{}, err
	}
	port, err := net.DefaultResolver.LookupPort(ctx, "tcp", service)
	if err != nil {
		return socket{}, err
	}
	if host == "" {
		return cfg.dialTCP(ctx, netip.AddrPortFrom(netip.IPv4Unspecified(), uint16(port)))
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return socket{}, err
	}
	var primary, fallback []netip.AddrPort
	for _, ip := range ips {
		hostIP, ok := netip.AddrFromSlice(ip.IP)
		if !ok {
			continue
		}
		a := netip.AddrPortFrom(hostIP.Unmap().WithZone(ip.Zone), uint16(port))
		if len(primary) == 0 || a.Addr().Is4() == primary[0].Addr().Is4() {
			primary = append(primary, a)
		} else {
			fallback = append(fallback, a)
		}
	}
	if len(primary) == 0 {
		return socket{}, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
	}
	if primary[0].Addr() == netip.IPv6Unspecified() {
		fallback = append(fallback, netip.AddrPortFrom(netip.IPv4Unspecified(), uint16(port)))
	}
	if len(fallback) == 0 {
		return cfg.dialList(ctx, primary)
	}
	return cfg.dialDualStack(ctx, primary, fallback)
}

func (cfg *EngineConfig) dialTCP(ctx context.Context, target netip.AddrPort) (socket, error) {
	family, sa, err := unixTarget(target)
	if err == nil {
		var fd int
		fd, err = sock.DialTCP(ctx, family, sa)
		if err == nil {
			return cfg.connected(fd, nil)
		}
	}
	return socket{}, &net.OpError{Op: "dial", Net: "tcp", Addr: net.TCPAddrFromAddrPort(target), Err: err}
}

func (cfg *EngineConfig) dialList(ctx context.Context, targets []netip.AddrPort) (socket, error) {
	var first error
	for i, target := range targets {
		// Leave time for later addresses of the same family if one stalls.
		attempt := ctx
		var cancel context.CancelFunc
		if deadline, ok := ctx.Deadline(); ok && i+1 < len(targets) {
			share := time.Until(deadline) / time.Duration(len(targets)-i)
			if share < 2*time.Second {
				share = 2 * time.Second
			}
			attempt, cancel = context.WithTimeout(ctx, share)
		}
		s, err := cfg.dialTCP(attempt, target)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return s, nil
		}
		if ctx.Err() != nil {
			return socket{}, ctx.Err()
		}
		if first == nil {
			first = err
		}
	}
	return socket{}, first
}

// Give the resolver's preferred family a head start. A stalled IPv6 route
// must not prevent a dual-stack host from being reached over IPv4 (or vice versa).
func (cfg *EngineConfig) dialDualStack(ctx context.Context, primary, fallback []netip.AddrPort) (socket, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		s   socket
		err error
	}
	results := make(chan result)
	try := func(targets []netip.AddrPort) {
		s, err := cfg.dialList(ctx, targets)
		select {
		case results <- result{s, err}:
		case <-ctx.Done():
			if err == nil {
				sock.Close(s.fd)
			}
		}
	}
	go try(primary)
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return socket{}, ctx.Err()
	case r := <-results:
		if r.err == nil {
			return r.s, nil
		}
		return cfg.dialList(ctx, fallback)
	case <-timer.C:
		go try(fallback)
	}
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return socket{}, ctx.Err()
		case r := <-results:
			if r.err == nil || i == 1 {
				return r.s, r.err
			}
		}
	}
}

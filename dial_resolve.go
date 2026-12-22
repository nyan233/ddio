package ddio

import (
	"context"
	"net"
	"net/netip"
	"time"
)

func (e *Engine) resolveDial(parent context.Context, network, addr string, session any, done func(Conn, error)) {
	defer e.workers.Done()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := onCancel(e.ctx, cancel)
	defer stop()

	primary, fallback, err := resolveIP(ctx, network, addr)
	if err == nil && ctx.Err() == nil {
		if network != "tcp" {
			// UDP connect completes locally. There is no handshake to race.
			for _, target := range append(primary, fallback...) {
				if ctx.Err() != nil {
					break
				}
				err = e.submitUDPDial(network, target, session, &dialAttempt{ctx: parent, done: done})
				if err == nil {
					return
				}
			}
		} else if len(primary) == 1 && len(fallback) == 0 {
			// The reactor takes over cancellation from this point on.
			err = e.submitDial(primary[0], session, &dialAttempt{ctx: parent, done: done})
			if err == nil {
				return
			}
		} else {
			race := &dialRace{cancel: cancel, done: done}
			err = e.dialAddresses(ctx, session, race, primary, fallback)
			if !race.won.CompareAndSwap(false, true) {
				return // a reactor owns the result, including an OnOpen rejection
			}
		}
	}
	if e.ctx.Err() != nil {
		err = ErrEngineClosed
	} else if parent.Err() != nil {
		err = parent.Err()
	}
	done(nil, err)
}

func matchesFamily(network string, ip netip.Addr) bool {
	return (network != "udp4" || ip.Is4()) && (network != "udp6" || ip.Is6())
}

func resolveIP(ctx context.Context, network, addr string) (primary, fallback []netip.AddrPort, err error) {
	host, service, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, nil, err
	}
	port, err := net.DefaultResolver.LookupPort(ctx, network, service)
	if err != nil {
		return nil, nil, err
	}
	if host == "" {
		ip := netip.IPv4Unspecified()
		if network == "udp6" {
			ip = netip.IPv6Unspecified()
		}
		return []netip.AddrPort{netip.AddrPortFrom(ip, uint16(port))}, nil, nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, nil, err
	}
	for _, ip := range ips {
		hostIP, ok := netip.AddrFromSlice(ip.IP)
		if !ok {
			continue
		}
		a := netip.AddrPortFrom(hostIP.Unmap().WithZone(ip.Zone), uint16(port))
		if !matchesFamily(network, a.Addr()) {
			continue
		}
		if len(primary) == 0 || a.Addr().Is4() == primary[0].Addr().Is4() {
			primary = append(primary, a)
		} else {
			fallback = append(fallback, a)
		}
	}
	if len(primary) == 0 {
		return nil, nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
	}
	// Match net.ResolveUDPAddr's IPv4 preference for host names. A UDP
	// connect to an unbound IPv6 address can succeed just as easily.
	if network == "udp" && len(fallback) > 0 && primary[0].Addr().Is6() {
		primary, fallback = fallback, primary
	}
	if network == "tcp" && primary[0].Addr() == netip.IPv6Unspecified() {
		fallback = append(fallback, netip.AddrPortFrom(netip.IPv4Unspecified(), uint16(port)))
	}
	return primary, fallback, nil
}

// Coordinate retries only for multi-address names. The resolver's preferred
// family gets a head start. Each family has at most one attempt in a reactor,
// so both can report failure without blocking even after a winner cancels ctx.
func (e *Engine) dialAddresses(ctx context.Context, session any, race *dialRace, primary, fallback []netip.AddrPort) error {
	type failure struct {
		family int
		err    error
	}
	failed := make(chan failure, 2)
	remaining := [2][]netip.AddrPort{primary, fallback}
	start := func(family int) {
		list := remaining[family]
		remaining[family] = list[1:]
		attempt := ctx
		var cancel context.CancelFunc
		if deadline, ok := ctx.Deadline(); ok && len(list) > 1 {
			// Leave time for later addresses if one stalls.
			share := time.Until(deadline) / time.Duration(len(list))
			if share < 2*time.Second {
				share = 2 * time.Second
			}
			attempt, cancel = context.WithTimeout(ctx, share)
		}
		report := func(_ Conn, err error) {
			if cancel != nil {
				cancel()
			}
			failed <- failure{family, err}
		}
		if err := e.submitDial(list[0], session, &dialAttempt{ctx: attempt, race: race, done: report}); err != nil {
			report(nil, err)
		}
	}

	start(0)
	active := 1
	var stagger <-chan time.Time
	if len(fallback) != 0 {
		timer := time.NewTimer(300 * time.Millisecond)
		defer timer.Stop()
		stagger = timer.C
	}
	var first error
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stagger:
			stagger = nil
			start(1)
			active++
		case f := <-failed:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if first == nil {
				first = f.err
			}
			if len(remaining[f.family]) != 0 {
				start(f.family)
			} else if stagger != nil {
				stagger = nil
				start(1)
			} else {
				active--
				if active == 0 {
					return first
				}
			}
		}
	}
}

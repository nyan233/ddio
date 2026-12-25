// Package socket implements the nonblocking socket operations used by ddio.
package socket

import (
	"net"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"
)

// Target converts an IP endpoint to its platform socket address.
func Target(a netip.AddrPort) (int, Addr, error) {
	ip := a.Addr().Unmap()
	if !ip.IsValid() {
		return 0, nil, net.InvalidAddrError("missing IP address")
	}
	if ip.Is4() {
		return ipv4, &inet4{Port: int(a.Port()), Addr: ip.As4()}, nil
	}
	sa := &inet6{Port: int(a.Port()), Addr: ip.As16()}
	if zone := ip.Zone(); zone != "" {
		n, err := strconv.ParseUint(zone, 10, 32)
		if err != nil {
			iface, err := net.InterfaceByName(zone)
			if err != nil {
				return 0, nil, err
			}
			n = uint64(iface.Index)
		}
		sa.ZoneId = uint32(n)
	}
	return ipv6, sa, nil
}

type zoneName struct {
	id      uint32
	name    string
	expires time.Time
}

// InterfaceByIndex may enumerate all links. Don't serialize every scoped
// accept behind a routing table dump. Bound both memory and rename staleness.
var zones [16]atomic.Pointer[zoneName]

func interfaceZone(id uint32) string {
	slot := &zones[id%uint32(len(zones))]
	now := time.Now()
	if z := slot.Load(); z != nil && z.id == id && now.Before(z.expires) {
		return z.name
	}
	if iface, err := net.InterfaceByIndex(int(id)); err == nil {
		slot.Store(&zoneName{id: id, name: iface.Name, expires: now.Add(time.Second)})
		return iface.Name
	}
	return strconv.FormatUint(uint64(id), 10)
}

func AddrPort(sa Addr) netip.AddrPort {
	if v, ok := sa.(*inet4); ok {
		return netip.AddrPortFrom(netip.AddrFrom4(v.Addr), uint16(v.Port))
	}
	v := sa.(*inet6)
	ip := netip.AddrFrom16(v.Addr).Unmap()
	if v.ZoneId != 0 {
		ip = ip.WithZone(interfaceZone(v.ZoneId))
	}
	return netip.AddrPortFrom(ip, uint16(v.Port))
}

func Endpoints(fd int, peer Addr) (local, remote Addr, err error) {
	local, err = localAddr(fd)
	if err == nil && peer == nil {
		peer, err = peerAddr(fd)
	}
	return local, peer, err
}

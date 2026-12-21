// Package socket implements the nonblocking socket operations used by ddio.
package socket

import (
	"net"
	"net/netip"
	"strconv"
)

// Target converts a TCP endpoint to its platform socket address.
func Target(a netip.AddrPort) (int, Addr, error) {
	ip := a.Addr().Unmap()
	if !ip.IsValid() {
		return 0, nil, net.InvalidAddrError("missing TCP address")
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

func AddrPort(sa Addr) netip.AddrPort {
	if v, ok := sa.(*inet4); ok {
		return netip.AddrPortFrom(netip.AddrFrom4(v.Addr), uint16(v.Port))
	}
	v := sa.(*inet6)
	ip := netip.AddrFrom16(v.Addr).Unmap()
	if v.ZoneId != 0 {
		zone := strconv.Itoa(int(v.ZoneId))
		if iface, err := net.InterfaceByIndex(int(v.ZoneId)); err == nil {
			zone = iface.Name
		}
		ip = ip.WithZone(zone)
	}
	return netip.AddrPortFrom(ip, uint16(v.Port))
}

func Endpoints(fd int, peer Addr) (local, remote netip.AddrPort, err error) {
	sa, err := localAddr(fd)
	if err == nil && peer == nil {
		peer, err = peerAddr(fd)
	}
	if err != nil {
		return local, remote, err
	}
	return AddrPort(sa), AddrPort(peer), nil
}

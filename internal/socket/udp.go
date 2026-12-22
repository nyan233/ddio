package socket

import (
	"net"
	"net/netip"
	"syscall"
)

// ListenUDP binds a nonblocking datagram socket. For a wildcard address
// without a family hint, try a dual-stack socket before falling back to IPv4.
func ListenUDP(network string, a *net.UDPAddr) (int, netip.AddrPort, error) {
	target := a.AddrPort()
	if len(a.IP) == 0 {
		ip := netip.IPv6Unspecified()
		if network == "udp4" {
			ip = netip.IPv4Unspecified()
		}
		target = netip.AddrPortFrom(ip, target.Port())
	}
	fd, local, err := listenUDP(target, network == "udp6")
	if err != nil && network == "udp" && len(a.IP) == 0 && FamilyUnavailable(err) {
		return listenUDP(netip.AddrPortFrom(netip.IPv4Unspecified(), target.Port()), false)
	}
	return fd, local, err
}

func listenUDP(target netip.AddrPort, v6only bool) (int, netip.AddrPort, error) {
	family, sa, err := Target(target)
	if err != nil {
		return -1, netip.AddrPort{}, err
	}
	fd, err := udpSocket(family)
	if err != nil {
		return -1, netip.AddrPort{}, err
	}
	if family == ipv6 && target.Addr().IsUnspecified() {
		err = setV6Only(fd, v6only)
	}
	if err == nil {
		err = bindUDP(fd, sa)
	}
	if err == nil {
		sa, err = localAddr(fd)
	}
	if err != nil {
		Close(fd)
		return -1, netip.AddrPort{}, err
	}
	return fd, AddrPort(sa), nil
}

// DialUDP associates a peer without a handshake. Query both endpoints so
// RemoteAddr reflects any OS substitution for an unspecified target.
func DialUDP(target netip.AddrPort) (fd int, local, remote netip.AddrPort, err error) {
	family, sa, err := Target(target)
	if err != nil {
		return -1, local, remote, err
	}
	fd, err = udpSocket(family)
	if err != nil {
		return -1, local, remote, err
	}
	if err = connect(fd, sa); err == nil {
		var l, r Addr
		l, r, err = Endpoints(fd, nil)
		if err == nil {
			return fd, AddrPort(l), AddrPort(r), nil
		}
	}
	Close(fd)
	return -1, local, remote, err
}

// A dual-stack listener receives unmapped IPv4 addresses but must send to
// IPv4-mapped IPv6 addresses on its AF_INET6 descriptor.
func PacketTarget(a netip.AddrPort, v6 bool) (Addr, error) {
	ip := a.Addr().Unmap()
	if v6 && ip.Is4() {
		return &inet6{Port: int(a.Port()), Addr: ip.As16()}, nil
	}
	if !v6 && ip.Is6() {
		return nil, syscall.EAFNOSUPPORT
	}
	_, sa, err := Target(a)
	return sa, err
}

// Packet borrows Data from a PacketReader until its next Read.
type Packet struct {
	Data []byte
	From netip.AddrPort
	Err  error
}

// singlePacketReader is also the fallback when the kernel cannot batch.
type singlePacketReader struct {
	one [1]Packet
}

func (r *singlePacketReader) Read(fd int, buf []byte) ([]Packet, error) {
	n, from, err := RecvPacket(fd, buf)
	if err != nil {
		return nil, err
	}
	p := Packet{Data: buf[:n:n]}
	if from != nil {
		p.From = AddrPort(from)
	}
	r.one[0] = p
	return r.one[:], nil
}

package ddio

import (
	"net"
	"net/netip"

	sock "github.com/nyan233/ddio/internal/socket"
)

func udpSocket(fd int, local, remote netip.AddrPort) socket {
	s := socket{fd: fd, extra: &socketExtra{udp: &UDPConn{peer: remote}}}
	s.setIPAddrs(local, remote)
	return s
}

// A UDP listener is one reactor registration. Bind and register before any
// goroutines start so NewEngine can report failures and roll back all binds.
func (e *Engine) listenUDP(network, address string) error {
	a, err := net.ResolveUDPAddr(network, address)
	if err != nil {
		return &net.OpError{Op: "listen", Net: network, Err: err}
	}
	fd, local, err := sock.ListenUDP(network, a)
	if err != nil {
		return &net.OpError{Op: "listen", Net: network, Addr: a, Err: err}
	}
	c, err := e.newConn(udpSocket(fd, local, netip.AddrPort{}), nil, nil)
	if err != nil {
		return err
	}
	r := c.r
	if err := r.addRead(c); err != nil {
		sock.Close(fd)
		return &net.OpError{Op: "listen", Net: network, Addr: a, Err: err}
	}
	r.conns[c.id] = c
	r.inbox = append(r.inbox, c)
	e.addrs = append(e.addrs, c.udp().LocalAddr)
	return nil
}

func (e *Engine) submitUDPDial(network string, target netip.AddrPort, session any, d *dialAttempt) error {
	target = netip.AddrPortFrom(target.Addr().Unmap(), target.Port())
	if !matchesFamily(network, target.Addr()) {
		return dialError(net.UDPAddrFromAddrPort(target), net.InvalidAddrError("wrong address family"))
	}
	fd, local, remote, err := sock.DialUDP(target)
	if err != nil {
		return dialError(net.UDPAddrFromAddrPort(target), err)
	}
	return e.register(udpSocket(fd, local, remote), session, d)
}

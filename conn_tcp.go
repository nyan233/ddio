package ddio

import (
	"io"
	"net"
	"net/netip"

	sock "github.com/nyan233/ddio/internal/socket"
)

// TCPConn is a nonblocking TCP stream.
type TCPConn struct {
	streamConn
	// Group both ports to avoid padding each AddrPort.
	localIP, remoteIP     netip.Addr
	localPort, remotePort uint16
}

func newTCPConn(fd int) *TCPConn {
	c := &TCPConn{}
	c.fd = fd
	return c
}

func (c *TCPConn) setEndpoints(local, remote sock.Addr, cfg *EngineConfig) {
	c.setAddrs(sock.AddrPort(local), sock.AddrPort(remote))
	sock.ConfigureTCP(c.fd, cfg.DisableKeepAlive)
}

func (c *TCPConn) setAddrs(local, remote netip.AddrPort) {
	c.localIP, c.remoteIP = local.Addr(), remote.Addr()
	c.localPort, c.remotePort = local.Port(), remote.Port()
}

func (c *TCPConn) LocalAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(c.localIP, c.localPort))
}

func (c *TCPConn) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(c.remoteIP, c.remotePort))
}

// CopyFrom streams src into this TCP connection.
func (c *TCPConn) CopyFrom(src io.Reader) (int64, error) {
	return copyFrom(c, src)
}

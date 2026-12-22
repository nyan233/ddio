package ddio

import (
	"io"
	"net"

	sock "github.com/nyan233/ddio/internal/socket"
)

// UnixSocketConn is a nonblocking Unix domain stream.
type UnixSocketConn struct {
	streamConn
	local, remote string
}

func newUnixSocketConn(fd int) *UnixSocketConn {
	c := &UnixSocketConn{}
	c.fd = fd
	return c
}

func (c *UnixSocketConn) setEndpoints(local, remote sock.Addr, _ *EngineConfig) {
	c.local = local.(*sock.UnixAddr).Name
	c.remote = remote.(*sock.UnixAddr).Name
}

func unixAddr(name string) *net.UnixAddr {
	return &net.UnixAddr{Net: "unix", Name: name}
}

func (c *UnixSocketConn) LocalAddr() net.Addr  { return unixAddr(c.local) }
func (c *UnixSocketConn) RemoteAddr() net.Addr { return unixAddr(c.remote) }

// CopyFrom streams src into this Unix socket.
func (c *UnixSocketConn) CopyFrom(src io.Reader) (int64, error) {
	return copyFrom(c, src)
}

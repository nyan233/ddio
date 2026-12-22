//go:build !linux

package ddio

import (
	"net"
	"os"
)

type splicePipe struct{}

func (*splicePipe) shutdown() {}

func (c *streamConn) spliceLocked(src *streamConn, size int) (int, error) {
	return c.spliceBufferedLocked(src, size)
}

func (c *streamConn) copyToFile(file *os.File) (int64, error) {
	return c.copyToWriter(file)
}

func (c *streamConn) copyFromNet(src net.Conn, size int) (int64, error) {
	return c.copyFromNetBuffered(src, size)
}

func (c *streamConn) copyToNet(dst net.Conn) (int64, error) {
	return c.copyToWriter(dst)
}

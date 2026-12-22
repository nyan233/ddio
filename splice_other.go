//go:build !linux

package ddio

import "os"

type splicePipe struct{}

func (*splicePipe) shutdown() {}

func (c *TCPConn) spliceLocked(src *TCPConn, size int) (int, error) {
	return c.spliceBufferedLocked(src, size)
}

func (c *TCPConn) copyToFile(file *os.File) (int64, error) {
	return c.copyToWriter(file)
}

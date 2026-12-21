//go:build windows

package ddio

import (
	"errors"

	"golang.org/x/sys/windows"
)

// A zero-length receive notifies the reactor without lending its shared
// buffer to the OS. The callback consumes the actual bytes synchronously.
func (p *iocp) armRead(fd int, id uint64) error {
	op := &operation{id: id}
	var b windows.WSABuf
	err := windows.WSARecv(windows.Handle(fd), &b, 1, nil, &op.flags, &op.ov, nil)
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	p.pending[&op.ov] = op
	return nil
}
func (p *iocp) setWrite(c *TCPConn, on bool) error {
	if !on {
		return nil
	}
	op := &operation{id: c.id, writer: c}
	head := c.head
	b := windows.WSABuf{Len: uint32(head.end - head.start), Buf: &head.buf[head.start]}
	err := windows.WSASend(windows.Handle(c.fd), &b, 1, nil, 0, &op.ov, nil)
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	p.pending[&op.ov] = op
	p.writing[c.fd] = op
	c.inFlight = true
	return nil
}

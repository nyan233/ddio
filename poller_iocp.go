//go:build windows

package ddio

import (
	"errors"
	"io"
	"time"

	sock "github.com/nyan233/ddio/internal/socket"
	"golang.org/x/sys/windows"
)

// Each completion port is consumed by exactly one reactor. Live overlapped
// objects stay reachable until dequeued, including after closesocket.
type iocp struct {
	port    windows.Handle
	pending map[*windows.Overlapped]*operation
	writing map[int]*operation
}

type operation struct {
	ov      windows.Overlapped
	owner   *connBase // original read or connect, retained until completion
	flags   uint32
	connect bool
	packet  bool
	writer  *streamConn
	retired *segment
}

const nativeBackend = IOCP

func nativePoller() (poller, error) {
	port, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 1)
	if errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
		return nil, ErrBackendUnavailable
	}
	if err != nil {
		return nil, err
	}
	return &iocp{port: port, pending: make(map[*windows.Overlapped]*operation), writing: make(map[int]*operation)}, nil
}
func (*iocp) name() Backend { return nativeBackend }
func (p *iocp) associate(fd int) error {
	_, err := windows.CreateIoCompletionPort(windows.Handle(fd), p.port, 0, 1)
	return err
}
func (p *iocp) add(c *connBase) error {
	if err := p.associate(c.fd); err != nil {
		return err
	}
	return p.armRead(c, false)
}
func (p *iocp) addPacket(c *connBase) error {
	if err := p.associate(c.fd); err != nil {
		return err
	}
	return p.armRead(c, true)
}
func (p *iocp) connect(c *connBase, peer sock.Addr) error {
	// ConnectEx requires a bound socket. Associate it before submission so
	// even an immediate success is delivered through this completion port.
	var local windows.Sockaddr = &windows.SockaddrInet4{}
	if _, ok := peer.(*windows.SockaddrInet6); ok {
		local = &windows.SockaddrInet6{}
	}
	h := windows.Handle(c.fd)
	if err := windows.Bind(h, local); err != nil {
		return err
	}
	if err := p.associate(c.fd); err != nil {
		return err
	}
	op := &operation{owner: c, connect: true}
	err := windows.ConnectEx(h, peer, nil, 0, nil, &op.ov)
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	p.pending[&op.ov] = op
	return nil
}
func (p *iocp) finishConnect(c *connBase) error {
	if err := windows.Setsockopt(windows.Handle(c.fd), windows.SOL_SOCKET, windows.SO_UPDATE_CONNECT_CONTEXT, nil, 0); err != nil {
		return err
	}
	return p.armRead(c, false)
}
func (p *iocp) wake() error { return windows.PostQueuedCompletionStatus(p.port, 0, 0, nil) }
func (p *iocp) remove(fd int) {
	// Ownership of the submitted head transfers to its completion, even
	// when cancellation races a successful send. Drop all other runs now.
	if op := p.writing[fd]; op != nil {
		c := op.writer
		op.retired = c.head
		c.head = c.head.next
		op.retired.next = nil
		delete(p.writing, fd)
	}
	_ = windows.CancelIoEx(windows.Handle(fd), nil)
}
func (p *iocp) close() {
	var dst [1]event
	for len(p.pending) > 0 {
		if _, err := p.wait(dst[:], -1); err != nil {
			break
		}
	}
	windows.CloseHandle(p.port)
}

func (p *iocp) wait(dst []event, d time.Duration) (int, error) {
	var n uint32
	var key uintptr
	var ov *windows.Overlapped
	err := windows.GetQueuedCompletionStatus(p.port, &n, &key, &ov, uint32(timeoutMillis(d)))
	if ov == nil {
		if errors.Is(err, windows.WAIT_TIMEOUT) {
			return 0, nil
		}
		return 0, err
	}
	op := p.pending[ov]
	delete(p.pending, ov)
	if op == nil {
		return 0, errors.New("ddio: unknown completion")
	}
	if op.retired != nil {
		op.writer.releaseSegment(op.retired)
		return 0, nil
	}
	if op.writer != nil {
		delete(p.writing, op.writer.fd)
		p.completeWrite(op.writer, int(n), err)
		return 0, nil
	}
	// An old completion can arrive after closesocket and handle reuse.
	// Only this reactor can retire a live owner between wait and dispatch.
	if op.owner.isClosing() {
		return 0, nil
	}
	if op.packet && (err == windows.WSAEMSGSIZE || err == windows.ERROR_MORE_DATA) {
		err = nil // a nonempty datagram was peeked with a zero-sized buffer
	}
	dst[0] = event{fd: op.owner.fd, read: !op.connect, write: op.connect, err: err}
	return 1, nil
}

// A send completion belongs to its original writer even if the handle is
// reused. Retired sends have already been handled by wait.
func (p *iocp) completeWrite(c *streamConn, n int, err error) {
	c.mu.Lock()
	defer c.unlockAndNotify()
	c.inFlight = false
	if c.isClosing() {
		return
	}
	if err == nil && n == 0 {
		err = io.ErrNoProgress
		if c.head.source != nil {
			err = io.ErrUnexpectedEOF
		}
	}
	if err != nil {
		c.failLocked(err)
		return
	}
	c.consume(n)
	if c.pending == 0 {
		// Disarm before releasing the lock. A racing Write can then
		// request a new send without waiting for a second reactor pass.
		c.setWatching(false)
		if c.drain != nil {
			c.requestSyncLocked()
		}
		return
	}
	if err := p.setWrite(c, true); err != nil {
		c.failLocked(err)
	}
}

func (p *iocp) setRead(conn reactorConn, on bool) error {
	if !on {
		return nil // the current receive has completed
	}
	c := conn.base()
	_, packet := conn.(*UDPConn)
	return p.armRead(c, packet)
}

// A zero-length receive leaves all bytes in the socket for OnRead or
// OnData. Rearming after a partial read notifies us of the remaining bytes.
func (p *iocp) armRead(c *connBase, packet bool) error {
	op := &operation{owner: c, packet: packet}
	if packet {
		// A zero-length receive without PEEK would discard a whole datagram.
		op.flags = windows.MSG_PEEK
	}
	var b windows.WSABuf
	err := windows.WSARecv(windows.Handle(c.fd), &b, 1, nil, &op.flags, &op.ov, nil)
	if packet && (err == windows.WSAEMSGSIZE || err == windows.ERROR_MORE_DATA) {
		// Synchronous failures do not post their own completion.
		err = windows.PostQueuedCompletionStatus(p.port, 0, 0, &op.ov)
	}
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	p.pending[&op.ov] = op
	return nil
}
func (p *iocp) setWrite(c *streamConn, on bool) error {
	if !on {
		return nil
	}
	op := &operation{writer: c}
	head := c.head
	var err error
	if file, ok := head.source.(*transmitRange); ok {
		err = file.submit(windows.Handle(c.fd), head, &op.ov)
	} else {
		b := windows.WSABuf{Len: uint32(head.end - head.start), Buf: &head.buf[head.start]}
		err = windows.WSASend(windows.Handle(c.fd), &b, 1, nil, 0, &op.ov, nil)
	}
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	p.pending[&op.ov] = op
	p.writing[c.fd] = op
	c.inFlight = true
	return nil
}

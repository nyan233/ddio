//go:build windows

package ddio

import (
	"errors"
	"io"
	"time"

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
	id      uint64
	flags   uint32
	writer  *TCPConn
	retired *segment
}

func nativePoller(cfg EngineConfig) (poller, error) {
	if cfg.Backend == Auto && cfg.Handler.OnRead != nil {
		return newPoll()
	}
	if cfg.Backend != Auto && cfg.Backend != IOCP {
		return nil, ErrBackendUnavailable
	}
	port, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 1)
	if errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
		return nil, ErrBackendUnavailable
	}
	if err != nil {
		return nil, err
	}
	return &iocp{port: port, pending: make(map[*windows.Overlapped]*operation), writing: make(map[int]*operation)}, nil
}
func (*iocp) name() Backend { return IOCP }
func (p *iocp) add(fd int, id uint64) error {
	if _, err := windows.CreateIoCompletionPort(windows.Handle(fd), p.port, uintptr(id), 1); err != nil {
		return err
	}
	return p.armRead(fd, id)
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
		op.writer.r.pool.release(op.retired)
		return 0, nil
	}
	if op.writer != nil {
		delete(p.writing, op.writer.fd)
		if err == nil && n == 0 {
			err = io.ErrNoProgress
		}
	}
	dst[0] = event{id: op.id, read: op.writer == nil, completed: int(n), err: err}
	return 1, nil
}

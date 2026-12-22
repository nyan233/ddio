package ddio

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// Workstation Windows permits just two outstanding TransmitFile requests
// system-wide. Prefer the buffered path there, as the Go net package does.
const workstation = 1 // VER_NT_WORKSTATION

var (
	serverWindows = windows.RtlGetVersion().ProductType != workstation
	reopenFile    = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")
)

type transmitRange struct {
	handle windows.Handle
	offset int64
}

func (*iocp) openRange(file *os.File, offset int64) transferSource {
	if !serverWindows || reopenFile.Find() != nil {
		return nil
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return nil
	}
	// Reopen the same file object without a pathname lookup. Unlike a
	// duplicate handle this has a cursor independent of the caller's file.
	var handle windows.Handle
	err = raw.Control(func(fd uintptr) {
		const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
		h, _, _ := reopenFile.Call(fd, windows.GENERIC_READ, share, windows.FILE_FLAG_SEQUENTIAL_SCAN)
		handle = windows.Handle(h)
	})
	if err != nil || handle == windows.InvalidHandle {
		return nil
	}
	return &transmitRange{handle: handle, offset: offset}
}

// Only the reactor submits overlapped requests and owns their completions.
// A prewrite must stop here, including one triggered by a later Write.
func (*transmitRange) send(_, _, _ int) (int, error) { return 0, syscall.EAGAIN }
func (*transmitRange) retain() error                 { return nil }
func (f *transmitRange) close()                      { windows.CloseHandle(f.handle) }

func (f *transmitRange) submit(dst windows.Handle, head *segment, ov *windows.Overlapped) error {
	pos := f.offset + int64(head.start)
	ov.Offset, ov.OffsetHigh = uint32(pos), uint32(pos>>32)
	size := head.end - head.start
	if size > flushBudget {
		size = flushBudget
	}
	return windows.TransmitFile(dst, f.handle, uint32(size), 0, ov, nil, 0)
}

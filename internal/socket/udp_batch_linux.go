package socket

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux struct mmsghdr ends in an unsigned int followed by native padding.
type batchMessage struct {
	hdr    unix.Msghdr
	length uint32
}

func receivePackets(fd int, msgs *batchMessage, count int) (int, unix.Errno) {
	n, _, errno := unix.Syscall6(unix.SYS_RECVMMSG, uintptr(fd),
		uintptr(unsafe.Pointer(msgs)), uintptr(count), unix.MSG_DONTWAIT, 0, 0)
	return int(n), errno
}

func batchUnavailable(err unix.Errno) bool {
	return err == unix.ENOSYS || err == unix.EOPNOTSUPP || err == unix.EPERM || err == unix.EACCES
}

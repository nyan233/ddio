//go:build darwin && !ios && !ddio_no_recvmsg_x

package socket

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// XNU's private struct msghdr_x extends msghdr with a size_t msg_datalen.
// See bsd/sys/socket_private.h. Use the first nonblocking read as the probe.
type batchMessage struct {
	hdr    unix.Msghdr
	length uintptr
}

func receivePackets(fd int, msgs *batchMessage, count int) (int, unix.Errno) {
	n, _, errno := unix.Syscall6(unix.SYS_RECVMSG_X, uintptr(fd),
		uintptr(unsafe.Pointer(msgs)), uintptr(count), unix.MSG_DONTWAIT, 0, 0)
	return int(n), errno
}

func batchUnavailable(err unix.Errno) bool {
	return err == unix.ENOSYS || err == unix.ENOTSUP || err == unix.EOPNOTSUPP ||
		err == unix.EINVAL || err == unix.EPERM || err == unix.EACCES
}

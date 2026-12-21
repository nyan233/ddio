//go:build unix && !darwin && !openbsd

package socket

import (
	"runtime"

	"golang.org/x/sys/unix"
)

func setKeepAlivePeriod(fd int) {
	period := 15
	if runtime.GOOS == "dragonfly" {
		period *= 1000 // DragonFly expects milliseconds.
	}
	_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, period)
	_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, period)
	_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_KEEPCNT, 9)
}

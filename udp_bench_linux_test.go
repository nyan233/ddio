package ddio

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// BenchmarkUDPReceive uses segmentation to keep the receiver busy with
// one send per burst. Compare platforms with BenchmarkUDPReceivePerPacket.
func BenchmarkUDPReceive(b *testing.B) {
	benchmarkUDPReceive(b, func(b *testing.B, sender *net.UDPConn, size int) {
		raw, err := sender.SyscallConn()
		if err != nil {
			b.Fatal(err)
		}
		var optErr error
		if err := raw.Control(func(fd uintptr) {
			optErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_UDP, unix.UDP_SEGMENT, size)
		}); err != nil {
			b.Fatal(err)
		}
		if optErr != nil {
			b.Skipf("UDP_SEGMENT unavailable: %v", optErr)
		}
	})
}

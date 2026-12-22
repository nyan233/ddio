//go:build darwin && !ios && !ddio_no_recvmsg_x

package socket

import (
	"bytes"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// Loopback delivery can lag a successful send on macOS. Let the queue fill
// and accept partial batches, including a batch ending in an empty datagram.
func TestPacketReaderDarwinBurst(t *testing.T) {
	fd, local, err := ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer Close(fd)
	var senders [2]*net.UDPConn
	for i := range senders {
		c, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(local))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		senders[i] = c
	}
	var r PacketReader
	buf := make([]byte, 64<<10)
	var largest int
	for round := 0; round < 2; round++ {
		const count = 64
		payloads := make([][]byte, count)
		for i := range payloads {
			size := 128
			if i == 1 {
				size = 0
			}
			if i == 2 {
				size = 8192
			}
			payloads[i] = bytes.Repeat([]byte{byte(i)}, size)
			if _, err := senders[i%2].Write(payloads[i]); err != nil {
				t.Fatal(err)
			}
		}
		total := 0
		for total < count {
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			if n, err := unix.Poll(fds, 2000); n != 1 || err != nil {
				t.Fatalf("received %d of %d packets: %v", total, count, err)
			}
			packets, err := r.Read(fd, buf)
			if err != nil || len(packets) == 0 {
				t.Fatalf("read %d packets: %v", len(packets), err)
			}
			if len(packets) > largest {
				largest = len(packets)
			}
			for _, p := range packets {
				if total >= count || p.Err != nil || len(p.Data) != cap(p.Data) || !bytes.Equal(p.Data, payloads[total]) || p.From.String() != senders[total%2].LocalAddr().String() {
					t.Fatalf("packet %d from %v len=%d err=%v", total, p.From, len(p.Data), p.Err)
				}
				total++
			}
		}
		if packets, err := r.Read(fd, buf); len(packets) != 0 || !WouldBlock(err) {
			t.Fatalf("drained socket: %d packets, %v", len(packets), err)
		}
	}
	if largest < 2 {
		t.Fatal("no read returned multiple queued datagrams")
	}
	t.Logf("largest batch: %d packets", largest)
}

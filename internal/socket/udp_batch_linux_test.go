package socket

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"testing"

	"golang.org/x/sys/unix"
)

// Queue both packets before reading so the batch cannot depend on scheduling.
func TestPacketReaderBurst(t *testing.T) {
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
	large := bytes.Repeat([]byte{0xa5}, 60<<10)
	for _, count := range []int{2, 4, 8, 16, 32, 1} {
		for i := 0; i < count; i++ {
			if _, err := senders[i%2].Write(burstPayload(i, large)); err != nil {
				t.Fatal(err)
			}
		}
		packets, err := r.Read(fd, buf)
		if err != nil || len(packets) != count {
			t.Fatalf("read %d of %d packets: %v", len(packets), count, err)
		}
		for i, p := range packets {
			from := senders[i%2].LocalAddr().(*net.UDPAddr).AddrPort()
			want := netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
			if p.From != want || !bytes.Equal(p.Data, burstPayload(i, large)) || len(p.Data) != cap(p.Data) {
				t.Fatalf("packet %d from %v, len=%d cap=%d", i, p.From, len(p.Data), cap(p.Data))
			}
		}
	}
	if p, err := r.Read(fd, buf); len(p) != 0 || !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("empty socket: %d packets, %v", len(p), err)
	}
}

func burstPayload(i int, large []byte) []byte {
	switch i {
	case 0:
		return nil
	case 1:
		return large
	default:
		return []byte{byte(i)}
	}
}

// A reactor can service both address families. Reusing a slot after an IPv4
// receive must leave enough name space for a full IPv6 socket address.
func TestPacketReaderAddressFamilies(t *testing.T) {
	var reader PacketReader
	buf := make([]byte, 64<<10)
	for _, tc := range []struct {
		network string
		ip      net.IP
	}{
		{"udp4", net.IPv4(127, 0, 0, 1)},
		{"udp6", net.IPv6loopback},
	} {
		fd, local, err := ListenUDP(tc.network, &net.UDPAddr{IP: tc.ip})
		if err != nil {
			if tc.network == "udp6" && FamilyUnavailable(err) {
				t.Skipf("IPv6 unavailable: %v", err)
			}
			t.Fatal(err)
		}
		defer Close(fd)
		c, err := net.DialUDP(tc.network, nil, net.UDPAddrFromAddrPort(local))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Write([]byte("data")); err != nil {
			t.Fatal(err)
		}
		p, err := reader.Read(fd, buf)
		if err != nil || len(p) != 1 || p[0].Err != nil || p[0].From.String() != c.LocalAddr().String() {
			t.Fatalf("socket %s received %v, %v", local, p, err)
		}
	}
}

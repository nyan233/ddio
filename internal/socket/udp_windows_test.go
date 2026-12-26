package socket

import (
	"net/netip"
	"reflect"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestUDPPacketSockaddr(t *testing.T) {
	var raw windows.RawSockaddrAny
	if addr, size, err := packetSockaddr(&raw, nil); addr != nil || size != 0 || err != nil {
		t.Fatalf("connected socket: got %v, %d, %v", addr, size, err)
	}
	for _, tc := range []struct {
		to   Addr
		size int32
	}{
		{&inet4{Port: 0x1234, Addr: [4]byte{127, 0, 0, 1}}, 16},
		{&inet6{Port: 0xabcd, Addr: netip.MustParseAddr("fe80::1").As16(), ZoneId: 7}, 28},
		{&inet6{Port: 65535, Addr: netip.MustParseAddr("::ffff:192.0.2.1").As16()}, 28},
	} {
		addr, size, err := packetSockaddr(&raw, tc.to)
		if err != nil || addr != &raw || size != tc.size {
			t.Fatalf("%v: got %p, %d, %v, want %p, %d, nil", tc.to, addr, size, err, &raw, tc.size)
		}
		got, err := addr.Sockaddr()
		if err != nil || !reflect.DeepEqual(got, tc.to) {
			t.Fatalf("decoded %v, %v, want %v", got, err, tc.to)
		}
	}
}

func TestUDPPacketSockaddrErrors(t *testing.T) {
	var raw windows.RawSockaddrAny
	for _, to := range []Addr{&inet4{Port: -1}, &inet6{Port: 65536}} {
		if _, _, err := packetSockaddr(&raw, to); err != syscall.EINVAL {
			t.Fatalf("%v: got %v, want EINVAL", to, err)
		}
	}
	if _, _, err := packetSockaddr(&raw, &UnixAddr{}); err != syscall.EAFNOSUPPORT {
		t.Fatalf("non-IP address: got %v, want EAFNOSUPPORT", err)
	}
}

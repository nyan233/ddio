package socket

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestScopedEndpointCacheMiss(t *testing.T) {
	const unknown = 1<<31 - 1
	slot := &zones[unknown%len(zones)]
	old := slot.Load()
	defer slot.Store(old)
	for _, entry := range []*zoneName{
		{id: unknown - uint32(len(zones)), name: "collision", expires: time.Now().Add(time.Hour)},
		{id: unknown, name: "expired", expires: time.Now().Add(-time.Second)},
	} {
		slot.Store(entry)
		if got := interfaceZone(unknown); got != "2147483647" {
			t.Fatalf("unknown interface used %q", got)
		}
	}
}

func TestScopedEndpointReuse(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil || len(ifaces) == 0 {
		t.Skip("no network interface available")
	}
	for _, iface := range ifaces {
		sa := &inet6{Addr: netip.MustParseAddr("fe80::1").As16(), ZoneId: uint32(iface.Index), Port: 1234}
		want := netip.AddrPortFrom(netip.MustParseAddr("fe80::1").WithZone(iface.Name), 1234)
		if got := AddrPort(sa); got != want {
			t.Fatalf("endpoint %v, want %v", got, want)
		}
		// The same interface is reused for every accept on a link-local listener.
		if n := testing.AllocsPerRun(10, func() { _ = AddrPort(sa) }); n > 0 {
			t.Fatalf("repeated scoped address conversion allocated %.1f objects", n)
		}
	}
}

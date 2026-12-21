package ddio

import "testing"

func TestTCPAddress(t *testing.T) {
	for in, want := range map[string]string{
		"tcp://127.0.0.1:8080?level=2":                  "127.0.0.1:8080",
		"tcp://fe80::1029:f994:b74a:7bef:8099?level=10": "[fe80::1029:f994:b74a:7bef]:8099",
		"[::1]:0": "[::1]:0", ":0": ":0",
	} {
		if got, err := tcpAddress(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, addr := range []string{"bad", "127.0.0.1:0?level", "tcp://:1?level=12"} {
		if _, err := tcpAddress(addr); err == nil {
			t.Errorf("accepted %q", addr)
		}
	}
}

package ddio

import "testing"

func TestWindowsAutoBackend(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    Handler
	}{
		{"OnData", Handler{OnData: func(Conn, []byte) {}}},
		{"OnRead", Handler{OnRead: func(Conn) {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t, EngineConfig{Reactors: 1, Handler: tc.h})
			if got := e.Backend(); got != IOCP {
				t.Fatalf("Auto selected %q, want %q", got, IOCP)
			}
		})
	}
}

// A client may defer the first read until its session is ready. It must
// receive another notification without the peer sending additional bytes.
func TestWindowsDeferredRead(t *testing.T) {
	first := true
	got := make(chan byte, 1)
	e := testEngine(t, EngineConfig{
		MultiAddr: []string{"127.0.0.1:0"}, Reactors: 1,
		Handler: Handler{OnRead: func(c Conn) {
			if first {
				first = false
				return
			}
			var b [1]byte
			if n, err := c.Read(b[:]); n != 1 || err != nil {
				t.Errorf("deferred read: n=%d err=%v", n, err)
			}
			c.Close()
			got <- b[0]
		}},
	})
	if _, err := connect(t, e).Write([]byte{'!'}); err != nil {
		t.Fatal(err)
	}
	if b := receive(t, got); b != '!' {
		t.Fatalf("read %q, want '!'", b)
	}
}

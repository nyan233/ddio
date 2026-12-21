package ddio

import (
	"errors"
	"syscall"
	"testing"
)

func TestWriteLimit(t *testing.T) {
	p := newGlobalPool(1, spanSize)
	defer p.close()
	r := &reactor{e: &Engine{cfg: EngineConfig{MaxWriteBufferSize: 300}, pool: p}, pool: &p.locals[0]}
	r.send = func(int, [][]byte) (int, error) { return -1, syscall.EAGAIN }
	c := &TCPConn{r: r, dirty: true}
	if n, err := c.Write(make([]byte, 100)); n != 100 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := c.Write(make([]byte, 200)); n != 0 || !errors.Is(err, ErrWriteBufferFull) {
		t.Fatal(n, err)
	}
	if _, err := c.Write(nil); !errors.Is(err, ErrConnClosed) {
		t.Fatal(err)
	}
	c.discard()
}

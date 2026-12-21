//go:build littlerpc_onread

package ddiorpc

import (
	"strings"
	"testing"

	"github.com/nyan233/littlerpc/core/common/msgparser"
)

func TestRPCOnRead(t *testing.T) {
	const msg = "payload"
	n, err := msgparser.DefaultReader(strings.NewReader(msg))(make([]byte, len(msg)))
	if n != len(msg) || err != nil {
		t.Fatalf("DefaultReader counted %d/%d bytes (%v). Apply reader.patch in LittleRPC first", n, len(msg), err)
	}
	c := rpcPair(t, Network, Network, true)
	for _, value := range []string{"hello", strings.Repeat("a", 1024)} {
		if err := echo(c, value); err != nil {
			t.Fatal(err)
		}
	}
}

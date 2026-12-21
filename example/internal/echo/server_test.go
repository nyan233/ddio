package echo

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/nyan233/ddio"
)

func TestFragmentedAndPipelinedRequest(t *testing.T) {
	e, err := ddio.NewEngine(ddio.EngineConfig{Reactors: 1, ReadBufferSize: 11, MultiAddr: []string{"127.0.0.1:0"}, Handler: ddio.Handler{OnData: handle}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	conn, err := net.DialTimeout("tcp", e.Addrs()[0].String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	const req = "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"
	io.WriteString(conn, req+req)
	r := bufio.NewReader(conn)
	for i := 0; i < 2; i++ {
		resp, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(b) != "Hello World!" {
			t.Fatal(string(b), err)
		}
	}
}

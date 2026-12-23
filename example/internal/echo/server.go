// Package echo demonstrates framing above ddio. It only serves bodyless
// HTTP/1.1 GET requests on persistent connections.
package echo

import (
	"log"
	"os"
	"os/signal"

	"github.com/nyan233/ddio"
	dhttp "github.com/nyan233/ddio/http"
)

var response = []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nHello World!")

func handle(c ddio.Conn, data []byte) {
	// Keep a parser on the socket only across a fragmented request.
	var local dhttp.Parser
	p, _ := c.Session().(*dhttp.Parser)
	if p == nil {
		p = &local
	}
	for {
		n, event, err := p.Next(data)
		if err != nil {
			c.Close()
			return
		}
		data = data[n:]
		switch event {
		case dhttp.NeedMore:
			if p == &local {
				saved := local
				c.SetSession(&saved)
			}
			return
		case dhttp.Headers:
			h := &p.Header
			if string(h.Method) != "GET" || h.ContentLength > 0 || h.Chunked {
				c.Close()
				return
			}
		case dhttp.MessageEnd:
			if _, err := c.Write(response); err != nil {
				return
			}
			if len(data) == 0 {
				if p != &local {
					c.SetSession(nil)
				}
				return
			}
		}
	}
}

func Run() {
	e, err := ddio.NewEngine(ddio.EngineConfig{
		MultiAddr: []string{"127.0.0.1:8080"},
		Handler:   ddio.Handler{OnData: handle},
		OnError:   func(err error) { log.Print(err) },
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("http://%s (%s)", e.Addrs()[0], e.Backend())
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	go func() { <-stop; e.Stop() }()
	if err = e.Wait(); err != nil {
		log.Fatal(err)
	}
}

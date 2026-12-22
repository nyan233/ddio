// Package echo demonstrates framing above ddio. It only serves bodyless
// HTTP/1.1 GET requests on persistent connections.
package echo

import (
	"bufio"
	"bytes"
	"log"
	"net/http"
	"os"
	"os/signal"

	"github.com/nyan233/ddio"
)

var response = []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nHello World!")

func handle(c ddio.Conn, p []byte) {
	// Save only an unfinished header. OnData's argument is borrowed.
	if prev, _ := c.Session().([]byte); len(prev) != 0 {
		p = append(prev, p...)
		c.SetSession([]byte(nil))
	}
	for len(p) > 0 {
		end := bytes.Index(p, []byte("\r\n\r\n"))
		if end < 0 && len(p) < 16<<10 {
			c.SetSession(append([]byte(nil), p...))
			return
		}
		if end < 0 || end+4 > 16<<10 {
			c.Close()
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(p[:end+4])))
		if err != nil || req.Method != "GET" || req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
			c.Close()
			return
		}
		if _, err = c.Write(response); err != nil {
			return
		}
		p = p[end+4:]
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

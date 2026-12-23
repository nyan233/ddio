// Command http-proxy proxies a plain HTTP/1.1 listener to one upstream.
package main

import (
	"flag"
	"log"
	"os"
	"os/signal"

	"github.com/nyan233/ddio"
	dhttp "github.com/nyan233/ddio/http"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8081", "downstream TCP address or unix://path")
	upstream := flag.String("upstream", "127.0.0.1:8080", "upstream TCP address or unix://path")
	reactors := flag.Int("reactors", 0, "reactor count (0 uses GOMAXPROCS)")
	flag.Parse()
	srv, err := dhttp.NewServer(dhttp.ServerConfig{
		Engine: ddio.EngineConfig{
			MultiAddr: []string{*listen}, Reactors: *reactors,
			OnError: func(err error) { log.Print(err) },
		},
		Proxy: &dhttp.ReverseProxy{Target: *upstream},
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("HTTP/1.1 %s -> %s", srv.Addrs()[0], *upstream)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	go func() { <-stop; srv.Stop() }()
	if err := srv.Wait(); err != nil {
		log.Fatal(err)
	}
	log.Printf("%+v", srv.Stats())
}

package main

import (
	"log"
	"net/http"
	_ "net/http/pprof"

	"github.com/nyan233/ddio/example/internal/echo"
)

func main() {
	go func() { log.Print(http.ListenAndServe("127.0.0.1:9090", nil)) }()
	echo.Run()
}

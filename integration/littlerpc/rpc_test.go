package ddiorpc

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/nyan233/littlerpc/core/client"
	rpcctx "github.com/nyan233/littlerpc/core/common/context"
	"github.com/nyan233/littlerpc/core/middle/ns"
	"github.com/nyan233/littlerpc/core/server"
)

type EchoService struct{}

func (*EchoService) Echo(_ *rpcctx.Context, value string) (string, error) { return value, nil }

func rpcPair(t testing.TB, snet, cnet string, onRead bool) *client.Client {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	serverOpts := []server.Option{server.WithAddressServer(addr), server.WithNetwork(snet)}
	clientOpts := []client.Option{client.WithNetWork(cnet), client.WithNsStorage(ns.NewFixedStorage([]string{addr})), client.WithNsSchemeHash()}
	if onRead {
		serverOpts = append(serverOpts, server.WithMessageParserOnRead())
		clientOpts = append(clientOpts, client.WithMessageParserOnRead())
	}
	srv := server.New(serverOpts...)
	if err := srv.RegisterClass("EchoService", new(EchoService), nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Service() }()
	limit := time.Now().Add(4 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatal(err)
		default:
		}
		probe, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			probe.Close()
			break
		}
		if time.Now().After(limit) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() {
		if err := srv.Stop(); err != nil {
			t.Error(err)
			return
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	c, err := client.New(clientOpts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}
func echo(c *client.Client, req string) error {
	var rsp string
	err := c.Request2("EchoService.Echo", nil, 2, rpcctx.Background(), req, &rsp)
	if err != nil {
		return err
	}
	if rsp != req {
		return fmt.Errorf("got %q for %q", rsp, req)
	}
	return nil
}

func TestRPC(t *testing.T) {
	for _, s := range []string{Network, "nbio_tcp"} {
		for _, cl := range []string{Network, "nbio_tcp"} {
			t.Run(cl+"-to-"+s, func(t *testing.T) {
				c := rpcPair(t, s, cl, false)
				var wg sync.WaitGroup
				for i := 0; i < 4; i++ {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						for j := 0; j < 25; j++ {
							if err := echo(c, fmt.Sprintf("response %d %d", i, j)); err != nil {
								t.Error(err)
								return
							}
						}
					}(i)
				}
				wg.Wait()
			})
		}
	}
}
func BenchmarkRPC(b *testing.B) {
	for _, n := range []string{Network, "nbio_tcp"} {
		b.Run(n, func(b *testing.B) {
			c := rpcPair(b, n, n, false)
			if err := echo(c, "warmup"); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if err := echo(c, "hello"); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

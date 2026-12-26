# ddio/http

基于 [ddio](../Readme.md) 的明文 HTTP/1.1 服务。用 `func(*Ctx)` 处理请求，用 `ReverseProxy` 流式转发，或在自己的读回调里单独使用增量解析器 `Parser`。

[启动服务](#启动-http-服务) · [迁移指南](#迁移指南) · [请求与响应](#请求与响应) · [服务配置](#serverconfig) · [解析器](#单独使用-parser) · [反向代理](#可选的反向代理) · [本地测量](#本地测量)

> [!IMPORTANT]
> `v0.3.0` 修改了 Handler 签名，移除了标准库类型别名和默认的 `ServeMux`。从 `v0.2.x` 升级的项目请先看[迁移指南](#迁移指南)。

## 启动 HTTP 服务

需要 Go 1.19 或更高版本。在已有 Go 模块中执行以下命令。如果在空目录试用，先执行 `go mod init example.com/hello`。

```sh
go get github.com/nyan233/ddio/http@v0.3.0
```

将以下代码保存为 `main.go`，执行 `go run .`。服务监听本机 8080 端口，提供问候和正文回显两个接口。

```go
package main

import (
    "bytes"
    "log"

    dhttp "github.com/nyan233/ddio/http"
)

func handle(c *dhttp.Ctx) {
    path, _, _ := bytes.Cut(c.Target(), []byte("?"))
    switch string(path) {
    case "/hello":
        c.Reply(200, "text/plain; charset=utf-8", []byte("Hello World!"))
    case "/echo":
        if id := c.Header("X-Request-ID"); len(id) > 0 {
            if err := c.AddHeader("X-Request-ID", id); err != nil {
                c.Reply(400, "", nil)
                return
            }
        }
        c.Reply(200, "application/octet-stream", c.Body())
    default:
        c.Reply(404, "", nil)
    }
}

func main() {
    log.Fatal(dhttp.ListenAndServe("127.0.0.1:8080", handle))
}
```

在另一个终端验证响应。第二条命令会同时显示返回的 `X-Request-ID: demo` 和正文 `hello ddio`。

```sh
curl http://127.0.0.1:8080/hello
curl -i -H 'X-Request-ID: demo' --data 'hello ddio' http://127.0.0.1:8080/echo
```

`ListenAndServe` 等待服务停止。使用 `NewServer(ServerConfig{...})` 可以配置多个监听地址、超时和请求大小限制。它启动监听并返回 `*Server`。`Addrs()` 返回实际监听地址，`Stats()` 返回统计快照，`Stop()` 发起停机，`Wait()` 等待引擎退出，`Close()` 同时执行这两步。

## 迁移指南

从 `v0.2.x` 升级时，将 `ListenAndServe` 的第二个参数或 `ServerConfig.Handler` 改为 `func(c *dhttp.Ctx)`。已有的 `net/http` 路由和中间件需要按新签名改写。本地请求没有匹配的处理函数时返回 404。

| 旧版写法 | v0.3.0 |
| --- | --- |
| `r.Method`、`r.RequestURI` | `c.Method()`、`c.Target()` 返回只读字节。目标含原始查询串，按路径分派时先分离 `?` 后的内容 |
| `r.Host`、`r.Header.Get("X-ID")` | `c.Header("Host")`、`c.Header("X-ID")` |
| `io.ReadAll(r.Body)` | 默认收齐正文后调用 Handler，直接读 `c.Body()`。默认上限为 4 MiB |
| `io.Copy(dst, r.Body)` | 需要边收边处理时设置 `StreamBody: true`，使用 `io.Copy(dst, c)` |
| `r.Context()` | `c.Context()` |
| `w.Header().Add(name, value)` | 在发送响应前调用 `c.AddHeader(name, []byte(value))` |
| `w.WriteHeader(code)` 和 `w.Write(body)` | 用 `c.Reply(code, contentType, body)` 一次提交，或用 `c.Stream(code, contentType)` 分段写出 |

## 请求与响应

每个本地 `Handler` 在独立的 goroutine 中执行，可以等待数据库或 RPC。不同连接可以并发处理。同一连接上的请求按顺序执行，前一个响应的写队列排空后才处理下一个请求。空闲连接没有常驻的处理 goroutine。

### 使用 Ctx

- `Method()`、`Target()`、`Header(name)`、`VisitHeaders(fn)`、`Body()` 返回或传入的字节只读，借用期到 Handler 返回为止。`Target()` 是含查询串的原始请求目标。`Header` 忽略名称大小写并返回首个匹配值，缺失时返回 nil。重复字段按线上的顺序遍历。`RemoteAddr()` 返回对端地址。
- 仅在当前回调中使用 `*Ctx` 和响应 writer，不要交给其他 goroutine。异步保留数据时先复制，例如 `append([]byte(nil), c.Body()...)`。`Context()` 按需创建，回调返回或引擎发现连接关闭时取消，可传给下游操作。
- `AddHeader(name, value)` 追加并复制一个响应字段，可重复调用。连接、分帧和 Content-Type 由框架管理。无效字段或状态返回 `ErrInvalidResponse`。一次请求只能提交一个最终响应，提交后再添加字段或重复提交返回 `ErrResponseSent`。
- `Reply(status, contentType, body)` 自动计算 Content-Length 并立即提交，传空字符串可省略 Content-Type。函数返回后即可复用传入的响应数据。HEAD 只发首部，204、205、304 不能附带正文。发送成功表示 ddio 接受了响应，可能仍有排队数据。
- `Stream(status, contentType)` 立即提交响应首部，返回 `io.Writer`。每次非空写入提交一个 HTTP chunk，回调正常返回时自动结束。HEAD 抑制正文。写入失败应停止发送，慢接收端仍受引擎写队列上限约束。
- 回调未提交响应或提交前 panic 时返回 500 并关闭连接。已提交响应后出错不会再写第二条状态行。提前结束且请求正文尚未收齐时关闭连接。

### 流式上传与响应

默认收齐正文后调用 Handler。此时可以用 `c.Body()` 访问完整正文，也可以用 `c.Read` 顺序读取，读取进度不影响 `Body()` 返回的视图。

需要边上传边处理时，给 `NewServer` 设置 `StreamBody: true`。服务在读完首部后调用 Handler，`c.Body()` 返回 nil，`c.Read` 等待下一段已解码正文。每条连接最多暂存一轮读取的正文。流式响应可以独立使用。

下面的示例将上传内容逐段写回，限制每次上传最多 32 MiB。

```go
package main

import (
    "io"
    "log"

    "github.com/nyan233/ddio"
    dhttp "github.com/nyan233/ddio/http"
)

func streamEcho(c *dhttp.Ctx) {
    w, err := c.Stream(200, "application/octet-stream")
    if err != nil {
        return
    }
    if _, err := io.Copy(w, c); err != nil {
        log.Print(err)
    }
}

func main() {
    srv, err := dhttp.NewServer(dhttp.ServerConfig{
        Engine:       ddio.EngineConfig{MultiAddr: []string{"127.0.0.1:8082"}},
        Handler:      streamEcho,
        StreamBody:   true,
        MaxBodyBytes: 32 << 20,
    })
    if err != nil {
        log.Fatal(err)
    }
    if err := srv.Wait(); err != nil {
        log.Fatal(err)
    }
}
```

用 `curl --data-binary @main.go http://127.0.0.1:8082/` 验证回显。响应首部一旦提交就不能更改状态码。若分块上传在发送响应后才超过上限，连接会中止。

## ServerConfig

| 字段 | 作用 |
| --- | --- |
| `Engine` | `ddio.EngineConfig` 提供监听地址、Reactor 和写缓冲限制。HTTP 层使用 `OnRead` 和连接的 `Session`，`Engine.Handler` 与 `Engine.HandlerWorkers` 保持零值 |
| `Handler` | 本地请求回调。未设置且没有匹配代理时返回 404 |
| `StreamBody` | 允许在收齐正文前执行本地回调，默认关闭 |
| `MaxBodyBytes` | 本地请求解码后的正文上限。零值在缓冲模式下为 4 MiB，流式上传模式下不设上限。负值无效。超限时未提交响应则返回 413，否则中止连接。代理转发不使用此上限 |
| `MaxHeaderBytes` | 首部和尾部分别限长，默认 16 KiB。单行 chunk 大小及扩展另限 4 KiB |
| `RequestTimeout` | 从首次处理请求到响应写队列排空的总时限，默认 2 分钟 |
| `IdleTimeout` | 空闲超时，默认关闭 |
| `Proxy` | 可选的反向代理，默认关闭 |

支持 HTTP/1.1 的 origin-form 请求、`OPTIONS *`、HEAD 和 `100 Continue`。拒绝重复或冲突的长度字段以及不支持的传输编码。暂不支持 TLS、HTTP/2、HTTP/3、CONNECT、Upgrade、WebSocket、连接劫持或通过本地 Handler 读写 Trailer。

## 单独使用 Parser

`Parser` 零值解析请求。响应方向另建一个解析器，在请求方法已知时调用 `p.ResetResponse(isHEAD)`。每条连接、每个方向各自维护状态，避免并发操作同一个解析器。

```go
func feed(p *dhttp.Parser, b []byte) error {
    for {
        used, event, err := p.Next(b)
        if err != nil {
            return err
        }
        b = b[used:]
        switch event {
        case dhttp.NeedMore:
            return nil
        case dhttp.Headers:
            // 读取 p.Header.Method、Target、Host、Status 或 Get("...")。
        case dhttp.Body:
            // 同步消费 p.Data。它不含 chunk 的长度行和分隔符。
        case dhttp.Trailer:
            // p.Data 是一个不含行尾 CRLF 的尾部字段。
        case dhttp.MessageEnd:
            // 上一条消息结束，继续解析同一个 b 中的后续消息。
        }
    }
}
```

即使输入耗尽也继续调用 `Next`，直到收到 `NeedMore`。消息结束事件可能消耗 0 字节。`Header` 和 `Data` 的借用期截至下次调用或原输入失效，取更早者。异步使用前需要复制。发生错误应停止解析。遇到 EOF 时调用 `p.EOF()` 检查截断，随后用 `Next(nil)` 取出按 EOF 结束的响应事件。

`Remaining` 只对定长 Body 返回正数。直接转发时最多读取这么多字节，按实际成功转发的字节数调用 `AdvanceBody`。可参考[代理的实现](relay.go)和[独立解析的 OnData 示例](../example/internal/echo/server.go)。

## 可选的反向代理

只转发到一个地址时设置 `Proxy: &dhttp.ReverseProxy{Target: "127.0.0.1:9000"}`。上游支持 TCP 地址和 `unix://` 路径。也可以在同一个端口上混用本地处理和转发。

```go
package main

import (
    "log"

    "github.com/nyan233/ddio"
    dhttp "github.com/nyan233/ddio/http"
)

func main() {
    srv, err := dhttp.NewServer(dhttp.ServerConfig{
        Engine: ddio.EngineConfig{
            MultiAddr: []string{"127.0.0.1:8081"},
            Reactors: 4,
        },
        Handler: func(c *dhttp.Ctx) {
            if string(c.Target()) == "/health" {
                c.Reply(200, "text/plain", []byte("ok"))
                return
            }
            c.Reply(404, "", nil)
        },
        Proxy: &dhttp.ReverseProxy{
            Route: func(h *dhttp.Header) string {
                if string(h.Host) == "api.example.com" {
                    return "127.0.0.1:9000"
                }
                return ""
            },
        },
    })
    if err != nil {
        log.Fatal(err)
    }
    if err := srv.Wait(); err != nil {
        log.Fatal(err)
    }
}
```

`Route` 优先于 `Target`。返回空字符串时请求交给本地 `Handler`，未设置处理函数时返回 404。路由函数同步执行，应快速返回、支持并发，并只从受信任的地址表中选目标。转发路径直接使用解析器和 ddio 连接，无需创建标准库请求对象或为每条请求启动处理 goroutine。

| ReverseProxy 字段 | 默认值 | 含义 |
| --- | ---: | --- |
| `HighWaterBytes` | 64 KiB | 每次写入后检查的暂停阈值 |
| `MaxIdleConns` | 128 | 所有目标地址共享的空闲连接总数，负数禁用复用 |
| `DialTimeout` | 5 s | 上游建连时限 |
| `IdleConnTimeout` | 30 s | 上游回到空闲池后的存活时间 |

### 转发路径

- **空闲连接** 默认等到首次读取才创建 HTTP 会话。解析器按请求借用，响应写完后归还。空闲连接不占用专属上游连接、读缓冲或 goroutine。
- **定长 Body** 与首部一起读到的那一段通过 `SendMsg` 聚合发送。后续从源连接的 `OnRead` 调用 `dst.CopyFrom`，用 `io.LimitedReader` 限制到剩余长度，单次最多 64 KiB。Linux 有可用管道且目标无积压时可以走 `splice`。其他情况使用 ddio 的缓冲路径。`CopyBytes` 包含这两种路径。
- **Chunked Body** 逐段解析，收到部分 chunk 就能转发。同一轮读取中的小块会合并并重新编码。代理丢弃 chunk 扩展、Trailer 声明及尾部字段。需要这些字段的应用可以单独用 `Parser`。
- **慢接收端** 上传和下载分别检查写队列。一次写完后如果积压达到高水位，暂停对应源连接的读事件，等目标写队列清空再恢复。高水位可能被本次写入越过，应为一轮转发及首部留足空间。ddio 的 `MaxWriteBufferSize` 仍是硬上限。
- **连接复用** 一个下游同一时间只转发一条请求。同次读取中多出来的流水线数据只保留一个读缓冲内的后缀，等前一条响应写完再处理。上游按目标地址共享空闲池。上游提前结束请求、响应由 EOF 定界或出现协议错误时，连接不再复用。

代理移除逐跳字段和 `Connection` 点名的字段，保留其他端到端字段。上游在最终响应开始前失败时返回 502，最终响应已经开始时只能结束连接。当前没有自动重试、活动上游连接限额或转发头信任策略。`Stats()` 的连接数统计上下游两侧，`Dials` 统计新建上游连接的尝试次数，`Reused` 统计复用次数。

## 运行仓库示例

在 [ddio 仓库](../Readme.md)根目录执行以下命令。先停止占用 8080 和 8081 端口的示例。第一个终端启动[上游服务](../example/http-echo/)，它直接在 `OnData` 中使用 [Parser](../example/internal/echo/server.go)，只接受不带正文的 GET 请求。

```sh
go run ./example/http-echo
```

第二个终端启动[反向代理](../example/http-proxy/)。

```sh
go run ./example/http-proxy -listen 127.0.0.1:8081 -upstream 127.0.0.1:8080
```

在第三个终端分别访问上游和代理，两次都应收到 `Hello World!`。

```sh
curl http://127.0.0.1:8080/
curl http://127.0.0.1:8081/
```

需要采集性能数据时，可用 [`go run ./example/http-echo-pprof`](../example/http-echo-pprof/) 替换第一个命令。性能分析端点位于 `http://127.0.0.1:9090/debug/pprof/`。

## 本地测量

在仓库根目录运行以下基准。

```sh
go test ./http -run '^$' -bench 'Benchmark(Handler|Reply)' -benchmem -benchtime=1s -count=3 -cpu=4
go test ./http -run '^$' -bench 'Benchmark(Parser|ReverseProxy)' -benchmem -benchtime=1s -count=3
```

`BenchmarkHandler` 在同一进程内用长连接对比 ddio/http 与标准库。每个客户端依次发送定长 POST，校验 256 B 和 8 KiB 的回显内容，客户端也计入 CPU 和分配。要比较服务端自身的分配与吞吐，应分进程、分 CPU 压测。`BenchmarkReply` 只测构造并提交响应，不含网络 I/O。

[Linux 本地容量短测](../example/capacity/README.md#http-服务短测) 单独启动 HTTP 服务进程。100 万下游保持连接，每轮 5,000 条各请求一次，响应为 64 B。该负载用于检查内存和连接复用。

<details>
<summary>历史数据 · 接口调整前的反向代理和解析器基准</summary>

2026-12-23，Go 1.25.0，三轮中位数。HTTP 服务使用两个 Reactor。负载端、代理、标准库 HTTP 上游同进程，使用 TCP 回环和持久连接。并发客户端数等于 GOMAXPROCS，每条连接同一时间发一条 GET。响应吞吐只算 Body，基准中的内存分配包括测试客户端及上游。

| 环境 | 并发 | 64 B 响应 | 1 MiB 响应 |
| --- | ---: | ---: | ---: |
| macOS arm64，M1 Pro，kqueue | 10 | 50,821 请求/s | 4,916.82 MB/s |
| Linux arm64，本地虚拟机，epoll | 4 | 31,764 请求/s | 7,050.09 MB/s |

在同一台 Mac 上，完整输入的 GET、64 KiB 定长请求、chunked 请求三项解析基准分别为 162.7、160.4、366.2 ns/op，均为 0 allocs/op。解析器直接返回 Body 切片，这个基准没有遍历、传输或复制整份 Body。分片首部需要暂存。

</details>

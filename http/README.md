# ddio/http

基于 ddio 的明文 HTTP/1.1 库。可以直接运行标准库的 `http.Handler`，也可以把 `Parser` 嵌入自己的事件回调。需要代理请求时，按需配置 `ReverseProxy`。

## 启动 HTTP 服务

`Handler`、`HandlerFunc`、`Request`、`ResponseWriter` 与标准库 `net/http` 中的同名类型相同。已有的 `http.ServeMux` 和中间件可以直接使用。

```go
package main

import (
    "io"
    "log"
    "net/http"

    dhttp "github.com/nyan233/ddio/http"
)

func main() {
    mux := http.NewServeMux()
    mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
        io.WriteString(w, "Hello World!")
    })
    mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
        io.Copy(w, r.Body)
    })
    log.Fatal(dhttp.ListenAndServe("127.0.0.1:8080", mux))
}
```

```sh
curl http://127.0.0.1:8080/hello
curl --data 'hello ddio' http://127.0.0.1:8080/echo
```

`ListenAndServe` 阻塞到服务停止。需要指定多个地址、选择事件后端或控制生命周期时，调用 `NewServer(ServerConfig{...})`。它启动监听并返回 `*Server`。`Addrs()` 返回实际监听地址，`Stats()` 返回统计快照，`Stop()` 发起停机，`Wait()` 等待引擎退出，`Close()` 同时执行这两步。

| ServerConfig 字段 | 作用 |
| --- | --- |
| `Engine` | `ddio.EngineConfig` 提供监听地址、Reactor 和写缓冲限制。HTTP 层使用 `OnRead` 和连接的 `Session`，`Engine.Handler` 与 `Engine.HandlerWorkers` 保持零值 |
| `Handler` | 处理本地请求。没有配置代理时，空值使用 `http.DefaultServeMux` |
| `MaxHeaderBytes` | 首部和尾部分别限长，默认 16 KiB。单行 chunk 大小及扩展另限 4 KiB |
| `RequestTimeout` | 首次处理请求到响应写队列排空的总时限，默认 2 分钟。大文件传输可调大 |
| `IdleTimeout` | 空闲超时，默认关闭 |
| `Proxy` | 可选的反向代理，默认关闭 |

本地请求在首部解析完成后启动一个处理请求的 goroutine。`r.Body.Read` 可以等到下一段数据到达，Reactor 继续处理其他连接。每个活跃请求最多暂存一轮读取的 Body，消费后恢复读取。响应按次提交到 ddio 写队列，支持 `http.Flusher`。没有指定长度的普通响应使用 chunked 编码。处理函数应在返回前完成读写，并在取消时检查 `r.Context()`。空闲连接没有常驻的处理 goroutine。

本版支持 HTTP/1.1 的 origin-form 请求、`OPTIONS *`、HEAD 和 `100 Continue`，拒绝重复或冲突的长度字段以及不支持的传输编码。暂不支持 TLS、HTTP/2、HTTP/3、CONNECT、Upgrade、WebSocket、`http.Hijacker` 或通过本地 Handler 读写 Trailer。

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
    "io"
    "log"
    "net/http"

    "github.com/nyan233/ddio"
    dhttp "github.com/nyan233/ddio/http"
)

func main() {
    mux := http.NewServeMux()
    mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
        io.WriteString(w, "ok")
    })
    srv, err := dhttp.NewServer(dhttp.ServerConfig{
        Engine: ddio.EngineConfig{
            MultiAddr: []string{"127.0.0.1:8081"},
            Reactors: 4,
        },
        Handler: mux,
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

在两个终端中分别运行 `go run ./example/http-echo` 和 `go run ./example/http-proxy`，然后访问 `http://127.0.0.1:8081/`。示例上游仅接受 GET。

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

## 本地测量

```sh
go test ./http -run '^$' -bench 'Benchmark(Parser|ReverseProxy)' -benchmem -benchtime=1s -count=3
```

2026-12-23，Go 1.25.0，三轮中位数。以下数据来自接口调整前的反向代理测试。HTTP 服务使用两个 Reactor。负载端、代理、标准库 HTTP 上游同进程，使用 TCP 回环和持久连接。并发客户端数等于 GOMAXPROCS，每条连接同一时间发一条 GET。响应吞吐只算 Body，基准中的内存分配包括测试客户端及上游。

| 环境 | 并发 | 64 B 响应 | 1 MiB 响应 |
| --- | ---: | ---: | ---: |
| macOS arm64，M1 Pro，kqueue | 10 | 50,821 请求/s | 4,916.82 MB/s |
| Linux arm64，本地虚拟机，epoll | 4 | 31,764 请求/s | 7,050.09 MB/s |

在同一台 Mac 上，完整输入的 GET、64 KiB 定长请求、chunked 请求三项解析基准分别为 162.7、160.4、366.2 ns/op，均为 0 allocs/op。解析器直接返回 Body 切片，这个基准没有遍历、传输或复制整份 Body。分片首部需要暂存。

[Linux 本地容量短测](../example/capacity/README.md#http-服务短测) 单独启动 HTTP 服务进程。100 万下游保持连接，每轮 5,000 条各请求一次，响应为 64 B。该负载用于检查内存和连接复用，和上表的吞吐基准分开运行。

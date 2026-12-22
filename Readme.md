# ddio

ddio 是一个支持 TCP、UDP 和 Unix 域流式套接字的 Go 事件库。应用可以在可读时使用自己的 Reader，也可以直接接收字节切片。连接固定归属一个 Reactor，业务 goroutine 可以在读回调结束后继续写响应。

本分支是重构预览版，连接与事件接口有不兼容变更。详细约定见[重构设计与验收标准](docs/refactor.md)，实测范围和待验证项见[预览版记录](docs/preview.md)。

## 快速试用

```sh
go run ./example/http-echo
```

另开终端执行 `curl http://127.0.0.1:8080/`，应收到 `Hello World!`。示例只处理无请求体的 HTTP GET。带 pprof 的版本通过 `go run ./example/http-echo-pprof` 启动，诊断端口绑定在 `127.0.0.1:9090`。

## 最小 TCP 回显

```go
package main

import (
    "log"

    "github.com/nyan233/ddio"
)

func main() {
    engine, err := ddio.NewEngine(ddio.EngineConfig{
        MultiAddr: []string{"127.0.0.1:9000"},
        Handler: ddio.Handler{
            OnData: func(c ddio.Conn, p []byte) {
                if _, err := c.Write(p); err != nil {
                    log.Print(err)
                }
            },
        },
    })
    if err != nil {
        log.Fatal(err)
    }
    log.Printf("listening on %v with %s", engine.Addrs(), engine.Backend())
    if err := engine.Wait(); err != nil {
        log.Fatal(err)
    }
}
```

- `NewEngine` 直接启动监听。省略 `MultiAddr` 可创建纯客户端。同一个 Engine 也可同时监听和拨号。
- 回调和拨号返回的 `ddio.Conn` 有三种具体类型，分别为 `*ddio.TCPConn`、`*ddio.UnixSocketConn` 和 `*ddio.UDPConn`。旧代码若将 Unix 连接断言为 `*ddio.TCPConn`，请改用 `*ddio.UnixSocketConn`。通用读写可直接使用 `ddio.Conn`。
- Unix 上，接入和拨号直接把原生非阻塞套接字交给 Reactor，无需复制描述符。仅 `Attach` 接管外部 `*net.TCPConn` 时需要复制描述符并关闭原连接对象，调用后请使用返回的 `Conn`。
- Windows 上 `OnRead` 和 `OnData` 默认都使用 IOCP。可通过 `EngineConfig{Backend: ddio.Poll}` 显式选择 WSAPoll。自动选择时，若系统不支持 IOCP，会回退到 WSAPoll。
- Unix 上接入和拨出的 TCP 连接默认开启保活，在系统支持时设置 15 秒空闲时间、15 秒探测间隔和 9 次探测。设置 `EngineConfig.DisableKeepAlive` 可关闭这些连接的 TCP 保活，适用于业务已有心跳或需要测量纯空闲连接的场景。`Attach` 保留原连接设置。Windows 原生套接字默认关闭保活。
- `OnRead` 优先。回调中自行调用非阻塞 `Read`，暂时无数据会返回 `EAGAIN`。仅配置 `OnData` 时，同一 Reactor 复用一块缓冲，跨回调保留数据必须复制。TCP 和 Unix 流由应用负责分帧。
- 流式连接的 `Write` 可并发调用。成功返回后可立即复用输入，未发送的后缀由库持有。达到积压上限会关闭该连接并返回 `ErrWriteBufferFull`。关闭会丢弃待发数据。
- 同一条连接的回调串行执行。耗时业务移交给工作线程。回调内可调用 `Conn.Close` 或 `Engine.Stop`，在循环外使用 `Engine.Wait` 或 `Engine.Close` 等待退出。
- 每条连接的 Session 固定为首次非空写入的具体类型，含拨号时传入的初值。可以在 `OnOpen` 存入 Parser 指针，后续直接读取或替换同类型指针。换类型会触发 `panic`。`SetSession(nil)` 将会话重置为该类型的零值，指针类型请在类型断言后判断是否为 `nil`。
- 通过 `Engine.Stats()` 查看连接数、排队字节、直写次数、映射容量等。使用 `Engine.Trim()` 回收整组空闲页。

## UDP 监听和拨号

`MultiAddr`、`Dial`、`DialWithSession`、`DialAsync` 和 `DialAsyncWithSession` 都接受 `udp://`、`udp4://`、`udp6://`，例如 `udp://:9000`、`udp4://127.0.0.1:9000` 和 `udp6://[::1]:9000`。可以和 TCP、Unix 地址混用。省略协议时仍按 TCP 解析 `host:port`。

下面用同一个 Engine 监听并拨号。通过 Session 区分拨号端和监听端。

```go
reply := make(chan string, 1)
engine, err := ddio.NewEngine(ddio.EngineConfig{
    MultiAddr: []string{"udp4://127.0.0.1:0"},
    Handler: ddio.Handler{OnData: func(c ddio.Conn, p []byte) {
        if c.Session() == "client" {
            reply <- string(p)
            return
        }
        if _, err := c.Write(p); err != nil {
            log.Printf("reply to %v failed, %v", c.RemoteAddr(), err)
        }
    }},
})
if err != nil {
    log.Fatal(err)
}
defer engine.Close()

ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
c, err := engine.DialWithSession(ctx, "udp4://"+engine.Addrs()[0].String(), "client")
if err != nil {
    log.Fatal(err)
}
if _, err := c.SendMsg([]byte("hello "), []byte("udp")); err != nil {
    log.Fatal(err)
}
select {
case msg := <-reply:
    log.Print(msg) // hello udp
case <-ctx.Done():
    log.Print(ctx.Err())
}
```

- 每个监听地址对应一个 `*ddio.UDPConn`，固定归属一个 Reactor。`OnOpen`、`OnClose` 和 `Stats().Connections` 按 socket 计算。所有发送方共用 ID、Session 和 deadline，**调用 `Close` 会关闭整个监听 socket**。
- `OnData` 每次收到一条完整报文，包括空报文。首次收包时 Reactor 将共享缓冲区容量扩展到至少 64 KiB。回调中的 `RemoteAddr()`、`Write` 和 `SendMsg` 指向这条报文的发送方，可保留 `c` 异步回复。跨回调使用 `p` 仍需复制。
- Linux 和 macOS 的 `OnData` 分别使用非阻塞 `recvmmsg` 和 `recvmsg_x`。每次就绪只读一批已有报文，逐包回调，不等待凑满。每批从 2 包起，满批后逐步翻倍，最多 32 包。每个处理 UDP 的 Reactor 复用这组缓冲区，按每包 64 KiB 计算最多 2 MiB。其他平台保持单包接收。
- macOS 的 [`recvmsg_x` 是 Apple 私有接口](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/socket_private.h#L712-L741)。首次收包时尝试批量读取，系统返回不支持或权限不足时，当前 Reactor 回退到 `recvmsg`。如需完全禁用该接口，构建时加 `-tags ddio_no_recvmsg_x`。iOS 始终使用单包接收。
- `OnRead` 由应用逐包读取，ddio 不会预先取包。可用 `pc := c.(net.PacketConn)`，通过 `n, from, err := pc.ReadFrom(buf)` 获取来源，再用 `pc.WriteTo(buf[:n], from)` 回复。缓冲区过小时返回已读前缀和 `io.ErrShortBuffer`，报文剩余部分会被丢弃。监听 socket 在 `OnOpen` 和 `OnRead` 中没有默认对端，直接 `Write` 会返回 `EDESTADDRREQ`。
- UDP 拨号只在本机关联对端，成功时对端可能尚未监听。拨号端使用 `Read`、`Write` 即可收发，调用 `WriteTo` 会返回 `net.ErrWriteToConnected`。
- 每次 `Write`、`WriteTo` 或 `SendMsg` 只发送一条报文。UDP 直接发送，暂时不可写时返回 `EAGAIN`，报文过大时返回 `EMSGSIZE`。这两种情况都不会关闭 socket。UDP 不使用流式写队列，`CopyFrom` 和 `CopyTo` 返回 `EOPNOTSUPP`。

## 流式连接的 CopyFrom、CopyTo 和 SendMsg

以当前连接为参照，`c.CopyFrom(r)` 从 `io.Reader` 读取并发往对端，`c.CopyTo(w)` 把对端发来的数据写给 `io.Writer`。ddio 根据实际类型和后端选择传输方式。

| 用法 | 语义 | 数据路径 |
| --- | --- | --- |
| `c.CopyFrom(file)` | 从普通文件的当前游标发送至文件末尾，游标随已接受的字节数推进 | Linux、macOS、FreeBSD 和 DragonFly BSD 优先使用 `sendfile`。Windows Server 的 IOCP 优先使用 `TransmitFile`。其他情况分块读取发送 |
| `src.CopyTo(dst)` 或 `dst.CopyFrom(src)` | 在 `src` 的 `OnRead` 里转发到另一条 ddio 连接 | Linux 优先用 `splice`。管道忙、目标有积压或平台不支持时，直接读入目标写队列的内存段 |
| `c.CopyFrom(other)` 或 `c.CopyTo(other)` | 与外部 `net.Conn` 转发一轮，最多读取 64 KiB，允许短读 | Linux 上的 `*net.TCPConn` 和流式 `*net.UnixConn` 优先用 `splice`。其他平台及包装连接使用原有的 `Read`、`Write` |
| `c.CopyTo(file)` | 从当前连接接收数据并写入文件 | Linux 优先用 `splice`，其他情况用缓冲区中转 |
| `c.SendMsg(header, body, trailer)` | 一次提交多段 `[]byte`，返回后即可复用输入 | Unix 用 `sendmsg`，Windows 用 `WSASend`，省去应用层拼包。只复制未发完的后缀。未启用 Linux `MSG_ZEROCOPY` |

发送文件区间可以组合 `Seek` 和 `io.LimitReader`，仍能使用文件传输优化。

```go
func sendRange(c ddio.Conn, f *os.File, offset, count int64) (int64, error) {
    if _, err := f.Seek(offset, io.SeekStart); err != nil {
        return 0, err
    }
    return c.CopyFrom(io.LimitReader(f, count))
}
```

- 文件可在 `CopyFrom` 返回后关闭。对端读完前请保持发送区间的内容不变。请勿并发移动同一文件游标。
- 发往 ddio 连接的数据与 `Write` 共用 FIFO 队列。成功表示 ddio 已接收数据。立即 `Close` 会丢弃积压。排队的文件和管道字节都计入 `MaxWriteBufferSize`，默认 16 MiB。大文件请分段并控制在途数据量，达到上限会关闭连接。
- 普通 `Reader` 按 `io.Copy` 语义复制至 EOF 或出错，分多次写入时其他并发写可能穿插。磁盘 I/O 和调用方提供的 `Reader`、`Writer` 都可能阻塞，耗时操作应移出 Reactor。
- 以 ddio 连接为输入时，每次最多读取 64 KiB，允许短读。暂时无数据返回 `EAGAIN`，等下一次 `OnRead` 即可。读到 `io.EOF` 时 ddio 关闭源连接。
- 外部 `net.Conn` 的所有权、关闭和超时设置由调用方管理。外部读写可能等到 deadline，避免在 Reactor 上等待慢连接。TLS、`net.Pipe` 和自定义包装器沿用自身读写逻辑。可用 `c.CopyFrom(io.LimitReader(other, n))` 限制单轮读取量。
- 从连接转发到 ddio 时返回源端已消费的字节数，即使目标写入失败也不能重读。向外部连接或普通 `Writer` 转发时返回实际写入量。短写且未报告错误时返回 `io.ErrShortWrite`。写入失败后，源端已读出的数据无法回退。

下面的回调用于单向转发。源连接只交给一个读取者。

```go
func relay(dst ddio.Conn) func(ddio.Conn) {
    return func(src ddio.Conn) {
        n, err := src.CopyTo(dst)
        if err == nil || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) || errors.Is(err, io.EOF) {
            return
        }
        log.Printf("relay stopped after consuming %d bytes this round, err=%v", n, err)
        src.Close()
    }
}
```

## Unix 域套接字

Unix 系统上可以把 TCP 和 Unix 地址放在同一个 `MultiAddr` 中，共用 Reactor 和回调。两种流式连接各自维护有序写队列，支持彼此间的 `CopyFrom` 和 `CopyTo`。以下示例假设应用已经创建了自己的运行目录。

```go
const endpoint = "unix:///run/myapp/ddio.sock"

server, err := ddio.NewEngine(ddio.EngineConfig{
    MultiAddr: []string{"127.0.0.1:9000", endpoint},
    Handler: ddio.Handler{OnData: func(c ddio.Conn, p []byte) {
        if _, err := c.Write(p); err != nil {
            log.Print(err)
        }
    }},
})
if err != nil {
    log.Fatal(err)
}
defer server.Close()

// client 为已配置读回调的客户端 Engine。
conn, err := client.Dial(ctx, endpoint)
if err != nil {
    log.Fatal(err)
}
defer conn.Close()
```

- 监听和四种拨号方法都接受 `unix:///绝对路径`、裸绝对路径和 `unix://相对路径`。路径按字面值处理。Linux 和 Android 还可用 `unix://@name` 或 `@name` 访问抽象地址，不产生文件。
- `Addrs()`、`LocalAddr()` 和 `RemoteAddr()` 对 Unix 连接返回独立的 `*net.UnixAddr` 快照。可用 `addr.Network() == "unix"` 判断连接类型。
- 文件路径已存在时绑定失败。引擎关闭或启动回滚时会核对文件身份，仅清理自己创建且未被替换的 socket 节点。请使用应用独占的目录。进程异常退出后可能需要自行处理残留节点。
- 当前支持 `SOCK_STREAM`。Windows 后端暂不支持 Unix 域套接字。TCP 保活和 `TCP_NODELAY` 仅对 TCP 生效。

## 客户端拨号

`Dial(ctx, addr)` 和 `DialWithSession(ctx, addr, state)` 会等待建连和 `OnOpen` 返回。在同一 Engine 的回调里请用 `DialAsync` 或 `DialAsyncWithSession`，让 Reactor 继续处理事件。

```go
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
err := engine.DialAsync(ctx, "127.0.0.1:9000", func(c ddio.Conn, err error) {
    defer cancel()
    if err != nil {
        log.Print(err)
        return
    }
    if _, err := c.Write([]byte("hello")); err != nil {
        log.Print(err)
    }
})
if err != nil {
    cancel()
    log.Print(err)
}
```

- 直接返回错误表示请求未提交，不会执行完成回调。提交成功后，完成回调恰好执行一次。失败时收到 `(nil, err)`。回调应尽快返回。
- `DialAsyncWithSession(ctx, addr, state, done)` 在 `OnOpen` 前设置 Session。成功时，所属 Reactor 依次调用 `OnOpen`、`done(c, nil)`，之后才处理首个读事件。建连成功后取消 `ctx` 不会关闭连接。
- TCP 拨号时，Windows 默认由 IOCP 接收 `ConnectEx` 完成通知。Unix 和显式选择的 WSAPoll 使用非阻塞 `connect`，在收到可写或错误事件后检查 `SO_ERROR`。域名解析在 Reactor 外执行。

## 从旧版迁移

- 自行实现 `ddio.Conn` 的适配器和测试替身需要补上 `CopyFrom`、`CopyTo` 和 `SendMsg`。转发时直接传入 ddio 返回的连接，以便选择平台支持的优化路径。
- 默认轮询时将 `EngineConfig.Balance` 留空。`RoundBalanced` 和 `Balanced.Name()` 已移除，自定义均衡器只需实现 `Target(reactors, fd int) int`。
- 旧的 `ddio/container` 包、`MemoryPool`、`NewBufferPool` 和常量 `DEFAULT_BLOCK`、`DEFAULT_POOL_SIZE` 已移除。引擎自行管理写队列，通过 `EngineConfig.PoolSize` 限制容量。应用独立使用的缓冲区需自行管理。

## 测试与接入

```sh
go test ./...
go test -race ./...
go test -run '^$' -bench BenchmarkPoolFIFO -benchmem .
# 逐包发送，每轮发送 1、8 或 32 个 128 字节数据报，等待全部 OnData 回调
go test -run '^$' -bench '^BenchmarkUDPReceivePerPacket$' -benchmem -count=5 .
# macOS 对照组，关闭批量接收
go test -tags ddio_no_recvmsg_x -run '^$' -bench '^BenchmarkUDPReceivePerPacket$' -benchmem -count=5 .
# Linux 发送端启用 UDP_SEGMENT
go test -run '^$' -bench '^BenchmarkUDPReceive$' -benchmem -count=5 .
```

[GitHub Actions](.github/workflows/ci.yml) 在 Linux、macOS 和 Windows 上运行根模块的原生测试和竞态检测，另在 Linux 验证 Go 1.19 兼容性并用 Go 1.25 运行 `go vet`。[TCP C1M 容量测试](example/capacity/README.md) 仅在本地按需运行。

[LittleRPC 适配模块](integration/littlerpc/README.md) 单独管理依赖与测试。使用 `ddio_tcp` 可以分别切换客户端或服务端。

## Thanks
感谢这些项目，本项目的一些想法从这些项目借鉴
- [evio](https://github.com/tidwall/evio)
- [eviop](https://github.com/Allenxuxu/eviop)
- [gnet](https://github.com/panjf2000/gnet)
- [easygo](https://github.com/mailru/easygo)
- [nbio](https://github.com/lesismal/nbio)

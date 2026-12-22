# ddio

[![Go 1.19+](https://img.shields.io/badge/Go-1.19%2B-007D9C?style=flat-square&logo=go&logoColor=white)](go.mod)
[![Go CI](https://img.shields.io/github/actions/workflow/status/nyan233/ddio/ci.yml?branch=feature%2Freactor-v1&style=flat-square&label=Go%20CI)](https://github.com/nyan233/ddio/actions/workflows/ci.yml?query=branch%3Afeature%2Freactor-v1)
[![MIT License](https://img.shields.io/badge/license-MIT-007D9C?style=flat-square)](LICENSE)

**ddio 是一个 Go 网络事件库，支持 TCP、UDP 和 Unix 域流式套接字。** 已有协议解析器时，用 `OnRead` 接收可读通知，让自己的 Reader 决定读多少。想直接处理字节切片时，用 `OnData`。

每条连接固定在一个 Reactor 上，回调按顺序执行。业务 goroutine 可以在回调返回后写响应。流式连接优先直写，只有未发完的部分才进入分段写队列。

[快速开始](#快速开始) · [接入 Go 项目](#接入-go-项目) · [自定义读取](#自定义读取) · [Worker 模式](#worker-模式) · [写入与转发](#写入与积压) · [平台支持](#平台支持) · [容量实测](#容量实测) · [LittleRPC 接入](integration/littlerpc/README.md)

> [!NOTE]
> 本文对应 `feature/reactor-v1` 重构预览版。`v0.1.0` 使用旧接口，升级前请查看[迁移说明](docs/refactor.md#7-旧接口迁移与-littlerpc-接入)。

## 快速开始

使用 Go 1.19 或更高版本，从源码启动 [HTTP 示例](example/http-echo/)。请确保本机 8080 端口空闲。

```sh
git clone --depth 1 --branch feature/reactor-v1 https://github.com/nyan233/ddio.git
cd ddio
go run ./example/http-echo
```

另开一个终端发起请求。

```console
$ curl http://127.0.0.1:8080/
Hello World!
```

示例只处理无请求体的 HTTP GET。[处理代码](example/internal/echo/server.go) 展示了如何保存不完整的请求头，以及如何在一次回调里处理多条请求。

## 接入 Go 项目

在已有 Go 模块中，可以按提交号引入这版 API。在空目录试用时，先执行 `go mod init example.com/echo`。

```sh
go get github.com/nyan233/ddio@992bfeaec9ec
```

将以下代码保存为 `main.go`，执行 `go run .`。同一个 Engine 在本机的 9000 端口分别监听 TCP 和 UDP，两者共用一个回显函数。

```go
package main

import (
	"log"

	"github.com/nyan233/ddio"
)

func echo(c ddio.Conn, p []byte) {
	if _, err := c.Write(p); err != nil {
		log.Print(err)
	}
}

func main() {
	e, err := ddio.NewEngine(ddio.EngineConfig{
		MultiAddr: []string{"127.0.0.1:9000", "udp4://127.0.0.1:9000"},
		Handler:   ddio.Handler{OnData: echo},
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("listening on %v (%s)", e.Addrs(), e.Backend())
	if err := e.Wait(); err != nil {
		log.Fatal(err)
	}
}
```

装有 `nc` 时，在另一个终端运行以下命令，两次都应收到 `ping`。

```sh
printf 'ping\n' | nc -w 1 127.0.0.1 9000
printf 'ping\n' | nc -u -w 1 127.0.0.1 9000
```

- **TCP 和 Unix 流**每次交付一段字节。一次回调可能只包含半条消息，也可能包含多条，应用负责分帧。
- **UDP** 每次交付一个完整数据报，包括空报文。回调里的 `c.Write` 会回复当前发送方。所有发送方共享监听 socket 的 ID、Session 和截止时间，**调用 `c.Close()` 会关闭整个 UDP 监听**。
- **缓冲区**由执行读取的 Reactor 或 Worker 复用。`p` 只在 `OnData` 返回前有效，可以直接传给 `Write`。若要交给其他 goroutine 处理，先用 `append([]byte(nil), p...)` 复制。

## 自定义读取

配置 `OnRead` 后，ddio 将数据留在套接字中，省去每个 Reactor 的 `OnData` 读缓冲。保持 `HandlerWorkers` 为零，同时配置两种回调时只调用 `OnRead`。同一条连接只交给一个读取者。

假设 TCP 协议每帧固定 4 字节。把上例的 `MultiAddr` 改为 `[]string{"127.0.0.1:9000"}`，把 `Handler` 改为 `frameHandler()`，再将下面的函数添加到 `main.go`。

```go
func frameHandler() ddio.Handler {
	type frame struct {
		buf  [4]byte
		used int
	}
	return ddio.Handler{
		OnOpen: func(c ddio.Conn) { c.SetSession(new(frame)) },
		OnRead: func(c ddio.Conn) {
			f := c.Session().(*frame)
			n, _ := c.Read(f.buf[f.used:])
			f.used += n
			if f.used == len(f.buf) {
				echo(c, f.buf[:])
				f.used = 0
			}
		},
	}
}
```

重启示例后，分两次发送一帧。先发 `pi`，解析器会保留这两个字节。再发 `ng`，服务端才回显 `ping`。一次到达多帧时，这个回调每次只读一帧，剩余数据会再次触发通知。

```sh
{ printf 'pi'; sleep 1; printf 'ng'; } | nc -w 2 127.0.0.1 9000
```

- `Read` 是非阻塞的。暂时无数据时返回 `EAGAIN`，可以直接从回调返回。流读到 EOF 或发生不可恢复的错误时，ddio 会关闭连接并将原因交给 `OnClose`。
- `SetSession` 首次存入非空值后，具体类型固定。可替换同类型的解析器指针，改存其他类型会触发 `panic`。`SetSession(nil)` 重置为该类型的零值，指针需在类型断言后判空。`OnClose` 仍能读到会话，回调结束后 `Session()` 返回 `nil`。
- UDP 监听端自读时，通过 `c.(net.PacketConn)` 的 `ReadFrom` 获取发送方，再用 `WriteTo` 回复。缓冲区过小会返回 `io.ErrShortBuffer` 并丢弃该报文的剩余部分。

## Worker 模式

默认 `HandlerWorkers = 0`，`Handler` 的回调都在所属 Reactor 上运行，适合快速分帧、解析协议等短任务。如果 `OnData` 会执行耗时业务，可以用固定数量的 Worker 隔离这些回调。上面的示例提交早于此功能，试用时请使用包含 [handler_worker.go](handler_worker.go) 的源码，将示例中的 `NewEngine` 调用改为以下写法。

```go
e, err := ddio.NewEngine(ddio.EngineConfig{
	MultiAddr:        []string{"127.0.0.1:9000"},
	Handler:          ddio.Handler{OnData: echo},
	HandlerWorkers:   8,
	HandlerQueueSize: 1024,
	EpollOneShot:     true,
})
```

- **执行顺序**。`OnOpen` 和成功拨号的完成回调仍在 Reactor 执行。一个 Engine 的所有 Reactor 共享这些 Worker。每条连接按 `hash(fd) % HandlerWorkers` 固定到一个 Worker，由它读取并串行调用 `OnData` 和 `OnClose`。慢回调会延迟同一 Worker 上的其他连接。UDP 监听端所有发送方共用同一个 Worker。
- **启动检查**。配置了 `OnRead` 时，`HandlerWorkers` 必须为零。`EpollOneShot` 默认关闭，开启时要求使用 Worker 且后端为 `Auto` 或 `Epoll`。`Auto` 选到其他后端时忽略这个优化。
- **队列满时**。每个 Worker 的就绪队列默认容纳 1024 个任务。Reactor 暂停该连接的读通知，等队列有空位再派发，写入和截止时间继续处理。`e.Stats()` 中的 `QueuedHandlers` 统计已入队任务，`ParkedHandlers` 统计等待空位的任务。后者不受 `HandlerQueueSize` 限制，长时间阻塞会积累等待关闭的连接和会话。
- **停止服务**。`Stop` 取消尚未执行的读取。已经进入的回调返回后，同一 Worker 执行 `OnClose`。`Wait` 和 `Close` 会等待 Worker 退出，只能在回调外调用。

## 连接与写入

Engine 默认创建 `runtime.GOMAXPROCS(0)` 个 Reactor，按轮询顺序分配新连接。同一 Reactor 上的连接共用事件循环，`OnOpen` 和 `OnRead` 应尽快返回。

`MultiAddr` 和拨号方法都接受 `host:port`、`tcp://`、`udp://`、`udp4://`、`udp6://` 和 `unix://` 地址。省略协议时，`host:port` 按 TCP 处理。

| 任务 | 用法 |
| --- | --- |
| 主动建连 | 省略 `MultiAddr` 可创建纯客户端。`e.Dial(ctx, addr)` 会等到 `OnOpen` 返回。UDP 拨号只设置默认对端 |
| 在回调中建连 | 用 `e.DialAsync(ctx, addr, done)`。建连成功后依次调用 `OnOpen`、`done`，随后才派发读事件。提交失败时直接返回错误，不调用 `done` |
| 预置会话 | `DialWithSession` 和 `DialAsyncWithSession` 在 `OnOpen` 前设置会话，可用于区分主动拨号和接入的连接 |
| 接管 TCP 连接 | Unix 系统上的 [`e.Attach`](attach_unix.go) 会接管并关闭传入的 `*net.TCPConn`，之后请使用返回的 `ddio.Conn` |
| 设置截止时间 | 读或写的截止时间一旦到期，ddio 会关闭连接。用 `c.SetDeadline(time.Time{})` 取消两者 |
| 停止服务 | 回调内用 `e.Stop()`，回调外用 `e.Wait()` 等待退出。`e.Close()` 会停止并等待 |

### 写入与积压

TCP 和 Unix 流按写入顺序发送。每次 `Write` 最多尝试发送 4 次，旧数据排在新数据前面。写入成功表示 ddio 已接收数据，调用方可以复用输入。立即关闭连接会丢弃尚未发出的数据。

```mermaid
flowchart LR
    W["Write / SendMsg"] --> T["按顺序发送"]
    T -->|全部发出| D["直接返回"]
    T -->|仍有剩余| L{"达到积压上限？"}
    L -->|否| Q["剩余字节入队"] --> R["Reactor 续写"]
    L -->|是| C["关闭连接"]
```

- **单连接积压**由 `MaxWriteBufferSize` 限制，默认 16 MiB。达到上限时返回 `ddio.ErrWriteBufferFull` 并关闭该连接。
- **写队列内存**优先从 Reactor 本地池分配，不够时向全局池申请。每个 Engine 的 `PoolSize` 默认为 256 MiB，限制池中数据区的容量。用 `e.Stats()` 查看排队字节和映射容量，用 `e.Trim()` 回收空闲内存组。
- **UDP** 直接发送，每次写入一条报文。暂时不可写时返回 `EAGAIN`，由应用决定是否重试。报文超过系统允许的大小时可能返回 `EMSGSIZE`。

### 多段发送与流式转发

| 调用 | 适用场景 |
| --- | --- |
| `c.SendMsg(header, body)` | 分开传入包头和正文，按顺序一次提交。UDP 会合成一条报文 |
| `c.CopyFrom(file)` | 从文件当前偏移发送。可用 `io.LimitReader` 限制长度。支持的平台优先使用 `sendfile` 或 Windows Server 的 `TransmitFile` |
| `src.CopyTo(dst)` 或 `dst.CopyFrom(src)` | 在源连接的 `OnRead` 中转发一轮，最多读取 64 KiB。Linux 满足条件时使用 `splice` |
| `c.CopyTo(file)` | 将本轮读到的数据写入文件。Linux 可使用 `splice` |

`CopyFrom` 和 `CopyTo` 只适用于流，支持与外部 `net.Conn` 转发。磁盘和外部连接的 I/O 可能阻塞。发送文件时，排队的文件区间也计入积压，须保持内容稳定直到对端读完。详见[传输路径与回退条件](docs/refactor.md#45-文件区间管道与分散写)。

## 平台支持

| 平台 | 默认事件后端 | UDP 的 `OnData` 接收路径 |
| --- | --- | --- |
| Linux、Android | epoll，水平触发（LT） | `recvmmsg` 批量接收 |
| macOS | kqueue | `recvmsg_x` 批量接收 |
| iOS、FreeBSD、OpenBSD、NetBSD、DragonFly BSD | kqueue | 逐包接收 |
| Windows | IOCP | 逐包接收 |
| 其他已适配的 Unix 系统 | poll | 逐包接收 |

原生后端不可用时，自动模式回退到 poll，Windows 使用 WSAPoll。可将 `EngineConfig.Backend` 设为 `ddio.Poll`，也可用 `e.Backend()` 查看实际后端。各平台的原生测试和交叉编译情况见[验证范围](docs/preview.md#验证范围)。

- **批量收包**每次只取已经到达的数据报，最多 32 条，随后逐包回调。macOS 的 [`recvmsg_x`](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/socket_private.h#L712-L741) 是私有接口，不可用时回退到单包接收。构建时加 `-tags ddio_no_recvmsg_x` 可禁用该接口。
- **Unix 域套接字**支持 `unix:///run/myapp/ddio.sock` 这样的流式地址。请使用应用独占的目录，路径已存在时绑定失败。Linux 和 Android 还支持 `unix://@name` 抽象地址。Windows 后端暂不支持 Unix 域套接字。

## 容量实测

在 [Linux 本机 TCP 测试](docs/preview.md#linux-本机-tcp-c1m)中，**100 万条连接同时在线，每轮 5,000 条活跃，服务端峰值 RSS 为 299.53 MiB**。500 万次回显全部校验通过，期间没有提前断连。

下表是 2026 年 12 月 21 日的预览版记录，早于连接结构拆分。各次测试使用 4 个 Reactor，关闭两端 TCP 保活，每轮 5,000 条连接各发送 64 字节。峰值内存只统计服务端进程，不含客户端和内核套接字。

| 测试环境 | 回调 | 在线连接 | 校验通过的回显 | 峰值内存 |
| --- | --- | ---: | ---: | ---: |
| Linux ARM64 虚拟机 · epoll LT | `OnData` | 1,000,000 | 5,000,000 | 299.53 MiB RSS |
| Windows 11 amd64 · IOCP | `OnData` | 500,000 | 650,000 | 451.69 MiB 工作集 |
| Windows 11 amd64 · IOCP | `OnRead` | 100,000 | 250,000 | 117.50 MiB 工作集 |

Linux 测试全部走直写，未覆盖慢读积压。[Windows 测试](docs/preview.md#windows-iocp-容量测试)受本机提交额度限制，尚未完成百万连接验证。

- **大量长连接**可按[本地 TCP C1M 步骤](example/capacity/README.md)复现固定活跃集和轮换活跃集。GitHub CI 只验证根模块的正确性。
- **高频 RPC** 的评估见 [LittleRPC 互通测试和小包基准](integration/littlerpc/README.md)。适配器在独立 Go 模块中，可分别切换客户端和服务端。启用自读前请查看 [Reader 兼容性说明](integration/littlerpc/README.md#onread-验证)。

## 测试与文档

在仓库根目录运行测试和微基准。UDP 基准每轮逐包发送 1、8 或 32 个 128 字节数据报，等全部回调完成后再发下一轮。

```sh
go test ./...
go test -race ./...
go test -run '^$' -bench '^(BenchmarkPoolFIFO|BenchmarkTCPHandler|BenchmarkUDPReceivePerPacket)$' -benchmem .
```

[接口定义](interface.go) · [配置与默认值](config.go) · [Reactor 设计](docs/refactor.md) · [CI 配置](.github/workflows/ci.yml) · [带 pprof 的示例](example/http-echo-pprof/)

<details>
<summary>从旧版或早期预览版迁移</summary>

- 通过 `ddio.Conn` 处理通用读写。具体类型为 `*ddio.TCPConn`、`*ddio.UnixSocketConn` 和 `*ddio.UDPConn`。Unix 流的类型断言需要相应调整。
- 自定义连接适配器和测试替身需实现 `CopyFrom`、`CopyTo` 和 `SendMsg`。自定义均衡器只需实现 `Target(reactors, fd int) int`，默认轮询时将 `Balance` 留空。
- 旧版 `ddio/container` 和 `MemoryPool` 已移除。引擎管理写队列内存，业务缓冲由应用自行管理。其余接口见[迁移对照表](docs/refactor.md#7-旧接口迁移与-littlerpc-接入)。

</details>

## 致谢与许可

ddio 的设计借鉴了 [evio](https://github.com/tidwall/evio)、[eviop](https://github.com/Allenxuxu/eviop)、[gnet](https://github.com/panjf2000/gnet)、[easygo](https://github.com/mailru/easygo) 和 [nbio](https://github.com/lesismal/nbio)。

采用 [MIT 许可证](LICENSE)。

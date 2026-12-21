# LittleRPC TCP 适配预览

本目录是独立 Go 模块，使用 LittleRPC v0.4.7 和 nbio v1.6.9。核心 ddio 模块不依赖 RPC 框架。当前仅支持明文 TCP。实测工具链是 Go 1.25.0，LittleRPC 的名称服务会导入标准库 `slices`，运行集成测试需 Go 1.21 或以上。

## 接入

在程序中导入 `_ "github.com/nyan233/ddio/integration/littlerpc"`，服务端选择 `server.WithNetwork("ddio_tcp")`，客户端选择 `client.WithNetWork("ddio_tcp")`。可以分别切换两端。不要同时导入另一个注册同名后端的插件。

预览版尚未发布。若在另一个模块中使用，需要在主模块或 Go workspace 中同时指定本地 ddio 与本适配模块的路径。直接在当前目录运行下列测试会自动使用上两级目录的 ddio。

```sh
go test -race -timeout 60s ./...
go test -run '^$' -bench BenchmarkRPC -benchmem -benchtime=1s -count=5 .
```

测试会启动回环 RPC 服务，分别验证客户端和服务端使用 ddio 或 nbio 的四种组合。每组并发执行 4 × 25 次有返回值的请求。额外用例覆盖客户端绑定 Source 前收到首包和断开通知。

服务端以 `OnRead` 优先，否则借用 ddio 的 `OnData` 数据。客户端使用可读事件，在 LittleRPC 调用 `SetSource` 前把早到的数据留在 Socket 中。客户端推送模式通过共享池借出消息缓冲，自读模式直接交给 Reader。自定义客户端需在 `NewConn` 返回后立即设置 Source 或开始写请求，否则到达的读事件会重复触发。

## OnRead 验证

LittleRPC v0.4.7 的 `DefaultReader` 在一次读取多个字节时只把游标增加 1。独立回归用例中，输入 7 个字节只累计了 1 个。默认的 `OnMessage` 测试不受影响。

[reader.patch](reader.patch) 是针对 LittleRPC `b1ee179` 的单行补丁，修改为 `readPtr += readN`。它没有写入其他仓库。此次通过 Go overlay 临时载入修复，在两端启用 `WithMessageParserOnRead()` 后通过了竞态测试。使用修复过的 LittleRPC 工作副本时，可在 Go workspace 指向该副本，再运行自读测试。

```sh
go test -race -tags=littlerpc_onread -run '^TestRPCOnRead$' -timeout 30s .
```

在原始依赖上运行这个可选测试会先报告字节数不匹配，避免进入无法完成的 RPC 请求。补丁采用零行上下文格式，可在对应的 LittleRPC 版本中用 `git apply --unidiff-zero --check` 核对。

## 本机小包对照

Apple M1 Pro，macOS ARM64，Go 1.25.0，GOMAXPROCS 为 10。双端使用同一后端，按默认消息推送流程处理 `hello` 回显。预热后执行 `RunParallel`，每轮 1 秒，5 轮中位数如下。

| 双端后端 | ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: |
| ddio_tcp | 12,630 | 2,493 | 49 |
| nbio_tcp | 12,260 | 2,372 | 50 |

该负载下 ddio 每操作耗时高约 3%。并行基准的 ns/op 是总用时除以完成数，无法推断单请求延迟分位数。尚需独立测试大请求、慢读、持续高并发和 P99、P999，再评估是否切换默认后端。

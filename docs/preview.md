# Reactor 重构预览版

本版从 `331b767` 分支开发，适合评审 API 和跑对照试验。目标负载与完整验收口径见[重构设计](refactor.md)。以下记录来自 Go 1.25.0。核心模块的最低声明版本仍为 Go 1.19，尚未使用该版本的工具链实测。

## 代码入口

| 模块 | 首版行为 |
| --- | --- |
| [Engine](../engine.go) 和 [Reactor](../dispatcher_connection.go) | 默认取 `GOMAXPROCS`，最多 64 个 Reactor，可显式指定。多个地址共享这一组循环，每个地址一个接入循环。兼容旧地址里的 `level` 语法，权重不再影响循环数量 |
| [TCPConn](../conn_tcp.go) 和 [定时器](../timer_heap.go) | 连接具有稳定 ID，地址按值保存。每个设置了截止时间的连接最多占用一个堆节点，任一截止时间到期即关闭。零时间取消 |
| [写入](../write.go) | 最多 4 次预写，旧数据优先，最多 16 个向量。异步发送每轮最多 256 KiB。单连接默认积压上限 16 MiB，达到即关闭。读回调可以在任意一次短读后返回 |
| [内存池](../pool.go) | 默认全局上限 256 MiB，按整组向下取整。4 KiB 块，每组 64 块。每个 Reactor 最多留一组完全空闲的热备。全局池到达上限时可借走其他 Reactor 的空闲组 |
| [配置](../config.go) 和 [统计](../context.go) | `OnData` 每个 Reactor 共享 16 KiB。默认每 30 秒回收完全空闲的组，负间隔停用定时回收。回收计数是成功提交的字节累计值，实际驻留量由操作系统统计 |

Unix 通过匿名映射提供写队列的数据区，Windows 使用 VirtualAlloc。首版只回收完全空闲的组。旧的独立 `NewBufferPool` 保留 Go 堆上的固定容量 API，修正了块重叠和归还问题，发送队列走新的两级池。

旧版的 `NewEngine(listener, config)`、`WriteBytes`、`TakeReadBytes` 和裸 Poller 等接口发生了不兼容变更。迁移时参考 [README](../Readme.md) 和[接入说明](refactor.md#7-旧接口迁移与-littlerpc-接入)。

## 验证范围

- macOS ARM64 运行 kqueue 和 poll。根模块常规测试、竞态测试各三轮，另跑 `go vet ./...`。慢读用例排队后立即重用 8 MiB 输入，并追加后缀，验证字节顺序、写监听切换次数与回收。
- Linux ARM64 在隔离容器内运行 epoll LT 和 poll，根包三轮，HTTP 分片与流水线测试、LittleRPC 互通测试通过。
- Windows amd64 和 386、Linux amd64 和 386、Android arm64、FreeBSD、OpenBSD、NetBSD、DragonFly BSD 和 Solaris amd64 交叉构建通过。iOS arm64 只编译核心库，示例可执行文件需要外部链接。Windows 的完成、取消和关停路径仍需原生运行测试。
- [LittleRPC 模块](../integration/littlerpc/README.md) 在 macOS 上通过四种服务端和客户端排列，以及应用 Reader 临时修复后的自读用例。没有切换 LittleRPC 的默认后端。

## 容量试跑

在 Linux ARM64 容器里以两个独立进程启动服务端和客户端，服务端使用 4 个 Reactor。每条活跃连接每秒错峰回显一次 64 字节，固定活跃集和轮换活跃集各 4 轮。

```sh
go run ./example/capacity -reactors 4 -listen 127.0.0.1:19001,127.0.0.1:19002
```

```sh
go run ./example/capacity -connect 127.0.0.1:19001,127.0.0.1:19002 -connections 20000 -active 5000 -rounds 4 -idle 2s
```

| 指标 | 结果 |
| --- | ---: |
| 总连接数 / 每轮活跃数 | 20,000 / 5,000 |
| 校验成功 / 错误 | 40,000 / 0 |
| 直写成功 / 进入写队列 | 40,000 / 0 |
| 运行期间服务端 goroutine | 10 |
| 服务端空载 RSS | 3,492 KiB |
| 服务端 VmHWM，含连接释放和退出 | 10,816 KiB |
| 每轮客户端往返 P99 范围 | 160–257 µs |

这是短时回环试验，写队列的压力由独立慢读测试覆盖。**C1M、长时间稳态和 1 GB 用户态上限仍待验收**。正式试验需要足够的可用文件描述符、独立压测机和足够多的源地址或目标端口。分配多个客户端进程时，要把连接总数和每秒活跃总数分别分摊到各进程。

## 内存池微基准

Apple M1 Pro，单线程 FIFO，4 KiB 块，预填 87.5%，每个用例 150 ms 自动校准，5 轮取中位数。固定容量池在 1,024 和 8,192 块下分别为 28.63 和 28.85 ns/op，均为 0 allocs/op。该结果只反映独立池的单块借还，不包含 mmap、拷贝和网络。

```sh
go test -run '^$' -bench BenchmarkPoolFIFO -benchmem -benchtime=150ms -count=5 .
```

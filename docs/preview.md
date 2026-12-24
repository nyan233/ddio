# Reactor 重构预览版

本版从 `331b767` 分支开发，适合评审 API 和跑对照试验。目标负载与完整验收口径见[重构设计](refactor.md)。Linux 容量测试使用 Go 1.25.0，Windows 使用 Go 1.22.0。核心模块的最低声明版本为 Go 1.19。

## 代码入口

| 模块 | 首版行为 |
| --- | --- |
| [Engine](../engine.go) 和 [Reactor](../dispatcher_connection.go) | Reactor 数量默认取创建 Engine 时的 `runtime.GOMAXPROCS(0)`，可通过 `EngineConfig.Reactors` 显式指定。多个地址共享这一组循环，每个地址一个接入循环。兼容旧地址里的 `level` 语法，权重不再影响循环数量 |
| [Worker](../handler_worker.go) | 默认本地执行。设置 `HandlerWorkers` 后，同一 socket 的读取、`OnData` 和 `OnClose` 在同一个 Worker 上串行处理。`OnOpen` 留在 Reactor。启用 Worker 时不接受 `OnRead` |
| [客户端拨号](../dial.go) 和 [连接注册](../dispatcher_open.go) | `Dial` 和 `DialAsync` 共享 Reactor 建连流程。IOCP 使用 `ConnectEx`，其他后端通过可写事件和 `SO_ERROR` 判断结果。成功后先执行 `OnOpen` 和拨号完成回调，再派发读事件 |
| [公共连接状态](../conn.go) 和 [定时器](../timer_heap.go) | 三种连接通过同一套逻辑管理各自的 ID、会话、截止时间和关闭流程。每个设置了截止时间的 socket 最多占用一个堆节点，任一截止时间到期即关闭。零时间取消 |
| [流式写入](../write.go) | TCP 和 Unix 流最多 4 次预写，旧数据优先，最多 16 个向量。`MinWriteBufferSize` 控制 `Write` 和 `SendMsg` 申请新段的最小容量，默认 16 KiB。异步发送每轮最多 256 KiB。`MaxWriteBufferSize` 控制单连接积压上限，默认 16 MiB，达到即关闭。读回调可以在任意一次短读后返回 |
| [UDP](../conn_udp.go) | 一次写入发送一条数据报。每个监听 socket 只触发一次 `OnOpen`，`OnData` 拿到带有当前发送方地址的回复对象。发送缓冲满时返回 `EAGAIN` |
| [内存池](../pool.go) | 默认全局上限 256 MiB，按整组向下取整。4 KiB 块，每组 64 块。每个 Reactor 最多留一组完全空闲的热备。全局池到达上限时可借走其他 Reactor 的空闲组 |
| [配置](../config.go) 和 [统计](../stats.go) | 流式 `OnData` 默认由每个 Reactor 或 Worker 复用 64 KiB。`QueuedHandlers` 和 `ParkedHandlers` 分别统计就绪和等待队列空位的任务。默认每 30 秒回收完全空闲的组，负间隔停用定时回收 |

Unix 通过匿名映射提供写队列的数据区，Windows 使用 VirtualAlloc。首版只回收完全空闲的组。[回归测试](../pool_test.go) 直接验证写队列内存池的块隔离、首块复用、整组回收与跨 Reactor 调剂。

旧版的 `NewEngine(listener, config)`、`WriteBytes`、`TakeReadBytes` 和裸 Poller 等接口发生了不兼容变更。迁移时参考 [README](../Readme.md) 和[旧接口迁移](refactor.md#7-旧接口迁移)。

## 验证范围

- [GitHub Actions](../.github/workflows/ci.yml) 仅验证 ddio 根模块。Linux、macOS、Windows 使用 Go 1.25.x 运行原生单测与竞态检测。Linux 另跑 `go vet ./...` 和 Go 1.19.x 单测。压测需要显式启用 `c1m` 构建标签和运行参数。
- macOS ARM64 运行 kqueue 和 poll。根模块常规测试、竞态测试各三轮，另跑 `go vet ./...`。慢读用例排队后立即重用 8 MiB 输入，并追加后缀，验证字节顺序、写监听切换次数与回收。
- Linux ARM64 在隔离容器内运行 epoll LT 和 poll，根包三轮测试以及 HTTP 分片与流水线测试通过。
- Windows 的 `OnRead` 和 `OnData` 默认都走 IOCP。Windows 原生测试覆盖了延迟读取、逐字节读取和显式选择 WSAPoll。慢读用例限制接收窗口，并按 64 KiB 分块写入，确保写队列出现积压。
- Windows amd64 和 386、Linux amd64 和 386、Android arm64、FreeBSD、OpenBSD、NetBSD、DragonFly BSD 和 Solaris amd64 交叉构建通过。iOS arm64 只编译核心库，示例可执行文件需要外部链接。

## Worker 模式验证

2026-12-22，Go 1.25.0，Linux ARM64 本地虚拟机，4 vCPU，内核 6.8.0-117-generic。下面是 [TCP 回环基准](../handler_bench_test.go) 的 5 轮中位数。固定一个 Reactor，单连接每次发送 64 B，等待处理完成后再发送下一次。Worker 两列均使用一个 Worker。

| 每轮操作 | 本地 LT | Worker LT | Worker LT + OneShot |
| --- | ---: | ---: | ---: |
| 读完后通过本地 channel 通知发送方 | 51.18 µs | 55.80 µs | 54.67 µs |
| 回显 64 B | 47.37 µs | 68.53 µs | 67.67 µs |
| 回复 4 MiB，每轮都有写积压 | 1.036 ms | 1.119 ms | 1.128 ms |

```sh
go test -run '^$' -bench '^BenchmarkTCPHandler$' -benchtime=350ms -count=5 -benchmem .
```

本次短回调中，本地执行耗时最低，两种 Worker 模式的测量区间重叠。慢回调隔离由[并发测试](../handler_worker_test.go)验证，覆盖阻塞期间的其他 Worker、连接超时、8 MiB 写积压、队列饱和和停机。macOS 实跑 kqueue 和 poll，Linux 实跑 epoll LT、LT 加 OneShot 和 poll。Windows 的 Worker 路径仅做了交叉编译，下文 Windows 容量数据来自此前的本地回调版本。

[本地容量样本](../example/capacity/README.md#linux)使用 4 个 Reactor、4 个 Worker、epoll LT 加 OneShot，关闭两端 TCP 保活。10 万条连接空闲 30 秒后，每轮 5,000 条活跃，固定 30 轮，再轮换覆盖全部连接。25 万次 64 B 回显全部成功，最慢一轮的 p99 为 4.31 ms，从建连到恢复空闲的服务端峰值 RSS 为 43,839,488 B（41.81 MiB）。停机后核对了 10 万次关闭回调和两个队列清零。该样本只覆盖 10 万条连接。

## Windows IOCP 容量测试

2026-12-21，Windows 11 amd64，Go 1.22.0，Intel Core i7-14700KF，系统可见 16 个逻辑 CPU。Windows 服务端自动选择 IOCP，4 个 Reactor，128 个监听端口，关闭 TCP 保活。独立客户端运行在同机 WSL 2 中，通过虚拟网卡连接，按每轮 5,000 条连接错峰发送 64 B。[复现说明](../example/capacity/README.md#windows)中的 `sample` 模式包含 30 秒空闲、30 轮固定活跃和一遍轮换。

工作集取阶段结束时的进程驻留量。CPU 是服务端进程在该阶段的平均占用，百分比按 16 个逻辑 CPU 折算。内存和 CPU 均不含压测客户端，工作集也不含内核套接字。

### OnRead，100,000 条连接

| 阶段 | 实际时长 | 工作集 | 平均占用核数 | 整机 CPU 占比 |
| --- | ---: | ---: | ---: | ---: |
| 建连 | 6.72 s | 100.93 MiB | 0.9622 | 6.014% |
| 空闲 | 30.17 s | 101.32 MiB | 0.0171 | 0.107% |
| 固定活跃 | 29.26 s | 107.68 MiB | 0.2921 | 1.825% |
| 轮换活跃 | 19.82 s | 117.42 MiB | 0.2664 | 1.665% |

服务端初始工作集 10.77 MiB，轮换后回到空闲时达到峰值 **123,211,776 B（117.50 MiB）**。峰值私有提交量为 127.31 MiB。固定 5,000 条连接收发 30 轮，再用 20 轮覆盖所有连接。250,000 次回显全部正确，均为直写，各轮客户端 P99 最大值为 2.15 ms。无提前关闭，退出时核对了全部 100,000 次关闭回调和零剩余连接。

### OnData，500,000 条连接

| 阶段 | 实际时长 | 工作集 | 平均占用核数 | 整机 CPU 占比 |
| --- | ---: | ---: | ---: | ---: |
| 建连 | 49.14 s | 413.91 MiB | 0.6271 | 3.919% |
| 空闲 | 30.22 s | 416.43 MiB | 0.0119 | 0.074% |
| 固定活跃 | 29.54 s | 431.06 MiB | 0.2544 | 1.590% |
| 轮换活跃 | 98.58 s | 451.69 MiB | 0.2637 | 1.648% |

峰值工作集为 473,632,768 B（451.69 MiB）。650,000 次回显全部正确，均为直写。各轮客户端 P99 最大值为 13.96 ms。没有提前关闭，退出后 500,000 条连接全部回收。该负载没有触发写积压。

两次测试的连接规模不同，不能据此比较两种回调的性能。Windows 百万连接测试受本机提交额度限制，未完成验收。

## Linux 本机 TCP C1M

**百万连接与 1 GB 用户态内存目标通过。** 1,000,000 条连接保持在线，每轮 5,000 条活跃。服务端峰值 RSS 为 **314,081,280 B（299.53 MiB）**，占十进制 1 GB 上限的 31.41%。该值取建连至恢复空闲期间观测到的 `VmHWM` 和 `smaps_rollup` 的 `Rss` 最大值，包含 Go 运行时和驻留映射页，排除独立客户端与内核套接字。

2026-12-21 在 Apple M1 Pro 上用独立 Linux ARM64 虚拟机测试。虚拟机为 Ubuntu 24.04.4、内核 6.8.0-117-generic、4 vCPU、13 GiB 内存、4 KiB 页。服务端和客户端分进程，在独立网络命名空间中通过 128 个回环端口通信。各进程文件描述符上限为 1,048,576。服务端使用 epoll LT、4 个 Reactor 和 `OnData` 直接回显。每 Reactor 共享 16 KiB 读缓冲，单连接积压上限 16 MiB，全局写池上限 256 MiB。见[本地复现步骤](../example/capacity/README.md)。

### 保活设置

第一次按 Go 默认设置接受连接，建满后空闲阶段出现 9,741 次提前关闭。在缩短保活周期的 10 万连接对照试验中，开启探测时虚拟机 `softnet_stat` 丢包计数增加 115,709，199 条连接返回 `connection timed out`。同一环境关闭探测后，丢包增量和提前关闭数均为零。

本轮显式设置服务端 `DisableKeepAlive: true` 和客户端 `KeepAlive: -1`，不调整系统网络参数。结论适用于关闭 TCP 保活、使用下述活跃模式的明文 TCP 回环负载。启用保活时需另外评估探测流量和接收队列压力。

### 建连阶段

表中为服务端进程 `smaps_rollup` 的 RSS。增量按相邻采样点相减，包含 Go 运行时和连接索引扩容的影响。

| 已建立连接 | RSS（B） | 较上一批增加（B） |
| ---: | ---: | ---: |
| 0 | 5,177,344 | — |
| 100,000 | 39,358,464 | 34,181,120 |
| 200,000 | 65,015,808 | 25,657,344 |
| 300,000 | 104,095,744 | 39,079,936 |
| 400,000 | 133,492,736 | 29,396,992 |
| 500,000 | 165,715,968 | 32,223,232 |
| 600,000 | 179,163,136 | 13,447,168 |
| 700,000 | 226,152,448 | 46,989,312 |
| 800,000 | 240,185,344 | 14,032,896 |
| 900,000 | 263,385,088 | 23,199,744 |
| 1,000,000 | 314,048,512 | 50,663,424 |

保持百万连接空闲 5 分钟后，服务端 RSS 为 261,767,168 B。扣除空载基线，平均约 256.6 B/连接。这个均值包含进程共享开销，单独的连接对象大小需另测。

### 固定和轮换活跃集

每条活跃连接每轮错峰发送 64 B，客户端验证连接序号、轮次和全部回显字节。先固定 5,000 条连接约 10 分钟，再每轮换一组，200 组覆盖全部连接，连续轮换两遍。活跃阶段共 1,001.20 秒，平均 4,994 次往返/秒。

| 阶段 | 校验成功次数 | 服务端 RSS 采样范围（B） |
| --- | ---: | ---: |
| 固定活跃集，600 轮 | 3,000,000 | 261,775,360–261,840,896 |
| 轮换活跃集，400 轮 | 2,000,000 | 261,775,360–261,783,552 |
| 恢复空闲 | — | 261,783,552 |

共 5,000,000 次回显，零错误、零提前关闭。结束后收到 1,000,000 次关闭回调，连接数归零。总用时 1,398.54 秒。每轮按 5,000 次客户端往返独立计算 P99，**其中最高一轮为 102.17 ms**。本次仅记录各轮 P99 的最大值，无法据此推算全程 P99 或定位延迟来源。

恢复空闲时服务端 Go 堆分配为 215,619,064 B，栈占用 7,307,264 B，累计 GC 暂停 9.06 ms，goroutine 数为 136，含 128 个监听循环。直写 5,000,000 次，缓冲写、写监听切换、排队字节和写池映射字节均为零。这个负载测到了直写路径的容量。慢读、持续积压及断连重建仍需单独评估，不能由这一轮推断其容量。

## 早期 2 万连接试跑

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

这是短时回环试验，写队列的压力由独立慢读测试覆盖。分配多个客户端进程时，要把连接总数和每秒活跃总数分别分摊到各进程。

## 单连接并发写入

同一 TCP 或 Unix 流上有其他写入者等待时，`Write` 和 `SendMsg` 可以把小包合并到写队列。
最后一个写入者或使积压达到 16 KiB 的写入者会尝试发送，Reactor 也会按正常的非空队列处理。
没有等待者时仍走直接发送路径。`Read` 不需要等待写锁。

[BenchmarkTCPStreamWrite](../handler_bench_test.go) 使用一条 TCP 回环连接和一个 Reactor。
每个操作连续写 32 次，每次 640 字节。对端每收齐一批就确认一次，双向模式下还要回写整批，
等 `OnRead` 接收完全部回显才结束计时。`ns/write` 是总耗时除以写入次数，`queued/write` 是进入写队列的比例。

2026-12-24，Intel Core i7-14700KF，WSL2 Linux amd64，Go 1.24.6。两个版本使用同一份基准文件和测试辅助函数。
8 个写入者每轮共写 208,000 次。下表取三轮中位数。

| 模式 | v0.2.0 ns/write | v0.2.1 ns/write | v0.2.1 入队比例 |
| --- | ---: | ---: | ---: |
| 单向发送 | 2,062 | 300 | 95.8% |
| 双向收发 | 3,246 | 431 | 95.5% |

另用单个写入者交替测试两个版本，每轮 8,000 批，取五轮中位数。单向发送从 1,258 变为 1,245 ns/write，
双向收发从 4,334 变为 4,164 ns/write。单写入者没有触发合并，这两项差异在多轮波动范围内。

```sh
GOMAXPROCS=8 taskset -c 0-7 go test -run '^$' -bench '^BenchmarkTCPStreamWrite$' -benchmem -benchtime=6500x -count=3 .
GOMAXPROCS=1 taskset -c 0-7 go test -run '^$' -bench '^BenchmarkTCPStreamWrite$' -benchmem -benchtime=8000x -count=5 .
```

## 内存池微基准

[BenchmarkPoolFIFO](../pool_test.go) 使用引擎写队列的两级池。Windows 11 amd64，Intel Core i7-14700KF，Go 1.22.0。单个 goroutine 以 FIFO 顺序借还 4 KiB 块，预填 87.5%，每个用例 150 ms 自动校准，5 轮取中位数。上限为 1,024 和 8,192 块时分别为 35.95 和 35.12 ns/op，均为 0 B/op、0 allocs/op。结果只反映该负载下的块借还开销，不含消息拷贝和网络收发。

```sh
go test -run '^$' -bench BenchmarkPoolFIFO -benchmem -benchtime=150ms -count=5 .
```

[BenchmarkWriteQueue](../write_test.go) 对比 `MinWriteBufferSize` 设为 4 KiB 和 16 KiB 时的写队列开销。每轮将一批数据追加到空队列，再一次性消费所有段。计时包含内存池借还和数据拷贝，排除预热、系统调用和网络传输。`pool-B/burst` 表示整批入队后占用的池容量，Go 堆分配另计。

```sh
GOMAXPROCS=1 go test -run '^$' -bench '^BenchmarkWriteQueue$' -benchmem -benchtime=350ms -count=6 .
```

# ddio TCP 事件库重构设计

**状态**　首个预览版已实现，实测结果与限制见[预览版记录](preview.md)。本文中的旧实现以 ddio `331b767` 为准，LittleRPC 对接参考 `b1ee179`。验收目标保留为后续版本的检查清单。

ddio 管理 TCP 连接、事件通知和有界的待发送数据。应用控制何时读取、怎样分帧、在哪个 goroutine 执行业务。即使读回调已经返回，工作线程也能通过同一个连接写回响应。

**已定的行为**包括 LT 读就绪、两种读取方式、最多四次预写、历史数据优先、分段写队列、达到上限立即关闭、两级内存池和 poll 回退。文中的接口名称、同步方案、分配粒度和压测参数属于首版建议，允许依据测试调整。

[验收目标](#1-两类负载两套验收标准) · [事件循环](#2-连接归属与事件循环) · [读路径](#3-连接接口与读路径) · [写入与关闭](#4-发送积压与关闭) · [内存池](#5-两级内存池) · [平台后端](#6-后端选择与平台差异) · [LittleRPC 接入](#7-旧接口迁移与-littlerpc-接入) · [实施清单](#8-实施与验收)

## 1. 两类负载，两套验收标准

| 目标 | 工作负载 | 验收口径 |
| --- | --- | --- |
| 通用库 C1M | 1,000,000 条已建立的 TCP 连接，其中约 5,000 条活跃。代表 HTTP 长连接、MQTT 等低活跃度场景 | 使用最小 TCP 处理器，服务端单进程用户态峰值 RSS ≤ 1,000,000,000 B。包含 Go Runtime、映射的驻留页和连接元数据，排除内核 Socket 内存和独立压测客户端 |
| LittleRPC | 少量长连接上高频、并发、双向通信。任务可能在读回调结束后才完成 | 在相同负载下与 `nbio_tcp` 对照，比较有效吞吐、P99、P999、CPU、分配量和错误率。验证消息完整性、并发调用和断线清理 |

按十进制 1 GB 计算，整个进程平均只有 **1,000 B/连接**。建议先把空闲连接对象及索引的增量控制在 **256 B/连接**以内，给活跃数据、共享池和运行时留出空间。这个数字是设计预算，最终以进程实测为准。LittleRPC 的 Parser、Writer 和业务对象只计入 RPC 试验。

### 重构前的实现为什么需要改

| 现状 | 重构落点 |
| --- | --- |
| [Engine](../engine.go) 根据 CPU 数和地址权重创建监听循环，[每个监听循环](../dispatcher_listener.go) 又创建一组连接循环。[每个连接循环](../dispatcher_connection.go) 启动就申请 4 MiB 和 8 MiB 两个池 | Engine 统一限定连接 Reactor 总数。以 16 核、单地址、`level=10` 为例，当前会申请 256 × 12 MiB = 3 GiB 的池容量，实际驻留量另测 |
| [读事件处理](../dispatcher_connection.go) 每轮构造 `TCPConn`，预先分配写缓冲，只在 `OnData` 返回时检查待写数据 | 接入时创建持久连接。任意 goroutine 的 `Write` 都能独立推进发送 |
| [现有写路径](../conn_tcp.go) 只追加数据。写循环即使没写完也会释放缓冲并切回读模式 | 直写优先，完整保留未发送后缀。读写监听可以同时存在 |
| 旧池从头扫描位图，位图位置与切片偏移相差一块 | [写队列内存池](../pool.go) 按需分配，整组回收，可跨 Reactor 调剂 |

## 2. 连接归属与事件循环

```text
                         Engine
                ┌──────────┴──────────┐
          ListenerGroup            Dial / 接入已有连接
                └──────────┬──────────┘
                        Balancer
                  ┌────────┴────────┐
               Reactor 0    …    Reactor N-1
                  │                 │
             连接表、I/O 后端、控制队列、定时器
             可选共享读缓冲、LocalPool
                  └────────┬────────┘
                       GlobalPool
```

1. **启动**。先校验地址、回调和资源上限，完成后端选择及初始化，再启动接入。监听多个地址时共享一组 Reactor。`SO_REUSEPORT` 可用时允许多个监听者，否则每个地址一个监听者。任一步失败都按逆序释放本次已创建的资源。
2. **接入**。服务端在 Accept 后、客户端在提交 connect 前分配 Reactor。默认按递增连接 ID 轮询，连接在关闭前归属不变。自定义 [Balanced](../interface.go) 只需实现 `Target`，同一个 Engine 串行调用该方法。
3. **发布**。所属 Reactor 建立连接表项，完成注册，串行调用 `OnOpen`，之后才派发读取回调。连接持有稳定 ID，事件携带可验证的注册标识，防止 FD 被复用后旧事件命中新连接。平台句柄保留原生宽度，不能沿用 [Event](../event.go) 的 `int32` 存储所有平台句柄。
4. **运行**。同一连接的回调默认在所属 Reactor 上串行执行。启用 [Worker 模式](#worker-调度) 后，读取数据、执行 `OnData` 和 `OnClose` 由该连接的 Worker 负责。外部 goroutine 可并发调用 `Write` 和 `Close`。Reactor 负责更改监听集合、终结连接及执行定时任务。
5. **停止**。先停止接入，唤醒所有循环，按立即关闭规则处理存量连接，等待在途操作释放引用，再关闭后端和全局池。启动失败和重复停止都不能遗留 FD、映射或 goroutine。

### 客户端建连

同步和异步拨号都由所属 Reactor 发起。Windows IOCP 先绑定同地址族的本地通配地址并关联完成端口，再提交 `ConnectEx`，收到成功通知后更新 `SO_UPDATE_CONNECT_CONTEXT` 并挂接首次读取。epoll、kqueue 和 Poll 先订阅可写事件，检查 `SO_ERROR` 后切换到读监听。等待中的套接字已经有唯一 ID，只有成功建立的连接才计入 `Stats().Connections`。

数字地址可直接提交。域名解析和多地址重试由独立任务协调，首选地址族最多领先 300 ms。只有最先成功的一条连接能进入 `OnOpen`。建连期间取消或超时会唤醒所属 Reactor，由它注销并关闭套接字。Go 1.21 及以上使用 `context.AfterFunc`，Go 1.19 和 1.20 在可取消的请求等待期间使用临时 goroutine 监听取消信号。

### 跨线程通知

每个 Reactor 使用一个控制队列。写入、关闭和修改截止时间时，调用方在连接锁内将状态从 `synced` 改为 `syncNeeded`。解锁前由当前调用方将其改为 `syncQueued` 并负责提交。后续变更合并到这次通知里，Reactor 持锁复查最新状态后恢复 `synced`。

调用方释放所有连接锁后再入队，包括转发时的源连接和目标连接。只有队列从空变为非空时才需要唤醒。队列锁保护入队和在途唤醒计数，实际的 `wake` 在锁外执行。停止后拒绝新增任务，等待已经登记的唤醒完成再销毁后端。

跨线程任务携带连接 ID 和代次。任务执行时以当前连接状态为准。过期任务直接丢弃。等待后端时使用最近的定时器到期时间，统一处理超时单位、`EINTR` 和真实错误。[epoll 等待](../poller_epoll.go) 将正超时向上取整到毫秒，[kqueue 等待](../poller_kqueue.go) 保留亚秒精度。

## 3. 连接接口与读路径

对外保留 [`Conn` 接口](../interface.go)。Reactor 按唯一 ID 保存具体连接，注册时传入连接对象，后续跨线程通知只需连接 ID。注销后到达的通知找不到原连接时直接丢弃。

- [`connBase`](../conn.go) 管理 fd、所属 Reactor、ID、锁、会话、截止时间、拨号和关闭状态。定时器直接引用这份公共状态。
- [`TCPConn`](../conn_tcp.go) 保存 IP 和端口并配置 TCP 选项。[`UnixSocketConn`](../conn_unix_socket.go) 保存 Unix 地址。两者各自内嵌 [`streamConn`](../conn_stream.go)，复用流式读取、分段写队列、文件传输和连接转发。
- [`UDPConn`](../conn_udp.go) 通过 `udpSocket` 共享同一个 fd 的公共状态。监听端每次 `OnData` 都保留该包的回复地址。关闭任一回复对象会关闭整个 socket。UDP 保留报文边界，`CopyFrom` 和 `CopyTo` 返回 `EOPNOTSUPP`。

```go
type Handler struct {
    OnOpen  func(Conn)
    OnRead  func(Conn)
    OnData  func(Conn, []byte)
    OnClose func(Conn, error)
}

type Conn interface {
    ID() uint64
    Read(p []byte) (int, error)
    Write(p []byte) (int, error)
    SendMsg(parts ...[]byte) (int, error)
    CopyFrom(src io.Reader) (int64, error)
    CopyTo(dst io.Writer) (int64, error)
    Close() error
    LocalAddr() net.Addr
    RemoteAddr() net.Addr
    SetSession(v any)
    Session() any
    SetDeadline(t time.Time) error
    SetReadDeadline(t time.Time) error
    SetWriteDeadline(t time.Time) error
}
```

**会话**。每个 `connBase` 内嵌一个 `atomic.Value`，直接存储 Parser 指针等会话值。首次非空写入确定具体类型，后续换类型会触发 `panic`。`SetSession(nil)` 重置为已确定类型的零值，类型保持不变。关闭开始后拒绝新的设置，等待在途设置完成后派发 `OnClose`。回调仍可读取最后的会话，返回后释放引用，`Session()` 返回 `nil`。应用负责同步会话对象内部的可变数据。

**读取和关闭**。Reactor 独占注销与关闭 fd 的操作，在本地读取时可以直接使用 fd。Worker 的读取和公开的 `Read`、`ReadFrom` 通过同一个原子整数检查关闭位并登记在途读取，避免检查后 fd 被关闭并复用。首次关闭在写锁内记录原因、设置关闭位，拒绝后续 I/O。Reactor 释放连接锁，等待已有读取结束，再注销 fd、关闭并丢弃写队列。正常读取和逐包关闭检查均无需获取写锁。

**截止时间**。只为设置了截止时间的连接登记定时任务。更新时使旧任务失效，零时间清除，关闭后不再触发。到期走统一超时关闭路径。

| 回调配置 | 收到可读通知后的动作 | 读缓冲归属 |
| --- | --- | --- |
| 注册 `OnRead` | 仅支持 `HandlerWorkers = 0`。调用一次 `OnRead(conn)`，由用户的 Reader 调用 `conn.Read(p)`。同时配置两种回调时优先走此路径 | 调用者提供，ddio 不预读、不另分配读缓冲 |
| 流式连接仅注册 `OnData` | 读到正长度字节后同步调用 `OnData(conn, data)`。一次回调可能包含半条或多条应用消息 | 每个 Reactor 或 Worker 复用一块缓冲，回调结束即失效。异步保留必须复制 |
| UDP 仅注册 `OnData` | 每个完整数据报触发一次回调，包括零长度报文 | Reactor 或 Worker 复用单包或批量接收缓冲，异步保留必须复制 |
| 两者都未注册 | 建议启动时返回配置错误，避免反复收到无人消费的读事件 | 无 |

对同一条连接只允许一个读取者。`OnRead` 应消费可读数据，读到本轮预算即可返回。暂时无数据时返回 `0, EAGAIN` 或对应平台的等价错误，对端正常结束返回 `0, io.EOF`。当数据和 EOF 同时就绪时先交付剩余数据，读尽后再通知关闭。回调若已主动关闭连接，本轮后续事件失效。应用自行处理分帧、半包、粘包和业务调度。

### Worker 调度

`HandlerWorkers > 0` 时，[Engine](../engine.go) 启动固定数量的 [Worker](../handler_worker.go)。所有 Reactor 共享这组 goroutine，按 `hash(fd) % HandlerWorkers` 派发。`OnOpen` 和成功拨号的完成回调先在 Reactor 执行。即使同时提供了 `OnData`，启用 Worker 并注册 `OnRead` 也会在创建 Engine 时返回错误。

1. Reactor 标记 `readPending` 并暂停读通知。每个 socket 最多有一个排队中或执行中的读任务。写监听、定时器和关闭仍由 Reactor 独立推进。
2. 每个 Worker 有 `HandlerQueueSize` 个就绪槽，默认 1024。满时，Reactor 按 Worker 记录等候的连接 ID，同一对 Reactor 和 Worker 只登记一次等待。Worker 取走任务时，把空位交给最先等待的 Reactor。后者跳过已失效的 ID，按顺序补交任务。就绪队列和等候列表均不存放数据包。
3. Worker 收到任务才读取，按需复用自己的读缓冲和 UDP 批量接收状态。仅在系统读取期间保护 fd，进入用户回调前解除保护。回调结束后通过控制队列提交连接 ID。Reactor 查表确认原连接仍然有效后恢复读通知。
4. 关闭时 Reactor 可以立即回收 fd 和积压写段。已开始的回调仍持有 Session，终结任务携带原连接对象并发给同一 Worker。停机时取消未开始的读取，等全部 Reactor 退出后，Worker 处理完剩余终结任务再退出。`HandlerQueueSize` 只限制就绪队列，等待空位的关闭任务仍保留连接和 Session。

Linux 默认使用 LT。暂停读取且没有待写数据时，普通 LT 暂时移除注册，避免挂断事件反复唤醒。可选的 `EpollOneShot` 让内核在派发后自动停用整个注册，通常只需在读完成后执行一次 `MOD`。如果写队列仍有积压，Reactor 会单独恢复写通知。仅可写事件也会消耗一次注册，因此必须同时恢复仍然需要的读写兴趣。唤醒管道和正在建连的 socket 始终使用普通 LT。

## 4. 发送、积压与关闭

### 4.1 一次 Write 的完整语义

同一连接按获得写锁的顺序提交字节。一次调用内的字节保持连续。多次 `Write` 组成一条应用消息时，调用方自行保证这些调用的顺序。就绪型后端采用下面的算法。IOCP 在途数据的处理见第 6 节。

- `Write(p)` 成功返回 `len(p), nil`，表示本次数据已交给内核或复制进 ddio 的写队列。对端是否收到由上层协议确认。返回后用户可以立刻改写或归还 `p`，遵守 [Go io.Writer](https://pkg.go.dev/io#Writer) 的切片生命周期。
- 写锁覆盖预写、队列变更和写监听意图的更新。Reactor 的 `Flush` 与业务线程使用同一把连接写锁。持锁时禁止调用用户回调、等待 Reactor 应答或等待对端腾出空间。
- 开放连接的空写返回 `0, nil`。已关闭或正在关闭的连接拒绝新读写。

**每次 Write 最多尝试 4 次非阻塞发送**。无积压时先用 `write(p)`。有积压时按队列顺序把历史 Segment 放在前面，本次数据放在最后，使用 [writev 的顺序语义](https://man7.org/linux/man-pages/man2/writev.2.html)。若向量数量受限，只能提交整个字节流的连续前缀。只要还有更早的段未放入向量，就不能跳过它们发送新数据。

```text
old = 调用前队列中的未发送字节数
sent = 0                                 // 只统计本次 p 中已发送的字节

最多执行 4 次
    取 当前历史队列 + p[sent:] 的连续前缀
    n, err = 执行一次 write 或 writev
    如果 n > 0
        used = min(n, 本轮发送前的历史队列长度)
        从队首消费 used 字节
        sent += n - used
    EINTR 消耗一次尝试，预算内重试
    EAGAIN / EWOULDBLOCK 立即停止预写
    真实写错误终止连接，返回 sent 和错误
    队列为空且 sent == len(p) 时结束，否则从新位置继续

pending = 消费后仍在队列中的历史字节数
remain = len(p) - sent
如果 remain >= MaxWriteBufferSize - pending
    立即关闭，返回 sent 和 ErrWriteBufferFull
如果 remain > 0
    为整个剩余后缀取得容量，把 p[sent:] 复制到队尾
根据 old 和最终积压量更新写监听意图
返回 len(p), nil
```

每轮都要满足 `队列长度 == 所有段未发送字节数之和`。一次 `writev` 可能只提交了部分历史段，即使这些段全部写完，也要继续处理后面的数据。仅用正的系统调用返回值移动游标，避免错误时用负数切片。非空请求出现零进展且没有错误时，建议按 `io.ErrNoProgress` 终止连接，避免空转。预写次数由历史与新数据共享，不能按 Segment 重新计数。异步 `Flush` 另设每轮公平性预算，未写完的后缀继续保留。

**核算示例**。历史积压 100 B，本次传入 200 B。下表假设没有致命错误，队列有充足容量。所有行的 `Write` 最终均返回 `200, nil`。

| 累计交给内核 | 历史剩余 | 本次已发送 | 需复制本次数据 | 最终积压 | 写监听 |
| ---: | ---: | ---: | ---: | ---: | --- |
| 0 B | 100 B | 0 B | 200 B | 300 B | 保持 |
| 50 B | 50 B | 0 B | 200 B | 250 B | 保持 |
| 100 B | 0 B | 0 B | 200 B | 200 B | 保持 |
| 150 B | 0 B | 50 B | 150 B | 150 B | 保持 |
| 300 B | 0 B | 200 B | 0 B | 0 B | 取消 |

若第四行在排队前触发上限，`Write` 返回 `50, ErrWriteBufferFull`。历史数据对本次返回值的贡献始终为零。

### 4.2 写监听只随积压状态变化

| 操作前 | 操作后 | 对就绪型后端的要求 |
| --- | --- | --- |
| 空 | 空 | 无操作。直写成功无需写缓冲和事件修改 |
| 空 | 非空 | 保留读监听，启用写监听一次 |
| 非空 | 非空 | 保持写监听，追加数据无需重复注册 |
| 非空 | 空 | 取消写监听，保留读监听，归还用完的段 |

以整个 `Write` 或 `Flush` 完成后的队列状态为准。历史数据在预写中途清空、随后又有新数据积压时，保持原有写监听。已分配但未使用的容量不算积压。

Reactor 独占后端的实际注册状态。工作线程按[跨线程通知](#跨线程通知)的约定提交变更。Reactor 在同一把写锁下重新检查连接状态、队列长度和实际监听状态，完成修改并清除标志。这样旧的取消任务不会覆盖刚发生的追加。若连接正在关闭，关闭操作优先。注册或唤醒失败必须走明确的错误路径，不能遗留永远无人发送的队列。已成功返回的写入发生异步失败时由 `OnClose` 报告。

### 4.3 分段扩容与硬上限

每条连接按需持有 Segment 队列。段记录存储区、读写游标和所属池。追加先复用尾段剩余空间，再申请新段。发送时推进头段游标，整段消费完便归还。扩容不搬移历史数据，避免把 2 MiB 连续缓冲整体复制到 4 MiB。

例如上限为 50 MiB，原有 2 MiB 积压且尾段已满，新增 300 KiB，预写遇到 `EAGAIN`。若以 4 KiB 为块，256 KiB 为一组，可追加 64 块和 11 块，共 75 块。若空间分散，可用更多小段拼接。**50 MiB 仅用于说明边界，未定为默认值。**

- `MaxWriteBufferSize` 限制单连接预写后仍需排队的有效字节数。使用正值并在启动时校验。达到或超过上限即关闭，不能通过截断消息维持连接。一次大写入若已全部直写成功，不触发此限制。
- 全局预算覆盖块取整、未用段尾、缓存和在途引用。若无法为整个后缀取得空间，建议撤销本次未提交的分配，关闭当前连接并返回 `sent, ErrMemoryPoolFull`。不得通过无界堆分配绕开预算。
- ddio 不等待队列排空，不做业务限流、重试或额外的拥塞控制。记录触发原因、当前积压量和阈值，由应用决定后续处理。

### 4.4 只有立即关闭

```text
Open ── 首次关闭请求 ──> Closing ── 资源回收完成 ──> Closed
```

主动 `Close()`、对端 EOF、超时、写入失败、积压超限和 Engine 停止共用一条终结路径。**不提供 `CloseAfterFlush()`**。调用方执行 `Write` 后立即 `Close`，仍在用户态的字节可能被丢弃。

1. 串行确定第一次关闭的原因，立即拒绝新 I/O，停止后续发送。重复关闭不重复释放。回调内调用 `Close` 不等待自身返回，也不依赖下一次网络事件。
2. 唤醒所属 Reactor，撤销事件与定时任务，使旧注册代次失效。与正在读写的操作协调后关闭句柄，丢弃待发队列。所有被系统异步操作引用的段保留到完成或取消已确认。
3. 同一连接先结束在执行的回调，再在锁外派发唯一一次 `OnClose(conn, cause)`。应用可在此清理 Session。之后解绑会话，回收最后的引用。建议主动关闭原因用 `nil`，对端读尽用 `io.EOF`，错误保留原始原因。

### 4.5 文件区间、管道与分散写

普通内存段、文件区间和管道按提交顺序排队。每个段只持有一种数据源。`QueuedBytes` 统计所有段的未发字节，`InUseBytes` 只统计内存池借出的容量。发送、拒绝入队和丢弃时都要释放相应资源。空闲连接无需预分配管道、文件描述符或额外读写缓冲。

- `SendMsg` 跳过空切片，每次系统调用最多使用 16 个向量，历史内存段优先。遇到文件或管道必须先停止收集向量，等该段写完再继续。短写时按已发送的字节数推进向量游标，只复制剩余后缀。应用可立即复用原切片，因此这里没有开启需要异步完成通知的 `MSG_ZEROCOPY`。
- `c.CopyFrom(file)` 从当前文件游标发送，支持用 `io.LimitReader` 指定长度。文件游标按已接受的字节数前进。排队的文件区间记录独立偏移，调用方可在返回后关闭文件。Unix 原生路径通过 `SyscallConn.Control` 保证预写期间描述符有效，只有排队时才复制描述符。一次预写和每轮异步发送各有 256 KiB 的预算。
- Windows Server 的 IOCP 使用独立文件句柄，文件段到达队头时提交 `TransmitFile`。取消或关闭连接后，等在途操作的完成通知到达再释放句柄。Windows 桌面版、WSAPoll 和无法独立打开句柄的情形使用 `ReadAt` 填充内存段。
- `src.CopyTo(dst)` 和 `dst.CopyFrom(src)` 在两条 ddio 连接之间共用转发路径。按描述符顺序锁住两个连接，避免双向同时转发时互相等待。一次最多读取 64 KiB。Linux 上每个 Reactor 按需保留一对非阻塞管道描述符。管道未排空时由目标队列持有，其他转发可使用内存池。排空后复用管道，丢弃时关闭仍有残留数据的管道。源端 EOF 只关闭源连接。即使目标发送失败，已从源端取出的字节也计入返回值。
- 外部 `net.Conn` 也只读取一轮。Linux 通过 `SyscallConn` 的 `Read`、`Write` 回调临时使用标准 TCP 和 Unix 流式连接的描述符。外部连接仍由 Go 的网络轮询器管理。目标暂时写满时，把管道内未发的后缀读入临时缓冲，释放管道和 ddio 连接锁，再等待外部连接可写。外部读写沿用调用方的 deadline。即使包装器通过嵌入暴露了 `SyscallConn`，仍调用包装器自己的读写方法，以保留加解密和缓冲行为。
- Linux 的 `c.CopyTo(file)` 优先通过管道写入普通文件。文件系统或追加模式拒绝 `splice` 时，从管道继续读取余下字节。通用 `CopyTo` 路径只读一轮，在连接锁外调用外部 `Writer`。普通 `Reader` 走 `io.Copy`，每次写入都使用既有的 FIFO 机制。

## 5. 两级内存池

```text
                          Engine
                 GlobalPool（按需映射）
                   ↙      ↑      ↘
             LocalPool 0  …  LocalPool N-1
                 ↓               ↓
              空闲组索引      空闲组索引
                 ↓               ↓
               Block ───────> Segment ───────> 连接写队列
```

### 分配与归还

1. 每个 Reactor 先从自己的 LocalPool 取块。建议按 64 个 Block 组成一个 Span，用一个 `uint64` 位图记录空闲块，另维护非满组索引。单块通过 `bits.TrailingZeros64` 定位。多块可拆分成多个 Segment，避免遍历整个池寻找大段连续内存。
2. 局部空间不足时批量向 Engine 的 GlobalPool 借 Span。全局优先分配其他 Reactor 归还的空闲 Span，仍不足时在硬预算内按需扩展映射。建议先试 4 KiB Block、256 KiB Span，映射批次与高低水位通过实测确定。
3. 用完的块归还原池。局部缓存超过高水位时，把完全空闲的 Span 交还全局直至低水位。全局承压时允许主动向其他 Reactor 请求归还，不能回收仍有借用者的页。
4. 全局先留少量热备，在空闲超时或内存压力下批量回收冷页。退出时等待所有在途引用归零再解除映射。空闲连接不常驻读写缓冲，不绑定独立 goroutine。

**跨 goroutine 的分配也要同步。** 业务线程可能在 `Write` 返回前需要复制未发送字节。不同连接的写锁不能保护同一个 LocalPool。首版建议每个 LocalPool 使用独立短锁，全局池只在批量调剂时加锁。批量移交先从原池摘下再发布到目标池，避免局部锁和全局锁反向嵌套。池代码不能反向获取连接写锁。若以后改成 Reactor 独占，还需同时解决异线程申请与归还，单独增加远程归还队列不足以保证安全。

### 页回收与计量

Unix 后端通过匿名私有 `mmap` 提供数据区，管理对象和 Go 指针留在 Go 堆上。运行时读取页大小。Block 可以小于系统页，只有整页内的块均已空闲且没有在途 I/O 时才允许回收。回收期间将目标范围从可分配集合摘下，完成后再发布。若页大小为 16 KiB、块大小为 4 KiB，同一页的四块必须全部空闲。

Linux 上，`MADV_DONTNEED` 可用于释放冷页并保留地址映射，`MADV_FREE` 可用于允许内核延迟回收的场景。延迟回收的页面仍可能驻留。调用失败时保留原账目并记录错误。各平台分别实现映射、丢弃页和释放接口，不能直接套用 Linux 的回收假设。参见 [madvise(2)](https://man7.org/linux/man-pages/man2/madvise.2.html)。

分别统计映射容量、已借出块容量、缓存容量、排队有效字节、回收请求及失败次数。跨状态只记一次物理块占用，排队字节属于逻辑指标。全局额度建议按可使用的数据区容量保守限制，已归还物理页的地址优先复用。Go 的 [内存软限制](https://pkg.go.dev/runtime/debug#SetMemoryLimit) 不统计自行 `mmap` 的内存。结合进程 RSS 校验预算，不能仅靠 Go 堆统计或累计回收字节推算。

### 选型依据

前期在 Apple M1 Pro、darwin/arm64、Go 1.25.0 上做过隔离微基准，使用 `GOMAXPROCS=4`、4 KiB 块和 100 ms 自动校准。下表为五轮的中位数，单位 ns/op。池构造与预填充不计时。扫描基线只修正了搜索起点和地址偏移。FIFO 使用 87.5% 占用，每次先申请再归还最早借出的同等容量。

| 场景 | 扫描位图 | 非满组索引 | 按连续长度分桶 |
| --- | ---: | ---: | ---: |
| 1024 块，单块 FIFO | 41.88 | 27.98 | 27.98 |
| 8192 块，单块 FIFO | 74.71 | 28.43 | 28.39 |
| 8192 块，另拷贝 4 KiB | 176.40 | 136.10 | 140.20 |
| 8192 块，交替空闲，连续两块申请失败 | 4530.00 | 174.60 | 13.83 |

分组方案的单块路径简单，分段写又允许拆分请求，故优先验证该方案。若主要成本来自连续多块搜索，再比较按长度分桶。以上数据只用于算法选型，未覆盖映射、事件循环或真实连接。

## 6. 后端选择与平台差异

只有连接归属、回调顺序、发送顺序和关闭行为对所有平台统一。就绪后端负责等待并更新读写兴趣，完成后端负责提交操作和处理完成结果。避免让 IOCP 模拟一次 `epoll_ctl` 对应一次 I/O。

| 平台 | 首选路径 | 回退与实现要点 |
| --- | --- | --- |
| Linux、Android | epoll LT | 本地模式接入时 ADD 一次，仅在切换写监听时 MOD。Worker 模式可选 LT 加 `EPOLLONESHOT`。可回退到 poll |
| macOS、iOS、已适配的 BSD | kqueue | `EVFILT_READ` 与 `EVFILT_WRITE` 分别维护，Worker 模式用 `EV_DISABLE` 和 `EV_ENABLE` 暂停和恢复读过滤器。可回退到 poll |
| Windows | IOCP | 每个 Reactor 关联独立完成端口并串行消费。显式选择 `Poll` 时使用 WSAPoll |
| 其他具有 poll 支持的平台 | poll | 每个 Reactor 复用连续的描述符数组和位置索引。无可用实现时返回明确的不支持错误 |

- **选择时机**。编译时按平台纳入可用实现。启动时 `Auto` 优先选择满足所需能力的原生后端。回退只针对实现缺失或能力不支持。资源耗尽、权限或配置错误直接返回。允许显式选择 poll 以运行同一套测试。显式指定不可用后端时返回错误，记录最终后端及回退原因。
- **就绪通知**。读写可同时就绪，后端与派发器都要保留组合标志。LT 允许本轮少读，后续仍能继续。可写条件长期成立时禁止空队列持续监听写。ET 不进入首版默认路径。参见 [epoll(7)](https://man7.org/linux/man-pages/man7/epoll.7.html)、[kqueue(2)](https://man.freebsd.org/cgi/man.cgi?query=kqueue&sektion=2) 和 [poll(2)](https://man7.org/linux/man-pages/man2/poll.2.html)。
- **完成通知**。Windows 的 `OnRead` 和 `OnData` 默认都使用 IOCP。[零长度 WSARecv](../poller_iocp.go) 只负责通知，字节留在套接字中供回调读取。回调结束后重新提交接收，即使只读了一部分也能继续收到通知。异步发送按连接保持顺序，在途数据计入积压预算，取消后仍需等完成通知才能归还缓冲。显式指定 `Poll` 可使用 [WSAPoll](https://learn.microsoft.com/en-us/windows/win32/api/winsock2/nf-winsock2-wsapoll)。参见 [端口关联](https://learn.microsoft.com/en-us/windows/win32/api/ioapiset/nf-ioapiset-createiocompletionport) 和 [WSASend](https://learn.microsoft.com/en-us/windows/win32/api/winsock2/nf-winsock2-wsasend)。
- **适配范围**。除 Poller 外，还要覆盖 Listener、Socket 读写与关闭、唤醒和页管理。Go 的 [构建约束](https://pkg.go.dev/cmd/go#hdr-Build_constraints) 允许 Android 匹配 Linux，iOS 匹配 Darwin。交叉编译只能证明源码可构建，平台声明需要原生运行测试。

[epoll](../poller_epoll.go)、[kqueue](../poller_kqueue.go)、[poll](../poller.go)、[IOCP](../poller_iocp.go) 和 [WSAPoll](../poller_windows.go) 均有原生回环测试，实测范围见[预览版记录](preview.md)。

## 7. 旧接口迁移与 LittleRPC 接入

先保持 ddio 可以独立构建和测试。预览版将[适配代码](../integration/littlerpc/)放在独立 Go 模块，便于合入 LittleRPC 的 `plugins/ddio` 前验证互通，由插件依赖 ddio。协议、编解码、业务协程池和请求生命周期都留给上层。

| 旧版用法 | 当前用法 |
| --- | --- |
| `ConnectionEventHandler.OnInit`、`ConnConfig` | Engine 启动前确定参数，单条连接初始化放在 `OnOpen` |
| `OnData(*TCPConn)` 配合 `TakeReadBytes` | 用 `OnData(conn, data)` 借用字节，或用 `OnRead(conn)` 自读 |
| `OnDataNBlock`、`Next`、`RegisterAfterHandler` | 分帧与后续读取由 Reader、Parser 控制 |
| `WriteBytes`、`TakeWriteBuffer` | 改用返回 `(n, error)` 的 `Write`，队列保持私有 |
| `Addr`、`SetDeadLine`、`SetTimeout` | 区分本地与远端地址，以 `time.Time` 表达截止时间 |
| 延迟关闭、分散的 `OnError` 和 `OnClose` | 连接终止统一走带原因的 `OnClose`，启动和监听错误由 Engine 返回或报告 |

现有 [HTTP 示例](../example/http-echo/main.go) 和 [pprof 示例](../example/http-echo-pprof/main.go) 随接口迁移。先明确兼容范围和版本策略，再决定旧方法的过渡期。不能让旧的延迟关闭注释继续描述新行为。

### LittleRPC 的验证顺序

1. 对照 `core/common/transport/transport.go` 实现 `ServerBuilder`、`ClientBuilder`、事件注册及 `ConnAdapter`。为 `ddio_tcp` 注册真实构造器，覆盖服务端监听、客户端 `NewConn`、启停和连接清理。先保留 `nbio_tcp` 默认值。
2. `SetSource/Source` 对应 Session。服务端在 `OnOpen` 绑定状态。客户端目前在 `NewConn` 返回后才调用 `SetSource`，适配器应协调初始化与首次派发，避免早到数据或关闭通知先于状态绑定。测试立即响应和立即断开的对端。
3. 默认推送模式走 `OnData → OnMessage`。启用 `WithMessageParserOnRead()` 时走 `OnRead → DefaultReader → ParseOnReader`，数据直接进入 Parser 缓冲。当前服务端会同时注册两个回调，适配器须优先派发 `OnRead`，同一批数据只能解析一次。核对 `core/common/msgparser/msgparser.go` 中当前的 `readPtr++`，用一次读入多个字节的测试验证实际累计字节数。相关修复在 LittleRPC 仓库独立完成。
4. 客户端只发一个请求，读回调返回后才允许任务池写响应。让首次发送遇到 `EAGAIN`，`Write` 返回后立刻复用输入切片，验证无新请求时对端仍收到完整响应。并发 RPC 可按不同顺序完成，传输层保证每次写入的字节不被穿插。
5. 分别验证 nbio 客户端对 ddio 服务端、ddio 客户端对 nbio 服务端、双端 ddio。与双端 nbio 基线比较后再决定默认切换，保留显式选择旧后端的路径。

## 8. 实施与验收

先通过每一阶段的退出条件，再依赖该阶段继续开发。下表中的文件用于定位现状，允许在实现中调整包和文件结构。

| 顺序 | 工作范围 | 完成条件 |
| --- | --- | --- |
| 1. 固化行为 | [现有测试](../engine_test.go)、[池测试](../pool_test.go)、系统调用替身 | 有确定性用例复现活跃缓冲重叠、首块无法复用、64 块归还后容量不足、短写丢尾和回调结束后无法发送。各用例有超时和字节断言 |
| 2. 建立连接模型 | [Engine](../engine.go)、[监听派发](../dispatcher_listener.go)、[连接派发](../dispatcher_connection.go)、[Conn](../conn.go)、[定时器](../timer_heap.go) | 同一连接跨事件保持身份。Accept、Dial、读回调、截止时间更新、关闭和失败回滚均可测。实现 poll 参考路径与唤醒 |
| 3. 实现有序写与内存池 | [流式连接](../conn_stream.go)、[写队列内存池](../pool.go)、[Socket 操作](../internal/socket/) | 通过第 4 节字节核算和监听转换表，完成跨线程写、分段回收、预算控制及页回收。业务线程写入无需等待下一次读事件 |
| 4. 接入原生后端 | [epoll](../poller_epoll.go)、[kqueue](../poller_kqueue.go)、[IOCP](../poller_iocp.go)、平台 Listener | Linux LT 和 macOS kqueue 先与 poll 跑通同套就绪测试。Windows 分别覆盖 WSAPoll 和 IOCP 完成测试，未完成的平台单独标注 |
| 5. 验证容量和集成 | 最小 TCP 压测服务、LittleRPC 插件、示例 | 独立交付 C1M 记录与 RPC 对照报告。切换 LittleRPC 默认值只依据其兼容性和性能验证 |

### 正确性回归清单

- [ ] 读路径覆盖只注册 `OnRead`、只注册 `OnData`、同时注册、短读、连续多次就绪、数据与 EOF 同时到达。验证跨连接复用读缓冲时，已排队的响应内容不变。
- [ ] 写路径逐项验证第 4 节示例，另测连续四次部分写、首次即 `EAGAIN`、`EINTR`、零进展、负返回值、永久错误和超出向量上限的旧队列。对端收到的完整字节流与写入序列一致。
- [ ] 分别构造最终积压量为上限减一、恰好等于上限、上限加一的三组输入。仅第一组保留连接。全局池不足、注册失败和主动关闭分别校验返回值、关闭原因与释放次数。
- [ ] 用屏障交错执行追加、Flush、撤销写监听、关闭和 FD 复用。验证没有丢唤醒、空队列持续可写、重复关闭、回调重入死锁或旧事件写入新连接。
- [ ] 覆盖池耗尽、任意顺序归还、跨线程借还、空闲 Span 调剂、页内仍有活跃块、在途操作取消。引擎停止后，池借出量、映射和连接表回到应有基线。
- [ ] 跑 `go test ./...` 和受支持平台上的 `go test -race ./...`。针对每个后端强制选型，另测自动回退、资源耗尽、启动中途失败以及空闲时唤醒停止。性能数据使用未启用 race 的构建。

### C1M 的复现协议

建议第一轮使用 Linux、epoll LT、明文 TCP 和独立压测端。每次记录 Go 版本、CPU、内核、页大小、Reactor 数、池与队列上限、消息大小、每秒往返次数、测试时长和连接失败数。下面的流量参数是可复现的起点。

| 场景 | 建议操作 | 观察与判定 |
| --- | --- | --- |
| 建连与空闲 | 分批建满 100 万条，核对两端连接数并空闲 5 分钟 | 报告空载基线、每增加 10 万条连接的 RSS 增量和建连峰值 |
| 固定活跃集 | 其中 5,000 条各每秒一次 64 B 回显，错峰运行 10 分钟 | 维持总连接数，检查回显内容、错误、延迟和 RSS |
| 轮换活跃集 | 每秒换一组 5,000 条，共 200 组，重复多轮后回到空闲 | 覆盖每条连接，检查借出块和缓存是否随历史活跃连接数持续增长 |
| 慢读与连接更替 | 单独运行慢读、暂停读取、断连重建，再恢复正常负载 | 校验积压上限、预期关闭原因、资源回收和其余连接的服务质量，区分预期断开与异常丢失 |

前三项在同一服务进程连续执行，期间峰值均须满足第 1 节上限。以 Linux [进程内存统计](https://www.kernel.org/doc/html/latest/filesystems/proc.html) 中的 `VmHWM` 记录峰值，定期采集 `smaps_rollup` 的 `Rss` 交叉核对，统一换算成字节。另报 GC 暂停、堆和栈、映射页、写积压总量、事件修改次数、预写成功比例。禁止靠提前丢连接或只统计 GC 后存活堆来达标。

RPC 对照试验保持硬件、连接数、并发度、请求和响应大小、编解码、预热与计时窗口一致。分别报告小包直写、大包分段、慢读和异步回写结果。吞吐提升必须同时报告错误率和尾延迟。

### 实现前仍需定值的参数

首版保留四次预写这一基准。通过对照试验决定是否开放次数配置，以及 Reactor 默认数量、每轮读写预算、读缓冲大小、块与 Span 粒度、缓存水位、全局池预算、单连接积压默认上限和 RPC 性能门槛。参数调整不得改变字节顺序、缓冲所有权、达到上限即关闭和一次关闭回调的约定。

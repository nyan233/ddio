# 本地 TCP C1M

从仓库根目录执行。Linux 和 Windows 均需同时指定 `c1m` 构建标签和 `DDIO_C1M`。GitHub Actions 不运行这些测试。

| 模式 | 连接数 | 每秒活跃数 | 空闲 | 固定活跃集 | 轮换 |
| --- | ---: | ---: | ---: | ---: | ---: |
| `smoke` | 2,000 | 500 | 1 秒 | 2 轮 | 1 遍 |
| `sample` | 由 `DDIO_CONNECTIONS` 指定 | 5,000 | 30 秒 | 30 轮 | 1 遍 |
| `full` | 1,000,000 | 5,000 | 300 秒 | 600 轮 | 2 遍 |

服务端和客户端是两个进程。服务端用 4 个 Reactor，默认用 `OnData` 回显。设置 `DDIO_C1M_READ=OnRead` 可改测自读回调，每次从共享池借一块 16 KiB 缓冲。两种模式都检查自动选择的后端在 Linux 上为 epoll，在 Windows 上为 IOCP。

用 `DDIO_C1M_WORKERS` 设置整个 Engine 共享的 Worker 数量，默认 0 代表本地处理。非零值仅适用于 `OnData`。Linux 上可再设 `DDIO_C1M_ONESHOT=true`，让 epoll 在派发后自动暂停通知。关闭时会核对所有连接的 `OnClose` 次数，并检查就绪队列和待派发列表已清空。

`sample` 的目标数须为 5,000 的倍数，最多 1,000,000。`sample` 和 `full` 使用 128 个监听端口。每轮约一秒，每条活跃连接错峰发送 64 B 并核对连接序号、轮次和完整回显。每遍轮换覆盖全部连接。结束时核对关闭回调总数和剩余连接数。

容量测试和命令行示例都显式关闭两端的 TCP 保活。百万连接在相近时刻发出保活探测会给回环接收队列带来额外压力。这里仅测量空闲连接和指定活跃集的业务流量。实际部署若关闭保活，需另行考虑失联检测。

## Windows

在 PowerShell 中先做小规模测试。原生客户端显式绑定多个 `127.x.x.x` 回环地址和 20000–44999 范围内的源端口，跳过占用或受限端口。

```powershell
$env:DDIO_C1M = 'smoke'
$env:DDIO_C1M_READ = 'OnRead'
go test -tags=c1m -run '^TestC1M$' -count=1 -v -timeout=1m ./example/capacity
```

也可在默认的 WSL 2 发行版中单独启动 Linux 压测客户端。下例使用 WSL 的 NAT 网络，Windows 服务端仅监听 WSL 虚拟网卡的私有 IPv4 地址。客户端需要 `prlimit`，文件描述符硬上限需容纳全部连接和额外的 256 个描述符。请先确认 WSL 连接跟踪、虚拟网络及整机内存有足够余量。测试程序不会改动系统设置。

```powershell
$client = Join-Path $env:TEMP ('ddio-load-' + [guid]::NewGuid().ToString('N') + '.test')
$env:GOOS = 'linux'
go test -tags=c1m -c -o $client ./example/capacity
$env:GOOS = 'windows'
$env:DDIO_WSL_CLIENT = wsl.exe --exec wslpath -u $client
$env:DDIO_C1M = 'sample'
$env:DDIO_C1M_READ = 'OnRead'
$env:DDIO_CONNECTIONS = '100000'
go test -tags=c1m -run '^TestC1M$' -count=1 -v -timeout=40m ./example/capacity
```

清空 `DDIO_WSL_CLIENT` 即可切回原生回环。选择 `full` 时使用固定的百万连接验收参数。Windows 测试会检查可用物理内存和剩余提交额度。任一低于 2 GiB 时终止。`sample` 在建连阶段低于 2.5 GiB 时会尝试按已建立的完整活跃组继续采样，未达到目标仍判失败。

如果连续建连时出现超时，可设置 `$env:DDIO_C1M_HALF_IDLE = '300'`，让客户端在建立一半连接后空闲 300 秒，再继续建连。默认不暂停。暂停期间仍检查连接数和进程内存，CPU 日志中的 `first-ramp`、`halfway-idle` 和 `ramp` 分别记录前半程建连、中途空闲和后半程建连。

## Linux

```sh
DDIO_C1M=smoke go test -tags=c1m -run '^TestC1M$' -count=1 -v -timeout=1m ./example/capacity
```

下面的样本使用 4 个 Worker 和 10 万条连接。去掉 `DDIO_C1M_ONESHOT` 可以比较普通 LT，继续去掉 `DDIO_C1M_WORKERS` 可以比较本地处理。文件描述符硬上限需至少为 100256。

```sh
(
  ulimit -Sn 100256 &&
  DDIO_C1M=sample DDIO_CONNECTIONS=100000 DDIO_C1M_WORKERS=4 DDIO_C1M_ONESHOT=true \
    go test -tags=c1m -run '^TestC1M$' -count=1 -v -timeout=5m ./example/capacity
)
```

完整版需为两个进程各预留至少 1,000,256 个文件描述符，另需足够的系统文件表、epoll 监听额度和内核内存。请使用空闲的本地环境，先检查 `ulimit -Hn`、`/proc/sys/fs/epoll/max_user_watches` 和可用内存。以下命令仅在硬上限允许时调整子 shell 的软上限。

```sh
(
  ulimit -Sn 1048576 &&
  DDIO_C1M=full go test -tags=c1m -run '^TestC1M$' -count=1 -v -timeout=40m ./example/capacity
)
```

## macOS 上的本地 Linux 虚拟机

可用 [Lima 配置](c1m.yml) 创建独立虚拟机，分配 4 个 CPU、13 GiB 内存。编译时选择与虚拟机一致的架构。以下示例在虚拟机内新建仅含回环接口的网络命名空间，设置进程级文件描述符上限，然后降权运行压测。无需调整宿主机内核参数。

```sh
limactl start --tty=false --name ddio-load example/capacity/c1m.yml
bin=$(mktemp -d)/capacity.test
CGO_ENABLED=0 GOOS=linux GOARCH="$(go env GOARCH)" go test -tags=c1m -c -o "$bin" ./example/capacity
limactl shell --workdir=/tmp ddio-load -- sh -c 'cat > ./capacity.test && chmod 700 ./capacity.test' < "$bin"
limactl shell --workdir=/tmp ddio-load -- sudo -n unshare --net sh -ec '
  ip link set lo up
  ulimit -n 1048576
  exec setpriv --reuid="$SUDO_UID" --regid="$SUDO_GID" --clear-groups --no-new-privs \
    env DDIO_C1M=full ./capacity.test -test.run "^TestC1M$" -test.v -test.timeout=40m
'
limactl stop ddio-load
```

## 判定

`C1M_READY` 记录进入空闲阶段时的连接数。以最终的 `C1M_RESULT` 和测试退出码为准。完整版应有 5,000,000 次正确回显，测试期间无提前关闭或引擎错误。`worst_round_p99` 取各轮客户端往返 P99 的最大值。慢读和积压单独由根模块测试覆盖。

服务端从建连到恢复空闲的驻留内存峰值需 ≤ 1,000,000,000 字节。预算包含 Go 运行时和实际驻留的映射页，排除客户端进程与内核套接字。Linux 取 `/proc/self/status` 的 `VmHWM` 和 `smaps_rollup` 的 `Rss` 两者最大值。Windows 通过 [GetProcessMemoryInfo](https://learn.microsoft.com/en-us/windows/win32/api/psapi/ns-psapi-process_memory_counters_ex) 记录当前和峰值工作集，另报私有提交量 `private_bytes`。

`CPU phase` 按建连、空闲、固定活跃和轮换活跃四个阶段统计服务端进程的用户态与内核态 CPU 时间。Linux 使用 `getrusage`，Windows 使用 [GetProcessTimes](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-getprocesstimes)。`cores` 为该阶段 CPU 时间除以实际经过时间，`machine_pct` 为平均占用核数除以逻辑 CPU 数再乘以 100。

## HTTP 服务短测

[HTTP 容量用例](http_linux_test.go) 只在 Linux 上通过 `c1m` 标签和 `DDIO_HTTP_CONNECTIONS` 显式启用。HTTP 服务启用反向代理，独占子进程，使用 4 个 Reactor、128 个监听端口，关闭下游 TCP keepalive，最多保留 256 个空闲上游。客户端和标准库 HTTP 上游都在父进程里。测试只检查服务端进程的 RSS，排除客户端、上游和内核套接字。

```sh
DDIO_HTTP_CONNECTIONS=5000 go test -tags=c1m ./example/capacity \
  -run '^TestHTTPCapacity$' -v -count=1 -timeout=15m
```

可按 5,000 的倍数逐步增至 1,000,000。百万连接建议使用前文的独立 Linux 虚拟机和回环网络命名空间，文件描述符上限使用 1,048,576，预留上游和监听套接字的空间。跨平台编译可复用前文的 `go test -tags=c1m -c` 命令，运行时换成以下参数。

```sh
DDIO_HTTP_CONNECTIONS=1000000 ./capacity.test \
  -test.run '^TestHTTPCapacity$' -test.v -test.timeout=15m
```

下游全部建连后先空闲 2 秒，此时要求上游拨号数为零。随后运行 6 轮，每轮选 5,000 条下游连接，在约 1 秒内错峰发出 GET，检查 200 状态码和带连接编号、轮次的 64 B 响应。前 5 轮复用固定活跃集，最后一轮换一组连接。每轮独立计算客户端往返时间 P99。服务端在建连和请求阶段采样 `smaps_rollup` 的 RSS 以及 `VmHWM`，任一超过十进制 1 GB 会判失败。该短测没有让每条连接都发送请求，也不覆盖大 Body 持续积压。

2026-12-23，Go 1.25.0，Linux ARM64 虚拟机，4 vCPU、13 GiB、epoll LT。以下为接口调整前同一服务端二进制的两次 100 万连接短测，测量的是反向代理路径。每次 30,000 个响应都通过校验，全部上游拨号都发生在第一轮。后五轮的上下界取各轮 P99 的最小值和最大值。

| 运行条件 | 峰值 RSS | 上游拨号 | 复用请求 | 首轮 P99 | 后五轮 P99 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 默认运行 | 366.02 MiB | 1,393 | 28,607 | 798.57 ms | 0.44–1.47 ms |
| 启用 `GODEBUG=gctrace=1` 复测 | 344.72 MiB | 81 | 29,919 | 13.37 ms | 0.38–0.54 ms |

首轮延迟波动较大。复测未重现接近 800 ms 的峰值，暂时不能确认原因。`MaxIdleConns` 仅限制空闲池，冷启动时可以同时建立更多上游连接。部署前应按真实的上游延迟和流量突发程度另测。

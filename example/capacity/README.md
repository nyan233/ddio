# 本地 TCP C1M

从仓库根目录执行。容量测试仅在 Linux 下启用，需同时指定 `c1m` 构建标签和 `DDIO_C1M`。GitHub Actions 不运行这些测试。

| 模式 | 连接数 | 每秒活跃数 | 空闲 | 固定活跃集 | 轮换 |
| --- | ---: | ---: | ---: | ---: | ---: |
| `smoke` | 2,000 | 500 | 1 秒 | 2 轮 | 1 遍 |
| `full` | 1,000,000 | 5,000 | 300 秒 | 600 轮 | 2 遍 |

服务端和客户端是两个进程。服务端用 4 个 Reactor 和 epoll LT，客户端分批连接同机回环地址。完整版使用 128 个监听端口，分散源端口占用。每轮约一秒，每条活跃连接错峰发送 64 B 并核对连接序号、轮次和完整回显。两次轮换共 400 轮，覆盖全部连接。测试结束时核对关闭回调总数和剩余连接数。

容量测试和命令行示例都显式关闭两端的 TCP 保活。百万连接在相近时刻发出保活探测会给回环接收队列带来额外压力。这里仅测量空闲连接和指定活跃集的业务流量。实际部署若关闭保活，需另行考虑失联检测。

## Linux

```sh
DDIO_C1M=smoke go test -tags=c1m -run '^TestC1M$' -count=1 -v -timeout=1m ./example/capacity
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

`C1M_READY` 表示完成建连。以最终的 `C1M_RESULT` 和测试退出码为准。完整版应有 5,000,000 次正确回显，测试期间无提前关闭或引擎错误。服务端用 `/proc/self/status` 的 `VmHWM` 和 `smaps_rollup` 的 `Rss` 记录建连至回到空闲期间的峰值，取两者最大值，必须 ≤ 1,000,000,000 字节。预算包含 Go 运行时和实际驻留的映射页，排除客户端进程与内核套接字。`worst_round_p99` 取各轮客户端往返 P99 的最大值。慢读和积压单独由根模块测试覆盖。

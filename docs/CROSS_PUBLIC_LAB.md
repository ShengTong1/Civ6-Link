# CivLink 跨公网复测

A 线用 EasyTier 私有 QUIC Hub 和 Linux 虚拟网卡。B 线用 Go 的 ICV6 模拟房主和客机，支持公网地址直连、CVLR 纯中继和带 STUN 的 Bridge 直连。全部数据均由工具生成，可用云端 Linux 与家庭网络 Windows 或 WSL2 复测。

## 构建

在工作树的 PowerShell 中设置 `$go` 为可用的 Go 可执行文件，创建仓库外的 `$lab` 目录。Linux 构建目标为 amd64。

```powershell
$env:GOFLAGS = '-mod=vendor'
$env:GOPROXY = 'off'
& $go build -o "$lab/bridgewanlab.exe" ./cmd/bridgewanlab
$env:GOOS = 'linux'
$env:GOARCH = 'amd64'
$env:CGO_ENABLED = '0'
& $go build -o "$lab/bridgewanlab" ./cmd/bridgewanlab
& $go build -o "$lab/civlink-relay-lab" ./cmd/civlink-relay
& $go build -o "$lab/netlab" ./cmd/netlab
& $go build -o "$lab/wanlab" ./cmd/wanlab
Remove-Item Env:GOOS,Env:GOARCH,Env:CGO_ENABLED
```

在云端新建专用的 `/tmp/civlink-wanlab`，通过 SCP 将四个 Linux 程序复制到该目录并赋予执行权限。WSL2 也需要 `netlab`、`wanlab` 和与 Hub 匹配的 EasyTier Linux 二进制。可以从已授权的云机目录复制同一版 `easytier-core` 和 `easytier-cli`。以下用 `/tmp/civlink-wanlab` 表示两端各自的实验目录。Windows 端应在 `$lab` 中运行本地实验。

## A1 与 A2

两端需要可用的 `/dev/net/tun`，以及创建 `CivLink2` 网卡所需的权限。先确认实验座位 1、2 空闲，实验机上的 `CivLink2` 和 UDP/TCP 监听端口未被其他测试占用。确保生产 Hub 的 UDP 34837 可访问。

在 PowerShell 生成一个新的实验凭据 ID。各终端使用同一个 ID，并将凭据 JSON 原样传入 `netlab` 的标准输入。测试序列仅签发与撤销这个短期凭据。

```powershell
$id = [guid]::NewGuid().ToString()
$cli = '/usr/local/lib/civlink-hub/easytier-cli -p 127.0.0.1:34838'
$invite = ssh yunjie "$cli -o json credential generate --ttl 900 --reusable true --credential-id $id"
```

以下两条分别在两个 PowerShell 终端前台运行。第二个终端可用同一个 `$id` 再取一次实验凭据。阻塞运行的命令应保持前台，完成后结束对应的测试客户端。

```powershell
$invite | ssh yunjie 'timeout -k 3 180 /tmp/civlink-wanlab/netlab /usr/local/lib/civlink-hub/easytier-core 43.155.178.217 1'
$invite | wsl -d Ubuntu -- timeout -k 3 180 /tmp/civlink-wanlab/netlab /tmp/civlink-wanlab/easytier-core 43.155.178.217 2
```

双方 `easytier-cli -p 127.0.0.1:34839 peer` 查到两个座位后，云端先运行 `/tmp/civlink-wanlab/wanlab host 2`。看到 `READY` 后，家庭端运行 `wsl -d Ubuntu -- /tmp/civlink-wanlab/wanlab client 1`。前后各运行 `peer` 和 `ip -s link show CivLink2`，保存座位路径和流量计数。测试进程会分别在 UDP 62900、62056 上执行两种广播发现及 200 次会话往返。

A2 先结束本轮的两个 EasyTier 测试进程，再用同一凭据和座位重启。给两个 `netlab` 以及两个 `wanlab` 命令追加位置参数前的 `-p2p -stun 43.155.178.217:3478`。`netlab` 用桌面端共用逻辑应用 M1 配置，`wanlab` 的标志记录本轮配置。两种配置都保持客户端 `--disable-relay-data true`。待路由收敛后记录 `peer`，双方对方座位显示 `p2p` 和 `udp` 才算观测到 UDP 直连，且应核对测量期间直连计数是否增长。完成后清理两个临时测试进程，再执行：

```powershell
ssh yunjie "$cli credential revoke $id"
Remove-Variable invite
```

### 判定 A2 的 MTU 问题

即使测量前后均看到 `p2p` 和 `udp`，业务仍可能走 QUIC Hub。对照双方测量前后的会话对端与 Hub 收发字节数。若只有 Hub 计数随业务量增长，该轮按中继记录。

同时记录 `ip link show eth0`、`ip -s link show CivLink2` 和两侧的 `easytier-cli -p 127.0.0.1:34839 acl stats`。抓包只看报文头，在底层网卡比较 IPv4 长度、MF 位和片偏移，在 TUN 上核对内层分片与收发。家庭 WSL2 至腾讯云的复测里，EasyTier 2.7.2 的加密 UDP 直连在内层 IPv4 包上增加 80 字节。对 1280 字节 UDP 应用载荷，内层 IPv4 共 1308 字节，外层 IPv4 共 1388 字节。WSL2 的 1280 MTU 把它拆成 1276 和 132 字节两片，云端 TUN 未收到对应报文。1104 字节 UDP 载荷的外层 IPv4 长 1212 字节。

`--mtu` 控制 TUN。在这个配置下，`--mtu 1200` 实际把 TUN MTU 设为 1172。它消除了这批探针的外层分片，但 1280 字节档仍需内层 IPv4 分片，EasyTier 2.7.2 的入站 UDP 白名单会丢弃部分尾片。复测直连仅 175/200，其中 1280 字节档 15/40。保留端口白名单；用于对局时关闭 P2P 回到 QUIC 中继。在这条 IPv4 路径上，1172 字节应用 UDP 载荷是按观测开销算出的外层不分片上限，其他路径需按实测 MTU 与封装重新计算。

## B1 公网 ICV6 直连

云端选一个允许公网入站的空闲 UDP 端口。房主监听以下测试地址，使用两端约定的本次实验编号：

```bash
/tmp/civlink-wanlab/bridgewanlab -role host -direct 0.0.0.0:34810 -room 284122801 -guests 1
```

Windows 端运行：

```powershell
& "$lab/bridgewanlab.exe" -role guest -direct 43.155.178.217:34810 -room 284122801 -guests 1
```

客机主动连接公网房主并通过 NAT 收到应答。这组不需要 Bridge 和中继，覆盖 ICV6 Join、HostVIP 数据应答与模拟房主发包。直连模式的房主发现套接字只监听回环，因此本组只测会话。客机退出后给房主测试进程发送 SIGTERM 以输出最终计数。

## B2 公网 Bridge 纯中继

云端房主使用生产 CVLR 的 UDP 34800。客机运行在家庭网络。使用新的 `-room` 值避免与其他实验冲突。云端 shell：

```bash
set -a
. /etc/civlink-relay/relay.env
set +a
exec /tmp/civlink-wanlab/bridgewanlab -role host -relay 43.155.178.217:34800 -room 284122802 -guests 2
```

Windows 端通过同一授权 SSH 别名在内存中传入环境变量：

```powershell
$env:CIVLINK_RELAY_TOKEN = ssh yunjie 'set -a; . /etc/civlink-relay/relay.env; printf %s "$CIVLINK_RELAY_TOKEN"'
try {
    & "$lab/bridgewanlab.exe" -role guest -relay 43.155.178.217:34800 -room 284122802 -guests 2
} finally {
    Remove-Item Env:CIVLINK_RELAY_TOKEN
}
```

保持命令跟踪关闭。两端可保存程序的 stdout 和 stderr，凭据只经环境变量传入。每个客机使用自己的 Bridge、数据端口和四连发现端口，并发送 200 次会话请求。各客机收到四个带对应返回端口和房间标签的发现应答，以及房主显式扇出的一份应用广播。工具核验房主每客机回环端点、发现响应数、会话源与载荷、重复、串包和路径计数。两个客机共用一台 Windows 主机及其 NAT。完成后给云端房主测试进程发送 SIGTERM，收集最终计数。

公网客机与本机 `bridgelab` 和 `core/bridge/simlab` 回归都使用 46300 等回环端口，请在测试结束后再跑本机回归。

## B2 STUN、打洞与临时中继断开

先确认家庭端对云端 UDP 3478 的 STUN Binding Request 能收到正确事务 ID 的回应。临时 CVLR 与生产服务使用不同监听端口。示例要求 UDP 34810 和房主 Bridge 的 UDP 34811 可从家庭端到达。云端在专用测试目录启动一个前台临时进程并记录它自己的 PID：

```bash
set -a
. /etc/civlink-relay/relay.env
set +a
echo $$ > /tmp/civlink-wanlab/relay.pid
exec /tmp/civlink-wanlab/civlink-relay-lab -relay-bind 0.0.0.0:34810 -stun-bind off
```

等临时实例输出 `listening`。按 B2 的方式传入凭据，替换两端命令的参数：

```text
云端房主 -role host -relay 43.155.178.217:34810 -stun 43.155.178.217:3478 -wan-bind 0.0.0.0:34811 -room 284122813 -guests 1 -samples 300
Windows 客机 -role guest -relay 43.155.178.217:34810 -stun 43.155.178.217:3478 -require-direct -room 284122813 -guests 1 -samples 300
```

客机先输出 `DIRECT_READY` 及 STUN 映射，之后输出 `MEASURE` 并连续发送带时间戳的样本。另开云端会话，在会话发送期间验证记录的 PID 指向本次临时程序后发送 SIGTERM，记录时间和监听端口释放：

```bash
read -r relay_pid < /tmp/civlink-wanlab/relay.pid
test "$(readlink "/proc/$relay_pid/exe")" = /tmp/civlink-wanlab/civlink-relay-lab &&
  date -u +%FT%T.%NZ && kill -TERM "$relay_pid"
ss -Hlun 'sport = :34810'
```

对比中继退出前后的应答与时间间隔。`sample` 的 `sent` 加 `rtt` 得到客户端收到应答的时间。检查断开期间最大应答间隔、丢包，以及测量期 `measurement_direct_delta` 大于零、`measurement_relay_delta` 等于零。房主退出后也应看到直连和 STUN 计数。此场景衡量已建立的直连在中继关闭期间的连续性，A 线与生产 CVLR 服务保持运行。

## 口径

P50 使用排序后较低的中位样本，P95 使用最近秩。实验请求不重发。会话丢包按请求未获得有效应答计算，独立于 QUIC 自身的重传机制。B2 应用载荷字节不含 ICV6、内层分片、CVLR、UDP/IP 报头及心跳。Bridge 路径计数统计外层数据帧，包含协议控制数据和分片，不能直接当作会话往返次数。日志中的 STUN 映射属于实验端点网络信息，分享前可按需要脱敏。

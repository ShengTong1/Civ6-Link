# CivLink 跨公网复测

使用 Go 的 ICV6 模拟房主和客机测试公网地址直连、CVLR 纯中继及带 STUN 的 Bridge 直连。全部数据均由工具生成，可用云端 Linux 与家庭网络 Windows 复测。生产 CVLR 默认独立监听 UDP 34800，STUN 默认独立监听 UDP 3478。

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
$env:GOOS = 'windows'
```

在云端新建专用的 `/tmp/civlink-wanlab`，将两个 Linux 程序复制到该目录并赋予执行权限。Windows 端在 `$lab` 中运行客机。生产中继和 STUN 的部署见 [服务端部署](SERVER_DEPLOY.md)。

## 公网 ICV6 直连

云端选一个允许公网入站的空闲 UDP 端口。房主监听以下测试地址，使用两端约定的本次实验编号：

```bash
/tmp/civlink-wanlab/bridgewanlab -role host -direct 0.0.0.0:34810 -room 284122801 -guests 1
```

Windows 端运行：

```powershell
& "$lab/bridgewanlab.exe" -role guest -direct 43.155.178.217:34810 -room 284122801 -guests 1
```

客机主动连接公网房主并通过 NAT 收到应答。这组不需要 Bridge 和中继，覆盖 ICV6 Join、HostVIP 数据应答与模拟房主发包。直连模式的房主发现套接字只监听回环，因此本组只测会话。客机退出后给房主测试进程发送 SIGTERM 以输出最终计数。

## 公网 Bridge 纯中继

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

## STUN、打洞与临时中继断开

先确认家庭端对云端 UDP 3478 的 STUN Binding Request 能收到正确事务 ID 的回应。临时 CVLR 与生产服务使用不同监听端口。示例要求 UDP 34810 和房主 Bridge 的 UDP 34811 可从家庭端到达。云端在专用测试目录启动一个前台临时进程并记录它自己的 PID：

```bash
set -a
. /etc/civlink-relay/relay.env
set +a
echo $$ > /tmp/civlink-wanlab/relay.pid
exec /tmp/civlink-wanlab/civlink-relay-lab -relay-bind 0.0.0.0:34810 -stun-bind off
```

等临时实例输出 `listening`。按公网 Bridge 纯中继一节的方式传入凭据，替换两端命令的参数：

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

对比中继退出前后的应答与时间间隔。`sample` 的 `sent` 加 `rtt` 得到客户端收到应答的时间。检查断开期间最大应答间隔、丢包，以及测量期 `measurement_direct_delta` 大于零、`measurement_relay_delta` 等于零。房主退出后也应看到直连和 STUN 计数。此场景衡量已建立的直连在中继关闭期间的连续性，生产 CVLR 服务保持运行。

## 口径

P50 使用排序后较低的中位样本，P95 使用最近秩。实验请求不重发。会话丢包按请求未获得有效应答计算。Bridge 应用载荷字节不含 ICV6、内层分片、CVLR、UDP/IP 报头及心跳。Bridge 路径计数统计外层数据帧，包含协议控制数据和分片，不能直接当作会话往返次数。日志中的 STUN 映射属于实验端点网络信息，分享前可按需要脱敏。

# nicprobe

Windows 双机 UDP 诊断工具。两端使用同一个构建版本，选用空闲的测试端口，例如 `65123`。

```powershell
$env:GOFLAGS = '-mod=vendor'
$env:GOPROXY = 'off'
go build -o "$env:TEMP\nicprobe.exe" ./cmd/nicprobe
& "$env:TEMP\nicprobe.exe" list
```

在接收机上固定 LAN 地址并启动回显，然后在发送机上向该地址发送探针。将示例地址替换为各自实际的接口地址。

```powershell
# 接收机
nicprobe.exe echo -nic 192.168.31.176 -port 65123 -seconds 15

# 发送机
nicprobe.exe send -nic 192.168.31.59 -target 192.168.31.176:65123 -count 5 -timeout 1s -interval 100ms
```

- `-nic` 接受本机 IP、接口 GUID、别名或 `auto`。接口别名含空格时需加引号。`-bind IP:port` 可显式指定本地绑定地址；固定模式要求该地址属于所选网卡。
- `echo` 回显带探针协议标记的数据报。`listen` 记录同样的信息，无回显。两者记录探针来源 IP、端口、序号和退出计数。
- `send` 通过本地 UDP 端口发送带序号的探针，校验回包来源和载荷。`sent` 统计 UDP 写入成功的次数，`sendErrors` 单独记录写入错误。丢包率按 `sent` 计算，RTT 分位数按收到的有效回显计算。
- `auto` 由 Windows 选择出口。自动发送且未指定绑定 IP 时，`route` 行显示独立 UDP 套接字预测的源地址。实际来源以回显端的 `from` 为准。
- `stats` 来自 `PinnedConn.Stats()`。`dropped` 只统计应用拿到后过滤的数据报，`readErrs` 包括读超时。定时结束的监听端通常记录一次读超时。

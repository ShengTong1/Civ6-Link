# CivLink 2.0.3 测试范围

2026-12-28 · Windows x64 · Go 1.27.5 · 上游 v0.4.1，提交 26eb1cb47b6d0ecf301f29f55d5393d7289f01cc。

## 2.0.3 独立覆盖网

上游五份网络引擎和协议文件原样保留在 native/overlay。suite.cpp 采用上游网络测试和本地扩展。程序仅使用自身创建的回环端口，没有对外监听。运行包中的 overlay.txt 记录各组原始输出，selftest.txt 记录桌面调用结果。

| 场景 | 结果 |
| --- | --- |
| 协议、房主中继、直连回退与恢复、重入和 NAT 变更、广播分发、满房与版本、双栈 | 7 组，448 项检查通过，含额外的交付数量检查 |
| 8 端回环 | 1 组，566 项检查通过，1151 个 UDP 数据报 |
| 回退参数对照与稳定线路 | 1 组，442 项检查通过 |

8 端测试使用虚拟时钟和模拟地址。每个端点绑定独立的 127.0.0.1 临时 UDP 端口。覆盖网报文在本机收发、比对来源和逐字节核验后才交给模拟网络。8 个端点在 56 个方向各发送一份 1280 字节载荷，检查仅指定接收者收到一次，再检查最后一人退出、重入和虚拟地址保留。广播和双栈用例在模拟网络内运行。

双向直连在同一时刻中断，每 100 毫秒每个方向各发 1 包，持续 6 秒。默认保活 1000 毫秒、判定直连可疑的阈值 1200 毫秒，分别交付 49/60 和 48/60。实验组为 200 和 450 毫秒，交付 55/60 和 55/60。两组均在直连恢复后重新升为 P2P。实验组额外验证了单向固定延迟 10、75、150 毫秒三种场景，各 120 包，未观测到重复、乱序或缺失。更频繁的保活会增加开销，抖动、单向故障和真实公网效果仍待验证。该设置仅在自测生效。

玩家页的计数按兼容状态源原样显示，直连和中继可能包含同一数据的不同副本，本地丢弃计数不能推算端到端丢包率。CL2 路由通过本地节点数据与回归样本验证，本版未重新接入云节点。

## 2.0.2 实际跨公网验收

家庭网络的 WSL2 Ubuntu 与腾讯云 Ubuntu 位于不同网络，使用 EasyTier 2.7.2 通过私有 QUIC 节点中继。云端第二位模拟玩家和中继位于同一云主机，独立于家庭网络。两边均使用虚拟网卡。没有运行游戏。

模拟端 cmd/wanlab 将套接字限定在 CivLink2 上。使用合成房间请求发往 UDP 62900，分别测试子网定向广播和 255.255.255.255 广播，收到 1104 字节单播应答后核对内容。对局阶段用双方 UDP 62056 进行 200 次往返，轮换 32、96、512、1104、1280 字节，间隔约 50 毫秒，不补发丢失样本。

| 三轮交换模拟房主 | 定向发现 | 全网广播发现 | 会话往返 | 其中 1280 字节 |
| --- | --- | --- | --- | --- |
| 家庭网络发起 | 9/9 | 9/9 | 600/600 | 120/120 |
| 云端发起 | 9/9 | 9/9 | 600/600 | 120/120 |

六组的 RTT 中位数约为 250 至 253 毫秒，P95 约为 259 至 334 毫秒。没有观测到重复或载荷错误。通过代表指定模拟数据能够往返，不能据此预测两个家庭网络之间的性能。原始汇总见源码包 docs/wan-results.txt。

原始 UDP 中继在家庭端物理出口 MTU 为 1280 的测试条件下，大包曾出现 0/40。缩小两端虚拟网卡 MTU 后三轮仍有 26/1200 次往返未完成，其中 1280 字节载荷成功 214/240，详见 docs/wan-udp-baseline.txt。最终选择 QUIC，仍使用公网 UDP 34837，虚拟网卡实测 MTU 为 1352。QUIC 可能引入重传等待。

关闭全组后，已核实管理端凭据清空、两位旧玩家无法自动重连。换发凭据后，通过 cmd/netlab 与桌面端共用的参数生成逻辑重新入网，两个方向各追加 200/200 次会话往返，定向和全网广播合计 12/12。两组中位 RTT 分别为 270.54 和 270.22 毫秒，P95 分别为 275.75 和 274.82 毫秒。

另在普通权限的 Windows 上使用真实客户端组件进行无虚拟网卡的入网测试，验证本机管理发码、凭据读取、进程管理及 QUIC 连接。状态接口曾同时显示三个座位。已核验空缓存下载、文件哈希、组件配置、8 个主窗口页面和独立组网窗口。新旧凭据、虚拟地址和命令行参数均经过测试，未保留测试邀请。Windows 真实网卡创建与实际游戏收发未测。

## 既有 Windows 与 WSL2 同机双向实测

同一电脑上的 Windows 与 WSL2 Ubuntu 使用不同内核和 IPv4 地址，通过 WSL 虚拟交换机通信。未接入公网中继，没有修改防火墙或路由。开发用命令行程序和桌面端共用 core/lan。

| 最终版，交换角色各 5 轮 | 单播往返 | 其中 1280 字节 | 定向广播后收到单播应答 |
| --- | --- | --- | --- |
| Windows 发起，WSL2 应答 | 100/100 | 25/25 | 15/15 |
| WSL2 发起，Windows 应答 | 100/100 | 25/25 | 15/15 |

源码包 docs/wsl-results.txt 记录逐轮结果，WindowsHost=True 表示 Windows 端作为应答方。首次回应时间精确到 0.01 秒，显示 0.00 秒不代表没有延迟。测试的是助手专用端口 UDP 46286，未验证游戏使用的广播方式。

开发初期，Windows 新程序首次作为房主时，两轮分别仅得到 9/20 和 10/20 份单播回应，广播均 3/3。原因未确定。最终版先单独统计首次应答时间和尝试次数，最多尝试 16 次。成功才开始后续质量测量，各样本不重发。首次应答慢的问题仍可能出现。

另用开发用 Go overlay 驱动隐藏桌面窗口，替换自检入口并调用实际 UI 处理函数。Windows 界面当房主时，WSL2 端首次回应耗时 4.31 秒、尝试 12 次，随后单播 20/20、广播 3/3，停止后测试码清空。反向由 Windows 界面发起时首次尝试成功，单播 20/20、广播 3/3，验证测试结果写入匿名报告且未出现地址或测试码。两轮不计入上表。

### 双端复现

在 Windows 源码目录的 PowerShell 中运行以下命令。仅适用于 WSL2 Ubuntu 使用独立 NAT 子网的环境。脚本把测试码经标准输入传给客机，结束后关闭测试，不修改 WSL 配置。

~~~powershell
New-Item -ItemType Directory -Force build | Out-Null
$env:GOOS='windows'
$env:GOARCH='amd64'
$env:CGO_ENABLED='0'
go build -mod=vendor -buildvcs=false -o build/lancheck.exe ./cmd/lancheck
$env:GOOS='linux'
go build -mod=vendor -buildvcs=false -o build/lancheck-linux ./cmd/lancheck
$env:GOOS='windows'
./scripts/verify-wsl.ps1
./scripts/verify-wsl.ps1 -WindowsHost
~~~

## 其他覆盖

- Steam 大厅链接和加入码输入校验，拒绝其他游戏链接和额外命令参数。未触发实际的 Steam 调用。
- 双端检测的网段、错卡、自身地址、密钥错配、篡改、重复包、停止及过期释放、首次回应重试、取消、部分成功与匿名摘要。ICV6 检测增加错误回显时间戳和虚拟网卡选路回归。

- 桌面启动与八个标签页创建、输入清空、演示切换、匿名报告、结果过期。发布程序自动检查的输出见 smoke.txt。
- ICV6 短码和中文邀请回读。DNS 双栈结果采用受控输入，覆盖两种单栈失败及跨地址部分成功。IPv4、IPv6 回环应答分别使用实际本机 UDP 临时端口。
- 受控丢失首次请求、错误序号、后续正常回应、仅部分端口可用和恢复。只验证检测工具的重试和判断，不代表游戏线路恢复。
- 用测试进程自身的映射检查版本、结构大小、一致性、三名玩家、过期和恢复。不读取第三方进程内存。
- 七位远端玩家、14,400 个时间步的四小时加速回放，检查会话隔离、60 秒窗口、最多 40 条事件、线路变化与匿名化。没有实际运行四小时。
- 本机模拟覆盖 2、3、4、6、8 个端点，共 106 个方向，848 份定向数据和 18 份分发副本。载荷长度从 32 到 1280 字节。使用独立回环套接字逐条比对来源和内容，并检查残留数据。结果见 selftest.txt。此处的群发是显式分发，未验证真实游戏广播。

## 不在本轮验收范围

没有启动文明 VI、Steam、上游游戏程序或联机 DLL。已使用 WSL2 虚拟机和云主机。没有验证双家庭 NAT、两台 Windows 游戏电脑、Radmin 网络、游戏内发现与入局、第四人加入、房主迁移、存档、回合和真实长局。没有根据模拟结果推算真实联机成功率。

跨网模式依赖外部 EasyTier 组件与私有云节点。原客户端和上游源码原样留存。

## M0 / M1（并列双主轨与 P2P 实验开关）

M0：

- 首页与「开始联机」页并列展示路线 A（CL2 / EasyTier，免注入）与路线 B（injciv6 注入）；选择会保存到 `%LOCALAPPDATA%\CivLink\route.txt`。
- 互斥守卫（`ui/route.go`）：启动 A 前确认 `hookdll64.dll` 未在内核/游戏进程中（快照 `DllState` 或注入器 `status`）；启动 B 前确认 `easytier-core.exe` 不在运行、Wintun 虚拟网卡未安装。被阻止时给出具名原因。
- 「开始联机」注入区接入 `core/ipc` 的只读快照，显示 `DllState`、`PatchSummary`（NetIntro / ENet / 广播中继 AOB 命中或未命中）与对端线路（P2P / 中继 / 房主直连 / 原生局域网）。非管理员会在尝试注入前就提示需要管理员，且注入/移除按钮保持禁用。
- 注入组件 SHA-256：`core/inject` 在每次 `status/inject/remove` 前校验 `hookdll64.dll` 与 `CivLinkInject.exe`；哈希由 `scripts/build-inject.ps1` 生成 `build/inject-sha256.txt`，`scripts/package.ps1` 用 `-ldflags -X civlink/core/inject.dllSHA=… -X civlink/core/inject.toolSHA=…` 写进 `CivLink.exe`。开发构建未绑定哈希时直接拒绝。
- `core/wan.Status()` 识别 P2P 对端（`cost == "p2p" && ipv4 != ""` → 「直连」），并忽略没有地址的 P2P 行。

M1（全部默认关闭，零值等于 2.0.3 纯 QUIC 中继基线）：

- `wan.P2PProfile{EnableP2P, EnableSymPunch, EnableIPv6, StunServers}` + `Room.ArgsWithProfile(seat, profile)`；`Args(seat)` 等价于零值 profile，`TestProfileZeroIsBaseline` 断言逐字节一致且保留 `--no-listener`。
- 开启 `EnableP2P` 仅移除 `--no-listener`，把 `--disable-p2p` / `--disable-udp-hole-punching` 设为 `false`，并加入 `--latency-first true`；`--disable-relay-data true`、`--private-mode true`、`--secure-mode true`、`--disable-upnp true`、`--manual-routes` 与端口白名单始终保留。`--disable-sym-hole-punching true` 默认保持；`EnableSymPunch` 才会放开。`EnableIPv6` 才会把 `--disable-ipv6` 设为 `false`。
- 只有云端节点角色 `Room.HubFlags()` 允许 `--disable-relay-data false`，客户端路径没有任何入口可以放开转发。
- 组网窗口新增默认不勾选的「实验：尝试 P2P 直连」；开启后在约 30 秒内没有直连对端时会用纯中继基线重启引擎一次并提示已回退。
- `cmd/netlab`、`cmd/wanlab` 增加 `-p2p`、`-ipv6`、`-sym`、`-stun`；`-ipv6` 在未开 `-p2p` 时被忽略并给出说明。`netlab -profile-only` 只打印生成的参数，便于离线对照。
- 已用 WSL2 Ubuntu 内的 Linux `easytier-core` 2.7.2 对三组参数跑 `--check-config`（`--no-tun true`，不建设备）：基线、`-p2p`、`-p2p -ipv6 -sym -stun …` 均 rc=0；负对照（未知参数）rc=2。未进行任何公网 P2P / IPv6 真机对照。

## 2.0.3 注入、Hook 与引擎补丁

新增 `native/injciv6/`：从 injciv6 v0.4.1 移植 hookdll.cpp、fkhook.cpp、overlay_engine.cpp、enginepatch.cpp、icv6_config.cpp、icv6_ipc.cpp、icv6_log.cpp、inject.cpp 与 inc 头文件，并加入 MinHook 源码；另提供 `CivLinkInject.exe` 作为注入/卸载命令行工具。使用 Zig 0.13.0 的 x86_64-windows-gnu 目标构建 `hookdll64.dll` 与 `CivLinkInject.exe`。

已验证：

- `hookdll64.dll` 导出 `InjCiv6IsReady`、`InjCiv6Reload`、`InjCiv6Unload`，可由 `CivLinkInject.exe` 识别并注入。
- 在无网络的无害测试进程（Sleep 进程，非游戏）上完成 未注入 → 注入 → 已加载 → 移除 → 未加载 全流程；日志显示 Winsock Hook 安装、配置读取、进程卸载干净，测试进程存活。
- 注入非文明 VI 进程时 detect_game_kind 判定为其它进程，引擎补丁自动跳过（ICV6_PATCH_NOT_CIV6），不会改写内存。
- Go 侧新增 `core/inject` 包，测试覆盖默认配置、JSON 往返与字段、非法配置拒绝、配置路径与工具路径解析，全部通过。
- 桌面端编译与 `--smoke`、`--network --smoke` 通过。

未验证（需要真实游戏与管理员权限）：

- 未启动文明 VI 进行真实注入、Hook 生效、游戏内公网发现与联机。
- 未在真实 CivilizationVI.exe / CivilizationVI_DX12.exe 上验证三段 AOB 特征码命中与引擎补丁生效状态（3/3）。
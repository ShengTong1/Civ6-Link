# CivLink 2.0.3 测试范围

2026-12-28 · Windows x64 · Go 1.27.5 · 上游 v0.4.1，提交 26eb1cb47b6d0ecf301f29f55d5393d7289f01cc。

## 2.0.3 独立覆盖网

`native/overlay/suite.cpp` 复用 `native/injciv6/src/overlay_engine.cpp` 与 `native/injciv6/inc` 的生产头文件。编译时先包含 `native/overlay` 以使用静默日志，网络由套件模拟。程序仅使用自身创建的回环端口，没有对外监听。运行包中的 overlay.txt 记录各组原始输出，selftest.txt 记录桌面调用结果。

| 场景 | 结果 |
| --- | --- |
| 协议、房主中继、直连回退与恢复、重入和 NAT 变更、广播分发、满房与版本、双栈 | 7 组，448 项检查通过，含额外的交付数量检查 |
| 纯 IPv6 直连和房间通道重选 | 1 组，14 项检查通过 |
| 8 端回环 | 1 组，566 项检查通过，1823 个 UDP 数据报 |
| 回退参数对照与稳定线路 | 1 组，442 项检查通过 |

8 端测试使用虚拟时钟和模拟地址。每个端点绑定独立的 127.0.0.1 临时 UDP 端口。覆盖网报文在本机收发、比对来源和逐字节核验后才交给模拟网络。8 个端点在 56 个方向各发送一份 1280 字节载荷，检查仅指定接收者收到一次，再检查最后一人退出、重入和虚拟地址保留。广播和双栈用例在模拟网络内运行。

双向直连在同一时刻中断，每 100 毫秒每个方向各发 1 包，持续 6 秒。默认保活 1000 毫秒、判定直连可疑的阈值 1200 毫秒，分别交付 49/60 和 48/60。实验组为 200 和 450 毫秒，交付 55/60 和 55/60。两组均在直连恢复后重新升为 P2P。实验组额外验证了单向固定延迟 10、75、150 毫秒三种场景，各 120 包，未观测到重复、乱序或缺失。更频繁的保活会增加开销，抖动、单向故障和真实公网效果仍待验证。该设置仅在自测生效。

玩家页的计数按 DLL 的 IPC v3 指标显示，直连和中继可能包含同一数据的不同副本，本地丢弃计数不能推算端到端丢包率。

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

网络模拟测试未启动文明 VI、Steam 或联机 DLL。通用局域网工具曾在 Windows 与 WSL2 间测试，云中继模拟工具见 [cloudlab](CLOUDLAB.md)。没有验证双家庭 NAT、两台 Windows 游戏电脑、Radmin 网络、游戏内发现与入局、第四人加入、房主迁移、存档、回合和真实长局。没有根据模拟结果推算真实联机成功率。

## 2.0.3 注入、Hook 与引擎补丁

新增 `native/injciv6/`：从 injciv6 v0.4.1 移植 hookdll.cpp、fkhook.cpp、overlay_engine.cpp、enginepatch.cpp、icv6_config.cpp、icv6_ipc.cpp、icv6_log.cpp、inject.cpp 与 inc 头文件，并加入 MinHook 源码；另提供 `CivLinkInject.exe` 作为注入/卸载命令行工具。使用 Zig 0.13.0 的 x86_64-windows-gnu 目标构建 `hookdll64.dll` 与 `CivLinkInject.exe`。

已验证：

- `hookdll64.dll` 导出 `InjCiv6IsReady`、`InjCiv6Reload`、`InjCiv6Unload`，可由 `CivLinkInject.exe` 识别并注入。
- 在无网络的无害测试进程（Sleep 进程，非游戏）上完成 未注入 → 注入 → 已加载 → 移除 → 未加载 全流程；日志显示 Winsock Hook 安装、配置读取、进程卸载干净，测试进程存活。
- 注入非文明 VI 进程时 detect_game_kind 判定为其它进程，引擎补丁自动跳过（ICV6_PATCH_NOT_CIV6），不会改写内存。
- Go 侧新增 `core/inject` 包，测试覆盖默认配置、JSON 往返与字段、非法配置拒绝、配置路径与工具路径解析，全部通过。
- 桌面 `--smoke` 覆盖直连房主和客机控件、网卡设置入口、云中继角色切换和明文声明。
- 桌面 `--smoke` 覆盖「局域网 / IPv6 直连 / 云中继」三页切换、IPv6 客机拒绝 IPv4 地址、IPv6 房主与客机使用 `mode=ipv6` 直连配置，以及切回局域网恢复网卡偏好。

## IPv6 直连

- `ui/ipv6_test.go`：IPv6 网卡选择排序与自动选择（跳过纯链路本地网卡）、IPv6 地址/`[addr]:port`/邀请码解析、客机拒绝 IPv4 目标、缺失网卡错误、`mode=ipv6` 直连配置构造（房主/客机、固定网卡策略）与端点格式化。
- `ui/nic_isolation_windows_test.go` 验证局域网和 IPv6 直连页共用网卡偏好，云中继保持系统默认出口。
- `native/injciv6/tests/nic_policy.cpp`：纯 IPv6 网卡解析为有效固定网卡、IPv6 套接字配置与读回、纯 IPv6 网卡上的 IPv4 配置明确报错。
- `native/overlay/suite.cpp`：`test_ipv6_only_direct_session` 验证纯 IPv6 房主与客机在无 IPv4 游戏套接字时由 IPv6 配套套接字承载会话并双向收发游戏数据。

未验证（需要真实游戏与管理员权限）：

- 未启动文明 VI 进行真实注入、Hook 生效、游戏内公网发现与联机。
- 未在真实 CivilizationVI.exe / CivilizationVI_DX12.exe 上验证三段 AOB 特征码命中与引擎补丁生效状态（3/3）。

## 云中继（M4）测试

- `core/relay/local_test.go`：ICRL 帧编解码（合法 Hello/Ready/Data/Disconnected/PeerGone/Error；坏 magic/版本/kind/channel/保留位/长度拒绝）、会话参数生成。
- `core/relay/local_windows_test.go`：真实命名管道服务端 + 假 DLL 客户端，验证 Hello/Ready/Data 往返、错误 PID/nonce/世代、队列溢出、坏帧、Close 解除阻塞。
- `core/relay/local_bridge_windows_test.go`：本机端到端（本地测试 relay 服务端 + 真实 `relay.Client` + ICRL 管道 + 假 DLL 客户端），验证房主↔客机 ICV6 数据报与发现通道往返、PeerGone 转发；不连公网。
- `core/inject/inject_test.go`：云配置构造/校验/序列化、缺省直连配置、`Precheck`。
- `ui/cloud_test.go`、`ui/cloud_windows_test.go`：云设置校验与持久化、凭据默认不保存、凭据/邀请遮蔽、错误码映射、状态文案、`cloudConfig` 由真实管道构造。
- 桌面 `--smoke` 覆盖云中继页默认状态（房主/客机切换、按钮启用、明文声明）。

未验证：真实游戏经云中继联机、公网中继握手与转发（本阶段仅本机回环/本地测试 relay）。

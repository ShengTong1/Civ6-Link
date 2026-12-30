# 多网卡选择

桌面分「局域网联机」「IPv6 直连」「云中继联机」三页，前两页共用「网卡设置」。自动模式使用系统路由。固定网卡模式按接口 GUID 选择可用的 IPv4 和 IPv6 源地址。网卡不可用或地址无效时报告错误，请检查接线、虚拟网卡状态或重新选择。设置在下次直连时生效。IPv6 优先选公网单播地址，其次为 ULA。同一范围内优先选稳定地址，避免使用可能无法接收入站 UDP 的临时地址。

- **IPv6 直连**与局域网同级，不经云中继。房主选择网卡（允许双栈或纯 IPv6）后展示可复制的 IPv6 地址；客机填写或粘贴 IPv6 地址（含 `[addr]:port`）或 ICV6 邀请码。游戏会话套接字仍是 IPv4，IPv6 直连由 injciv6 的 IPv6 配套套接字承载（见下）。客机地址为 IPv4、所选网卡无 IPv6、或网卡只有链路本地 IPv6 时，界面给出明确错误，不静默失败。

- **直连**由 injciv6 在游戏会话与发现通道上应用网卡策略。支持时使用所选网卡的单播地址与定向广播，并核对入站报文的接口与目标地址。直连仍使用实际游戏的端口，默认游戏端口 UDP 62056，发现范围 UDP 62900–62999。
- **云中继**桌面端由系统选择当前上网出口，不继承直连页的固定网卡。单独集成 Go 库时可显式设置 `relay.ClientConfig.NICSelection` 来固定中继出口。游戏数据经本机 ICRL 命名管道交给 Go 客户端，再经 CVLR v2 传输。游戏数据在公网链路上为**明文、不加密**。

## 配置

桌面将选择保存在 CivLink 用户配置目录的 `nic.json`。注入时使用 `injciv6-config.json` 的 `nic_policy`、`nic_adapter_id`、`nic_ipv4` 和 `nic_ipv6`。缺省为自动。固定时必填接口 GUID。可按需指定源地址，指定的地址必须属于该网卡。省略源地址时选用该网卡上相应地址族的首选有效地址。

Go 的接口枚举、来源校验和套接字控制位于 `core/netx`，原生实现位于 `native/injciv6/src/nic_policy.cpp`。桌面从 IPC ABI v3 读取当前模式、IPv4/IPv6 接口索引与丢弃计数。Go 和原生使用同一 10304 字节的布局，网卡状态块从偏移 1064 开始。

## 本机验证

Go 测试覆盖网卡选择、错误处理、回环套接字及 IPC 读取。MSVC 可运行 `native/injciv6/tests/nic_policy.cpp` 与 `native/injciv6/tests/hook_nic.cpp`，验证网卡解析、套接字选项读回、回环入口元数据、定向广播和钩子拒绝路径。原生发现端口和云管道测试见[原生云传输说明](CLOUD_TRANSPORT_NATIVE.md)。Windows PowerShell 可运行 `scripts/test-civlink-firewall.ps1`。

## 固定模式失效与诊断

Native 直连的游戏端点是 IPv4 UDP 套接字，IPv6 借助配套套接字工作。固定到纯 IPv6 网卡时，游戏会话由 IPv6 配套套接字承载：注册游戏套接字后立即在配套套接字上开启会话（`OverlayEngine::enable_direct`），不再等待游戏 IPv4 套接字上的流量；该配套套接字只接收覆盖网报文，游戏自身的原生 IPv4 局域网流量仍由 IPv4 套接字处理。纯 IPv6 网卡没有 IPv4 时，其 IPv4 游戏套接字跳过 `IP_UNICAST_IF` 配置（不拒绝），IPv6 套接字照常设置 `IPV6_UNICAST_IF` 与 `IPV6_RECVPKTINFO`。Go 中继另有 IPv6-only 路径。两边都只把 Windows DAD 的 Preferred 地址视为可用。Native 的游戏和发现端点在固定策略解析、配置错误、绑定来源不匹配或套接字设置失败时停止收发。网卡的选项或有效地址变更后，既有 Native 游戏套接字及接收队列失效，需重启游戏重新绑定。IPv6 配套套接字在发布前启用并校验接口设置和接收元数据配置。日志、IPC 的最近 Winsock 错误和 NIC 计数可帮助定位。桌面保存的 `nic.json` 读取和界面提示由 UI 层处理。

Go 云客户端的 `(*relay.Client).Snapshot().Socket` 提供远端端点、固定源地址和接口索引、本次套接字入口丢弃与读取错误计数，以及本会话转发游戏数据失败的次数和最近错误。固定模式依照 DNS 次序尝试有本卡路由、且可绑定的候选，发送前再次检查路由。Native 房主地址选择也检查候选是否经所选卡可达。路径可达性和 UDP 对端实际应答需要分别验证。

## Windows Defender 防火墙

同一条 UDP 请求可以出现在接收端网卡抓包中，但在 Winsock 交付前被防火墙拦下。2026-12-29 的同四元组对照将 VM Private 下的丢包定位到 MPSSVC 的 Query User（ALE Receive/Accept）。后端收包计数为零与该结果一致。查看产品进程和实际 UDP 监听，按 `Get-NetUDPEndpoint` 的 OwningProcess 对照 `Get-Process -Id <PID>` 的 Path，确认当前配置文件和接口。写入成功、应用收到包、物理网卡观察和 WFP 判定各有自己的证据。

| 接收用途 | 持有接收端点的程序 | 本地 UDP 端口与适用范围 |
| --- | --- | --- |
| 临时应答 | 发布目录的 `CivLink.exe` | 62056、62900，房主开启临时应答期间监听 |
| 局域网实测 | `CivLink.exe` 或独立构建的 `lancheck.exe` | 46286；单播限定目标本机 IP。验证定向广播时增加该接口现场前缀计算出的准确广播目的地址 |
| 游戏直连 | 实际运行的 `CivilizationVI.exe` 或 `CivilizationVI_DX12.exe` | 配置的对局端口（默认 62056），及现场确认的发现端口。默认发现范围候选为 62900–62999；`discovery_port_base` 与非零 `bridge_discovery_base` 可以指定自定义范围。脚本要求显式提供实际端口 |
| 云客户端 | `CivLink.exe` | 客户端发往中继的 UDP 出站与有状态回包。游戏到 Go 走 ICRL 命名管道。常规云客户端无需创建入站允许规则 |
| 中继服务 | Linux 发布包的 `civlink-relay`，或自行构建部署的 Windows `civlink-relay.exe` | 默认服务端入站 UDP 34800，改了监听配置则按实际端口。Linux 由该主机的防火墙管理 |
| 注入组件 | `CivLinkInject.exe`、`hookdll64.dll` | 注入工具没有联机 UDP 监听，DLL 的套接字属于游戏进程 |

Windows 发布包附带 `civlink-firewall.ps1`。在 Windows PowerShell 中使用，默认 Private，必须提供精确接口别名、本机地址及可信对端 IP。远端源端口由客户端动态选择，规则保留该字段为 Any。以下使用示例地址，部署时用实际地址替换。

~~~powershell
$ingress = @{
    Feature = 'Responder'
    Program = 'C:\CivLink\CivLink.exe'
    Profile = 'Private'
    InterfaceAlias = 'Ethernet'
    LocalAddress = '192.168.31.176'
    RemoteAddress = @('192.168.31.59')
}
.\civlink-firewall.ps1 -Action Plan @ingress
.\civlink-firewall.ps1 -Action Status @ingress
# 管理员 PowerShell，审核以上计划后执行
.\civlink-firewall.ps1 -Action Install @ingress
.\civlink-firewall.ps1 -Action Status @ingress
# 按相同程序、功能与 Scope 撤回
.\civlink-firewall.ps1 -Action Remove -Feature Responder -Program 'C:\CivLink\CivLink.exe'
~~~

直连示例使用 `-Feature Game -GamePort 62056 -DiscoveryPort 62900,62901`，以游戏实际监听为准。若运行配置使用自定义发现基址，提供 `-DiscoveryBase` 和适用的 `-DiscoveryOverrideBase`。仅在需要广播时加入经现场确认的本地广播地址。独立信任范围可分别指定 `-Scope`，默认 `default`。安装同一范围和条件可重复执行。条件变化或已有规则不匹配时，先核对该规则及其所有权，再撤销旧范围并安装新范围。EXE 换目录时用旧完整路径撤销，迁移后查新路径的活动规则。

规则按程序完整路径、功能和 Scope 生成稳定名称，持久保存在本地规则存储。持续生效取决于活动配置文件、实际程序路径、监听端口、接口、地址、活动策略及 GPO 本地规则合并。检查 `Status` 的 `localRule`、`activeRule`、`profileMatchesInterface`、`profiles` 和 `potentialBlocks`。明确的 Block 通常优先，潜在阻断列表需要结合规则的接口、地址和来源再核查。 `queryUserRisk` 是默认入站阻断且未找到精确有效规则时的风险提示；确证 Query User 需要关联授权环境中的 WFP 记录、监听进程、四元组和放行/撤回对照。系统重启、策略刷新、网络类别变更或应用更新后重新检查，并验证真实请求与应答。

### 后端调用约定

用 Windows PowerShell 调用脚本，可读取标准输出的 JSON（`schemaVersion=1`）。`Plan` 输出范围与可复制的 `installCommand`、`removeCommand`，`Status` 只读检查 Windows 的有效规则和配置。正常退出码为 0，脚本处理到的操作或读取错误为 1，管理员操作需要手动提权时返回 2 和 `state=ElevationRequired`。启动命令的参数绑定错误由 PowerShell 自身报告。安装、撤回均要求管理员明确运行。界面对接可展示计划、活动状态和诊断字段，管理员授权采用同一脚本和 Scope。

## 升级与验收

升级时先关闭会话、退出游戏，使用同一发行包的 EXE 与 DLL 后重启游戏。注入工具可识别已有模块，Go 后端对复用还核对运行中的 IPC ABI 和 DLL 版本。旧邀请应重新签发为 CLB3。中继安装脚本会核对实际进程映像和 UDP 监听，应再核查 systemd drop-in、旧 3478 监听和历史规则，并执行真实的创建、加入及双向数据验收。防火墙适配验收应覆盖干净安装、默认阻断、授权、重启或刷新、配置文件变化、角色互换及撤回。

`nicprobe send` 无匹配应答时返回非零，仍输出统计和具体发送错误。测试还应检查 `attempted`、`sent`、`recv` 及两端网卡证据。Go 单播探针对照、Native 单元测试和本机云实验室分别验证局部行为；实际游戏验收需在双网卡、房客互换、广播和首次 IPv6 发现条件下执行。

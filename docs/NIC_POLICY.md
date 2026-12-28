# 多网卡指定与可控收发（M0–M2）

本文记录 CivLink-Next 多网卡可控性第一阶段（M0–M2）的实现、配置、兼容性与验收范围。
云中继协议/服务端/DLL 云传输/CLB3（M3–M5）不在本阶段。

## 目标与语义

- 默认「自动（系统选择）」：不施加任何接口约束，与既有行为完全兼容（auto 下不发额外选项、不改旧配置语义）。
- 可选「固定网卡」：严格生效。固定到某网卡后，受管 UDP 通道（游戏会话、发现、Bridge WAN）只从该网卡/地址收发；失效即停并提示，绝不静默回退到其它网卡。
- 不改全局 Windows 路由。
- 首版每会话只选一张卡、每族各选一地址；主备/并发多网卡延后。

## 配置字段

DLL 配置（`injciv6-config.json`，`native/injciv6/inc/icv6_config.h`、`core/inject`、`core/bridge.DLLConfig`）新增扁平字段，缺省 auto：

| 字段 | 取值 | 说明 |
|---|---|---|
| `nic_policy` | `auto` \| `pinned` | 缺省/空 = auto |
| `nic_adapter_id` | 接口 GUID 字符串 | pinned 时必填，稳定标识（跨重启/重插不变） |
| `nic_ipv4` | IPv4 字符串 | 可选，显式源地址；缺省为该卡首选有效 IPv4 |
| `nic_ipv6` | IPv6 字符串（可带 `%zone`） | 可选，显式源地址；链路本地 scope 由本机 ifIndex 补齐 |

auto 时这些字段为空且不写入 JSON（`omitempty`），旧配置缺字段即 auto，序列化兼容。

## Go 侧（core/netx、core/bridge）

- `core/netx/nic_policy.go`：
  - `ListSessionAdapters()` 枚举会话网卡：稳定 GUID `ID`、名称/描述、UP、LUID、IfIndex4/6、Metric4/6、网关、每个单播地址的 prefix/scope/DAD/临时/链路本地、虚拟卡标记。环回卡跳过（探针测试单独枚举）。
  - `NICSelection{Mode, AdapterID, IPv4, IPv6}`、`ResolvedNIC`、`ResolveNIC`。pinned 严格：网卡不存在/未启用/显式地址缺失或族不符都返回错误（`ErrNICNotFound`/`ErrNICStaleAddr`/`ErrNICDown`），绝不回退。显式选择的 VPN/虚拟卡不被启发式排除。链路本地 IPv6 的 scope 用本机 ifIndex，拒绝对端数字 zone。
- `core/netx/udp_windows.go`：
  - `ListenPinnedUDP(ctx, network, local, nic)`：auto（nic==nil）等价 `net.ListenUDP`；pinned 时在 bind 前用 `ListenConfig.Control` 设 `IP_UNICAST_IF`（网络字节序）/`IPV6_UNICAST_IF`（主机字节序）+ `IP_PKTINFO`/`IPV6_RECVPKTINFO`，并绑定到所选源地址。失败直接报错。
  - `PinnedConn.ReadFromPinned`：用 `ReadMsgUDP` 取控制消息，解析入口 ifIndex 与本地目的地址（`WSACMSGHDR.cmsg_len` 为 `SIZE_T`，x64 8 字节；Windows 收包 pktinfo 实交付 8 字节 `{addr, ifindex}`），按 `MetaMatches` 过滤错口/错目的，缺元数据即丢弃计数。
- `core/bridge`：
  - `BridgeConfig.WANInterface *netx.ResolvedNIC`。`Start()` pinned 走 `ListenPinnedUDP`（族按所选地址），失败硬报错；`wanLoop` pinned 走 `ReadFromPinned`；`localCandidates` pinned 只公布所选地址；STUN/打洞/relay 复用同一过滤 socket。auto 保持旧 `WANBind` 行为。

## Native 侧（injciv6）

- `native/injciv6/inc/nic_policy.h`、`src/nic_policy.cpp`：
  - `ResolvePinnedNIC`（GetAdaptersAddresses 匹配 GUID、校验地址、链路本地 scope 本地补齐）、`ConfigureManagedSocket`（单播接口 + pktinfo）、`SendPinned`（`WSASendMsg` + `IN_PKTINFO`/`IN6_PKTINFO` 精确源）、`RecvWithPktInfo`（`WSARecvMsg` 入口 ifIndex + 本地目的）、`MetaMatches`、`PinnedDirectedBroadcast`。`WSARecvMsg`/`WSASendMsg` 经 `WSAIoctl(SIO_GET_EXTENSION_FUNCTION_POINTER)` 获取（未按名导出）。
  - 注意：`getsockopt(IP_UNICAST_IF)` 在 Windows 返回主机字节序（`setsockopt` 收网络字节序）。
- `fkhook.cpp` 接入：reload 时解析策略；`register_socket` 对游戏 socket 与 IPv6 伴生 socket 应用策略；`send_real` 与 `sendto`/`WSASendTo` 的 `SR_PASSTHROUGH` 分支都走发送策略（原生广播不绕过）；worker 接收改为带 pktinfo 的路径并按入口/目的过滤；`enumerate_broadcasts` pinned 只发所选前缀定向广播（无法证明出口时降级为仅指定地址单播发现）。pinned 解析失败即停止相应托管通道并计数，绝不原样发出。auto/未托管/透传保持原行为。

## IPC 兼容（v3）

- `injciv6_ipc.h` ABI 升到 v3，复用原 `reserved2[24]`（偏移 1064）为网卡状态块：`nic_mode`、`nic_status`（unknown/ok/failed）、`nic_if_index4/6`、`nic_drops`、`nic_send_fail`、`nic_no_meta`。结构大小仍 10304。
- `core/ipc/state.go`：解码网卡块；`Read` 接受 ABI 2（旧 DLL，`NICAvailable=false` 标记网卡指标不可用）与 ABI 3。旧 DLL/新桌面兼容。

## UI

- `ui/nic.go`：`nicSelection` 持久化到 `%config%/CivLink/nic.json`；`applyNICToInjectConfig`/`applyNICToDLLConfig`、`resolveNICSelection`、`nicOptionLabel`（显示接口名/描述/v4/v6/状态/虚拟卡折叠标记）、`nicStatusText`（模式/状态/ifIndex/丢弃计数）。
- `doBridgeInject` 设置 `BridgeConfig.WANInterface`；`buildInjectConfig` 应用网卡字段。auto 完全不变。

## 验收范围（M2，本机可行部分）

已在本机验证：

- `go vet ./...`、`go build ./...`、`go test ./... -count=1 -skip '^TestDiagnosisFast$'`、`go test ./... -short`、`go run ./cmd/bridgelab -mode both -rounds 3`（BRIDGELAB ALL PASS）。
- Go 单测：`TestResolveNICRejectsStaleAddress`、`TestResolveNICKeepsExplicitVPN`、`TestSourceIPv6ZoneResolvedLocally`、`TestListenPinnedUDP*`、`TestPinnedReadFrom*`、`TestParsePktInfoV4`、`TestMetaMatches`、`TestWANPinnedSocketDoesNotAdvertiseOtherAdapters`、`TestWANPinFailureDoesNotFallBack`。
- Native 单测 `native/injciv6/tests/nic_policy.cpp`（MSVC 14.51.36231 编译运行，55 检查通过）：策略解析、配置字段、缺失/环回/过期地址解析、`ConfigureManagedSocket` + 读回 ifIndex、环回 send/recv 带 pktinfo 校验、`MetaMatches`、定向广播。既有 `bridge_discovery.cpp` 仍通过。
- 环回多地址：固定到环回网卡后发送/接收只走该地址，入口 ifIndex 与本地目的校验通过，错误入口/目的被过滤。

未能实测（需真实多网卡/多机环境，记录复现步骤与预期）：

1. **两台 Windows 各两张活跃物理卡**（Wi‑Fi + 以太网，或物理网 + Tailscale/ZeroTier，或 Hyper‑V/WSL）：固定后业务只走所选接口，另一卡获得更优 metric 时仍走所选接口。
   - 复现：A 机 `Get-NetIPInterface` 记录两卡 ifIndex；UI 固定到其中一卡；B 机固定到可互达的卡；发起联机；在 A 机用 Wireshark 按接口抓包，确认 62056/62900 范围与 Bridge WAN 临时端口只出现在所选接口。
   - 预期：受管业务错口出口/交付均为 0；正确接口可靠重现；拔线/续租/显式错卡显示预期失败且无静默回退。
2. **VPN 卡**（Tailscale/ZeroTier）：显式选择 VPN 卡可用；VPN kill switch/分流仍生效，软件无法保证 VPN 逻辑卡底层固定走某物理卡。
3. **同网段双卡**：弱主机模式下按源子网/广播推断存在歧义，固定后以入口 ifIndex + 本地目的严格过滤为准。
4. **定向广播出口证明**：若目标 Windows 驱动无法在真实多适配器证明定向广播出口，固定模式只交付指定地址单播发现并显示降级状态（已在代码路径中降级）。
5. **IPv6 全球地址 / link-local 单播 scope**：需真实 IPv6 环境；本机环回仅验证 API 与 scope 补齐逻辑。

## 构建说明

- Go：`D:\CivLink\archive\CivLink-work\tools\go\bin\go.exe`（Go 1.27.5），`GOFLAGS=-mod=vendor`、`GOPROXY=off`。
- Native 发布仍用 Zig（`scripts/build-inject.ps1`，已加入 `nic_policy.cpp`）。本机无 Zig，故用 MSVC 14.51.36231 做编译与单测验证（需 `/DNOMINMAX` 与 `__attribute__` 兼容 shim，仅测试用，不影响 Zig 发布构建）。

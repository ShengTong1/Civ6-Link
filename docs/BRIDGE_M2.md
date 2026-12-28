# CivLink M2：B 线（injciv6）进程外 Bridge（方案 1 原型）

> 分支：`feat/m2-injciv6-bridge`　基线：`feat/m0-m1-dual-track`（`3e71509`，其父为 `main` / tag `v2.0.3-baseline`）
> 注：`main` 的首次提交 `f413794`（`v2.0.3-baseline`）单独检出时 `ui/route.go` 引用了尚未入库的 M0 辅助符号导致 `go build ./...` 失败；`3e71509` 已补齐该文件，故本分支叠在 `3e71509` 之上，与 M0 分支合并为纯 fast-forward（仅新增 18 个文件，不改任何 M0/M1 文件）。
> 范围：仅新增 `core/bridge/`（含子包 `simdll`、`simlab`）、`cmd/bridgelab/`、`docs/BRIDGE_M2.md`。
> **未修改** `ui/`、`core/ipc`、`core/wan`、`core/inject`、`native/injciv6` 或 `main.go` 中的任何既有文件；默认完全不改变原 B 线直连行为。

## 1. 架构与数据流

`hookdll64.dll` 保持零改写、只讲明文 `ICV6`（`49 43 56 36 5A 02`）。Bridge 作为独立进程/Go 组件挂在 DLL 外侧：

- **客机侧**：
  - Guest Bridge 在回环地址监听隔离端口：数据 `127.0.0.1:46300`（默认），发现 `127.0.0.1:46301..46304`（默认 4 个口）。
  - DLL 配置使用 `GuestBridgeDLLConfig(dataPort)`：`role="client"`、`host_address="127.0.0.1"`、`host_port=46300`、**`enable_p2p=false`**、`mtu_clamp_1200=false`（源码 `icv6_config.h:22` 标注该字段为 `reserved`，不能依赖它防截断）。
  - Guest Bridge 把本机 DLL 发来的 ICV6 数据报封装为 Bridge 内层帧，发往 Host Bridge（优先已确认的 P2P 直连 UDP，未确认或直连失联时回落 CVLR 中继 `UDP 34800`）。
- **Host 侧（规避 `hp->ep` 覆盖的核心）**：
  - Host Bridge 为**每个远端 Bridge 客机（按 Bridge `PeerID`）单独创建一个绑定 `127.0.0.1:0` 的 UDP socket `S_g`**（`bridge.go:getOrCreateRoute`），并用 `S_g` 把该客机的游戏会话包发往本机 DLL 的 `62056`（可配置 `HostGameTarget`）、发现包发往对应 `HostDiscTargets[idx]`（默认 `62900..62903`）。
  - 因此房主 DLL 看到的客机 A/B/C 来源端点是 **3 个互不相同的回环源端口** `127.0.0.1:P_A / P_B / P_C`。所有 A 的包永远走 `S_A`、所有 B 的包永远走 `S_B`，即使外层隧道在“中继 ↔ 直连”之间切换，`hp->ep` 也保持不变（测试中 `hpepChanges == 0`）。
  - 房主 DLL 回包发给 `hp->ep = 127.0.0.1:P_B` 时只到达 `S_B`；客机间 `MSG_RELAY_DATA` 由房主 DLL 自身（`overlay_engine.cpp:559` `send(chan, d->ep, ...)`）转发到目标客机的 `hp->ep` -> `S_B` -> Host Bridge -> 客机 B 的 Bridge -> 客机 B 的 `46300` -> 客机 B DLL。全程一一对应、无串包。
  - 客机 Bridge 回包给本机 DLL 时统一从本地 `dataConn`（`46300`）或对应 `discConns[idx]`（`46301+idx`）发出，源 IP 为回环 IP，满足 `client_game_receive` 的 `from_host = from.same_addr(host_ep_)`（`icv6_util.h:37` 的 `same_addr` 只比较 IP、不比较端口）。

### Bridge 外层隧道与打洞

- **CVLR v1 兼容线格式**（`cvlr.go`）：与 `CivLink-work` `civlink/relay/src/main.rs`、`agent/src/cvlr.rs` 的 24B 头完全对齐（`CVLR | ver=1 | kind | room u32 | src u32 | dst u32 | seq u32 | plen u16`），支持 `REGISTER(1)`（8B token）、`REGISTER_OK(2)`、`DATA(3)`、`HEARTBEAT(4)`、`HEARTBEAT_ACK(5)`、`ERROR(6)`，以及 `dst=0` 房间内广播（服务器改写 `dst` 分发给其他 peer，不回给发送者）。
  - 单帧 CVLR payload 严格 **≤ 1376B**（总 UDP 报文 ≤ 1400B），因此**可直接兼容现有 `civlink-relay` 二进制**，云端只需以 `UDP 34800` 端口运行即可，无需改 Rust 中继。
  - 与 Rust `cvlr.rs` 不同的关键安全修正：**`EncodeCVLR` 遇到 >1376B 载荷直接返回 `ErrCVLROversize`（绝不切片截断）**，对应单测 `TestCVLRCodecNeverTruncates`。
- **内层分片信封**（`mtu.go`，24B 头）：携带 `innerKind`（数据/候选信令）、`channel`（`0` 会话，`1+idx` 对应发现索引）、`fragIdx/fragCount`、`msgID`、`totalLen`、`sessionID`（Bridge 启动随机数，防旧进程残留包污染重组）、`fragStep`。
  - 默认分片载荷 `1200B` -> 线上单报文 `CVLR(24) + inner(24) + 1200 = 1248B < 1350B`，避免触发 IP 分片。
  - ICV6 最大载荷 `4096B` + 最大头 `20B`（`MSG_RELAY_DATA`）= **4116B**（`MaxICV6Datagram`），超过即拒绝并计入 `OversizeRejected`；本地读缓冲使用 **65536B**（绝不用 1400B 小缓冲把 4116B 读短造成静默截断）。
  - 重组器支持乱序、重复幂等、单分片/元数据严格长度校验、冲突元数据整组丢弃、`ReassemblyTimeout`（默认 3s）超时清理、内存槽位上限（128 组）；**未齐片绝不交付半包**，超时计入 `ReassemblyTimeouts`。
- **STUN + 打洞 + 信令**（`stun.go`、`punch.go`、`bridge.go`）：
  - 纯 Go 零外部依赖实现 RFC 5389 Binding Request / XOR-MAPPED-ADDRESS（含 IPv6）以及本地 STUN 应答器 `LocalSTUNServer`；STUN 探测直接从 **Bridge 的 WAN socket** 发出，保证学到的公网映射端口就是打洞数据口的端口。
  - 每个 Bridge 只使用一个 WAN UDP socket 同时承担：CVLR 中继通信、STUN、打洞探测与 P2P 直连 CVLR DATA。减少多 socket 造成的 NAT 映射漂移。
  - 候选交换通过 CVLR `dst=0` 广播信令（以及已建立直连上的单播信令，确保中继停掉后仍能互相同步候选与保活）。
  - 打洞帧 `CLBP`（36B）携带 `HMAC-SHA256(roomToken || roomID, header[:28])[:8]` 鉴权；收到合法 PROBE 立即回 ACK 并确认该 `src` 为直连地址；直连空闲超过 `DirectIdleTimeout`（默认 12s）自动切回 CVLR 中继。
  - 每条数据帧**只走一条路径**（直连优先、否则中继），不做中继+直连双发，避免重复交付。
  - Windows 下中继停止后向本地已关闭端口发包会触发 ICMP 不可达（`WSAECONNRESET`），`wanLoop` 已专门容错处理（计数、短暂退避、继续读），不会导致直连 P2P 中断。
- **安全与边界**：Bridge 本机 DLL 侧监听强制为回环 IP（`DataBind` 非回环直接拒绝配置）；本地中继模拟器 `LocalRelayServer` 与 `simlab` 强制只允许绑定回环地址；`BridgeConfig` 不内置默认云中继地址，调用方必须显式传入 `RelayAddr`（云端预设常量单独放在 `CloudRelayPresetAddr = "43.155.178.217:34800"`）。

## 2. 三个雷区的源码核对与对策

| 雷区 | 源码证据 | Bridge 对策 | 验证 |
| --- | --- | --- | --- |
| **A. MTU / 截断** | `overlay_engine.cpp:11` `kMaxPayload = 4096`；`overlay_proto.h:58` `kRelayHdrLen = 20`；`CivLink-work/cvlr.rs:19,39-42` `MAX_PAYLOAD = 1376` 且 `encode` 直接切片 `&payload[..1376]` 静默截断；`icv6_config.h:22` `mtu_clamp_1200` 为 `reserved` | 不依赖 `mtu_clamp_1200`；Bridge 内层 1200B 分片 + 重组（单片 ≤1248B，CVLR 帧 ≤1376B）；超限（>4116B）明确拒绝并报错/计数；本地读缓冲 65536B | `TestFragment*`、`TestCVLRCodecNeverTruncates`、`simlab` 的 4096B 载荷(=4116B 报文)逐字节一致断言 + 4117B 拒绝断言 |
| **B. `hp->ep` 覆盖** | `overlay_engine.cpp:459,487,525-529`：收到 `JOIN_REQ`/`HEARTBEAT`/`DIRECT_DATA` 且 `hp->ep != from` 时直接 `hp->ep = from` 并广播 `PeerTable`；`icv6_util.h:40` `operator!=` 比较 IP+端口；`client_game_receive` 的 `same_addr` 只比 IP | Host Bridge 每个远端 Bridge 客机分配**独立 `127.0.0.1:0` socket**；所有 ICV6 `enable_p2p=false`（双方配置强制），双层 P2P 不打架 | 负面控制测试 `TestHPEPOverwriteTrapNegativeControl` 复现单 socket 下 2 个 VIP 共用一个 `hp->ep` 及跨端口覆盖；正面 `simlab` 验证 3 客机 3 个不同 `hp->ep`、0 次覆盖、6 个有向客机组合 + 12 个房主↔客机有向组合零串包、广播各收 1 份 |
| **C/D. 端口隔离** | `fkhook.cpp:492-495` DLL 接管 `game_port`（默认 62056）和 `discovery_port_base..+99`（默认 62900..62999）；`CivLink-work` 曾在 62057 冲突 | 客机 Bridge 只用 `46300` 与 `46301..46304`（可配置但 `ValidateGuestBridgePorts` 强制拒绝 62056/62057/62900-62999 及内部重叠）；Host Bridge 每客机 socket 用 `127.0.0.1:0`（内核分配临时端口，Windows 动态端口段远离上述端口）；Bridge 自身 `PeerID` 不占用 34837（A 线 CL2 用） | `TestGuestBridgePortIsolationRules`、`simlab` 端口隔离断言（本机仿真为模拟 3 台独立 PC，客机 Bridge 分别绑 `127.0.0.1`、`127.0.0.2`、`127.0.0.3` 上的同一组端口 46300/46301..46304） |

## 3. 重要源码新发现（需要 owner 拍板 / 后续 DLL 微调）

**客机广播发现目的端口被 `client_lobby_send` 覆盖为游戏原始端口（`62900..62903`）**：

- `overlay_engine.cpp:1209-1211`：
  ```cpp
  Endpoint t = h;
  t.port = to.port;   // to.port 是游戏广播的目的端口（62900+idx），忽略了 host_port(46300)
  send(chan, t, req, kDiscoverReqLen);
  ```
- 结果：在 `discovery_port_base = 62900`（拦截游戏 `62900..62999` 广播所必需，`fkhook.cpp:355-359` 也用同一 `g_disc_base` 判定）时，未修改的 DLL 会把 `MSG_DISCOVER_REQ` 直接发往 **`127.0.0.1:62900..62903`**，而不是 Bridge 的 `46301..46304`；把 `discovery_port_base` 改成 46301 又会导致游戏发往 `62900` 的广播不被 DLL 接管（`looks_like_discovery` / `is_disc` 不匹配而 `SR_PASSTHROUGH`）。
- 本原型处理（不违反“绝不占用 62900-62999”的硬约束）：
  1. Bridge 已完整支持在 `46301..46304` 上收发发现请求/应答（`simlab` 与 `bridgelab` 直接对 `46301..` 发 `MSG_DISCOVER_REQ`，3/3 往返各 1 份通过）；`46300` 上的游戏会话层（`169.254.254.1` VIP 直连 `MSG_DIRECT_DATA` 等）完全畅通。
  2. 真实游戏免手工搜房要走通 `46301..46304`，建议 owner 选择：
     - **方案 A（推荐）**：后续单独给 `hookdll64.dll` 一个极小补丁（本任务不碰 native）：当配置处于 Bridge 模式时，`client_lobby_send` 用 `t.port = <BridgeDiscBase> + idx`（或复用 `host_port` 推导）替代 `to.port`，直联模式保持原行为。
     - **方案 B**：客机游戏内通过已知主机 VIP/好友邀请/房间加入方式直接触发会话层 `169.254.254.1` 流量（不依赖 62900 广播），会话层无需 DLL 改动即可走通 Bridge。

## 4. 端口与配置规划

| 用途 | 端口 | 说明 |
| --- | --- | --- |
| 客机 Bridge 数据口（面向本机 DLL） | `127.0.0.1:46300`（默认，可动态探测空闲） | `GuestBridgeDLLConfig` 写入 `host_address="127.0.0.1"`, `host_port=46300` |
| 客机 Bridge 发现口（面向本机 DLL） | `127.0.0.1:46301..46304`（4 口） | 见第 3 节说明 |
| 房主 Bridge 每客机回环源端口 | `127.0.0.1:0`（每客机独立） | 对应 DLL 的 `hp->ep` |
| 房主游戏/发现目标（DLL 侧） | `127.0.0.1:62056` / `62900..62903` | 生产默认；测试由模拟器注入临时端口 |
| B 线云端 Bridge 中继/信令 | **`UDP 34800`** | 与 A 线 EasyTier `UDP 34837` 隔离 |
| A 线 CL2 EasyTier | `UDP 34837`（RPC 34838） | 本原型不触碰 |

### 可选开关与回滚

- Bridge 是独立新包，未被任何现有启动路径调用；默认关闭、完全不改变 B 线原直连（`enable_p2p=true`、直连房主地址）或 A 线行为。
- 未来接入 UI 时只需把「B 线经 Bridge（云端中继/辅助打洞）」做成独立开关：开启时写入 `GuestBridgeDLLConfig`/`HostBridgeDLLConfig` 并启动 `bridge.Bridge`；关闭时停掉 Bridge 并恢复原 `inject.DefaultConfig()`。回滚即关闭该开关。
- 方案 2（CL2 虚拟网内叠加广播补全）快捷配置也已提供为纯函数 `bridge.VLANBroadcastOverlayDLLConfig(hostIP)`：`mode="vlan_broadcast"`、`enable_p2p=false`、`host_address=""`（或 `CL2HubIP = "10.216.73.1"`）。为避免与 M0/M1 正在修改的 `ui/inject.go`、`core/inject` 冲突，本分支刻意**只放常量/构造函数，不改 UI 或 inject 包**。

## 5. 本地验证命令

本机 Go 工具链位于只读参考仓库的工具目录（直接调用可执行文件，不修改参考仓库任何文件）：`D:\CivLink\CivLink-work\tools\go\bin`（Go 1.27.5）。全程使用 `-mod=vendor`、离线 `GOPROXY=off`，不下载依赖。

```powershell
$env:PATH = 'D:\CivLink\CivLink-work\tools\go\bin;' + $env:PATH
$env:GOFLAGS = '-mod=vendor'; $env:GOPROXY = 'off'
go vet ./...
go build ./...
go test ./...
go run ./cmd/bridgelab -mode both -rounds 3
go run ./cmd/bridgelab -mode both -rounds 3 -local-relay-port 34800  # 仅绑本机 127.0.0.1:34800
go run ./cmd/bridgelab -print-config
```

`bridgelab` 只做回环模拟，不连接云服务器、不注入游戏进程、不需要管理员权限、不开 Wintun。

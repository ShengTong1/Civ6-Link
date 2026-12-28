# CivLink M2：B 线（injciv6）进程外 Bridge（方案 1 原型）

> 分支：`feat/m2-injciv6-bridge`　基线：`feat/m0-m1-dual-track`（`3e71509`，其父为 `main` / tag `v2.0.3-baseline`）
> 注：`main` 的首次提交 `f413794`（`v2.0.3-baseline`）单独检出时 `ui/route.go` 引用了尚未入库的 M0 辅助符号导致 `go build ./...` 失败；`3e71509` 已补齐该文件，故本分支叠在 `3e71509` 之上，与 M0 分支合并为纯 fast-forward（仅新增 18 个文件，不改任何 M0/M1 文件）。
> 发现端口补丁位于 `feat/m2-bridge-discovery-patch`，覆盖 `native/injciv6/`、Bridge 配置和本地仿真。客机 DLL 通过配置启用该补丁，桌面端的操作见第 4 节。

## 1. 架构与数据流

`hookdll64.dll` 继续使用明文 `ICV6`（`49 43 56 36 5A 02`）。Bridge 作为独立进程或 Go 组件与 DLL 通过回环 UDP 通信。

- **客机侧**：
  - Guest Bridge 在回环地址监听隔离端口：数据 `127.0.0.1:46300`（默认），发现 `127.0.0.1:46301..46304`（默认 4 个口）。
  - 客机 DLL 预设写入 `role="client"`、`host_address="127.0.0.1"`、`host_port=46300`、`bridge_discovery_base=46301`、`enable_p2p=false`、`mtu_clamp_1200=false`。`mtu_clamp_1200` 是保留字段，MTU 由 Bridge 分片处理。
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
  - CVLR REGISTER 发送服务端配置的固定 `RelayToken`（u64）。中继按房间号和 PeerID 分流。打洞帧 `CLBP`（36B）使用 `HMAC-SHA256(RelayToken || Room, header[:28])[:8]` 鉴权，其中 token 和房间号以大端拼接成 `roomAuthKey`。收到合法 PROBE 会回 ACK 并确认该 `src` 为直连地址。直连空闲超过 `DirectIdleTimeout`（默认 12s）自动切回 CVLR 中继。
  - 每条数据帧**只走一条路径**（直连优先、否则中继），不做中继+直连双发，避免重复交付。
  - Windows 下中继停止后向本地已关闭端口发包会触发 ICMP 不可达（`WSAECONNRESET`），`wanLoop` 已专门容错处理（计数、短暂退避、继续读），不会导致直连 P2P 中断。
- **安全与边界**：Bridge 本机 DLL 侧监听强制为回环 IP（`DataBind` 非回环直接拒绝配置）；`simlab` 强制使用回环地址，生产中继的监听与部署见 [服务端部署](SERVER_DEPLOY.md)；`BridgeConfig` 不内置默认云中继地址，调用方必须显式传入 `RelayAddr`（云端预设常量单独放在 `CloudRelayPresetAddr = "43.155.178.217:34800"`）。

## 2. 三个雷区的源码核对与对策

| 雷区 | 源码证据 | Bridge 对策 | 验证 |
| --- | --- | --- | --- |
| **A. MTU / 截断** | `overlay_engine.cpp:11` `kMaxPayload = 4096`；`overlay_proto.h:58` `kRelayHdrLen = 20`；`CivLink-work/cvlr.rs:19,39-42` `MAX_PAYLOAD = 1376` 且 `encode` 直接切片 `&payload[..1376]` 静默截断；`icv6_config.h:22` `mtu_clamp_1200` 为 `reserved` | 不依赖 `mtu_clamp_1200`；Bridge 内层 1200B 分片 + 重组（单片 ≤1248B，CVLR 帧 ≤1376B）；超限（>4116B）明确拒绝并报错/计数；本地读缓冲 65536B | `TestFragment*`、`TestCVLRCodecNeverTruncates`、`simlab` 的 4096B 载荷(=4116B 报文)逐字节一致断言 + 4117B 拒绝断言 |
| **B. `hp->ep` 覆盖** | `overlay_engine.cpp:459,487,525-529`：收到 `JOIN_REQ`/`HEARTBEAT`/`DIRECT_DATA` 且 `hp->ep != from` 时直接 `hp->ep = from` 并广播 `PeerTable`；`icv6_util.h:40` `operator!=` 比较 IP+端口；`client_game_receive` 的 `same_addr` 只比 IP | Host Bridge 每个远端 Bridge 客机分配**独立 `127.0.0.1:0` socket**；所有 ICV6 `enable_p2p=false`（双方配置强制），双层 P2P 不打架 | 负面控制测试 `TestHPEPOverwriteTrapNegativeControl` 复现单 socket 下 2 个 VIP 共用一个 `hp->ep` 及跨端口覆盖；正面 `simlab` 验证 3 客机 3 个不同 `hp->ep`、0 次覆盖、6 个有向客机组合 + 12 个房主↔客机有向组合零串包、广播各收 1 份 |
| **C/D. 端口隔离** | `fkhook.cpp:492-495` DLL 接管 `game_port`（默认 62056）和 `discovery_port_base..+99`（默认 62900..62999）；`CivLink-work` 曾在 62057 冲突 | 客机 Bridge 只用 `46300` 与 `46301..46304`（可配置但 `ValidateGuestBridgePorts` 强制拒绝 62056/62057/62900-62999 及内部重叠）；Host Bridge 每客机 socket 用 `127.0.0.1:0`（内核分配临时端口，Windows 动态端口段远离上述端口）；Bridge 自身 `PeerID` 不占用 34837（A 线 CL2 用） | `TestGuestBridgePortIsolationRules`、`simlab` 端口隔离断言（本机仿真为模拟 3 台独立 PC，客机 Bridge 分别绑 `127.0.0.1`、`127.0.0.2`、`127.0.0.3` 上的同一组端口 46300/46301..46304） |

## 3. Bridge 模式下的房间发现（方案 A）

- `discovery_port_base` 仍为游戏发现端口基址（默认 `62900`），DLL 使用它识别 `62900..62999` 的游戏广播。客机 DLL 的 `bridge_discovery_base` 默认缺失或为 `0`，此时沿用原有目的端口、原始发现包回退和广播扇出。重载 JSON 时删除该字段即可关闭 Bridge 发现路由。
- 客机在 `bridge_discovery_base` 非零时取 `idx = to.port - discovery_port_base`。对于索引 `0..3`，DLL 只向配置的本地 Bridge 地址发送 `MSG_DISCOVER_REQ`，目的端口为 `bridge_discovery_base + idx`。Guest Bridge 使用通道 `1 + idx`，Host Bridge 按同一索引转到 `HostDiscTargets[idx]`（默认 `62900 + idx`）。
- 房主 DLL 从收到请求的发现端口向 Host Bridge 的每客机套接字发出 `MSG_DISCOVER_RESP`。Guest Bridge 从原发现通道回送给客机 DLL。客机 DLL 把来源端口还原成游戏发现端口，并使用本地 Bridge 的 `host_port` 作为选中该房间后的加入端口。应答载荷里的游戏端口仍由房主 DLL 按 ICV6 协议填写。
- 默认客机预设使用 `GuestBridgeDLLConfig(dataPort)`。自定义端口时用 `GuestBridgeDLLConfigForPorts(dataPort, discBase)`，两个参数须与 Guest Bridge 的 `DataPort` 和 `DiscPortBase` 一致。房主预设和 CL2 预设省略 `bridge_discovery_base`。

## 4. 端口与配置规划

| 用途 | 端口 | 说明 |
| --- | --- | --- |
| 客机 Bridge 数据口（面向本机 DLL） | `127.0.0.1:46300`（默认，可动态探测空闲） | `GuestBridgeDLLConfig` 写入 `host_address="127.0.0.1"`, `host_port=46300` |
| 客机 Bridge 发现口（面向本机 DLL） | `127.0.0.1:46301..46304`（4 口） | 客机 DLL 配置 `bridge_discovery_base=46301` |
| 房主 Bridge 每客机回环源端口 | `127.0.0.1:0`（每客机独立） | 对应 DLL 的 `hp->ep` |
| 房主游戏/发现目标（DLL 侧） | `127.0.0.1:62056` / `62900..62903` | 生产默认；测试由模拟器注入临时端口 |
| B 线云端 Bridge 中继/信令 | **`UDP 34800`** | 与 A 线 EasyTier `UDP 34837` 隔离 |
| A 线 CL2 EasyTier | `UDP 34837`（RPC 34838） | 本原型不触碰 |

### 可选开关与回滚

1. 在「开始联机」的路线 B 注入区勾选「经云端 Bridge 中继/辅助打洞（实验性）」。首次默认关闭。原有开关偏好保存在 `bridge.txt`。关闭时继续使用原直连配置，房主地址和 `enable_p2p=true` 按原流程写入。
2. 房主打开「中继设置」，填写中继的公网 `host:port`（IPv6 用 `[地址]:端口`），把服务端 `CIVLINK_RELAY_TOKEN=` 后的非零十进制数粘贴到 token 密码框。自建 STUN 通常填同一公网地址加 `:3478`。最多可填 8 个 STUN 地址，用逗号或空格分隔，留空会跳过 STUN 查询。点击「保存」后写入 `%LOCALAPPDATA%\CivLink\bridge.json`。该本机文件以明文保存 token，请勿分享。点击「恢复默认」会保存预设中继 `43.155.178.217:34800`、STUN `stun.l.google.com:19302` 和空 token。
3. 房主选择「房主」，点击「生成邀请」和「复制邀请」，把完整的 `CLB2-` 邀请私发给可信玩家。客机选择「客机」并粘贴邀请。邀请携带随机房间号、中继地址、服务端 token 和 STUN 列表。客机当前会话直接使用邀请中的设置。邀请输入框遮蔽内容，关闭窗口后需重新生成或粘贴。旧版 `CLB1-` 邀请需要由更新后的房主重新生成。
4. 双方使用包含已校验注入组件的发行构建并以管理员身份运行 CivLink，启动游戏并停在主菜单，再点「注入游戏」。如已启用普通注入，先点「移除注入」。Bridge 通过邀请指定的中继注册，并通过邀请指定的 STUN 尝试获取映射地址。注册超时请核对 UDP 地址、端口及 token。注册成功后写入对应 DLL 回环预设并启动注入。
5. 结束时点「移除注入」、取消勾选、切到路线 A 或正常关闭 CivLink。应用先关闭 Bridge，再卸载 DLL，最后按原字节还原写入前的 `injciv6-config.json`。如果原本没有该文件，则清理本次创建的配置。清理报错时可用「移除注入」重试。要恢复直连，取消勾选后按原方式重新注入。正常退出会停止当前会话并保留开关偏好。

房间号用于分流，同一服务器上的所有房间共享注册 token。邀请是可解码的凭据，请只发给信任的玩家。换服务器时应使用该服务器独立的 token，更新中继及 STUN 地址后重新生成邀请。部署和轮换说明见 [服务端部署](SERVER_DEPLOY.md)。

本地验证覆盖离线单测、固定 token 的生产中继实现与 STUN 的回环测试、桌面冒烟和本地回环仿真。跨公网使用、云端实测、正式 Zig 打包和实际文明 VI 进程验证待做。原配置副本存于内存，强制结束应用时无法自动还原。

方案 2（CL2 虚拟网内叠加广播补全）的 `bridge.VLANBroadcastOverlayDLLConfig(hostIP)` 仍可构造 `mode="vlan_broadcast"` 的快捷配置。桌面 Bridge 开关使用方案 1。

## 5. 本地验证命令

本机 Go 工具链位于只读参考仓库的工具目录（直接调用可执行文件，不修改参考仓库任何文件）：`D:\CivLink\CivLink-work\tools\go\bin`（Go 1.27.5）。全程使用 `-mod=vendor`、离线 `GOPROXY=off`，不下载依赖。

```powershell
$env:PATH = 'D:\CivLink\CivLink-work\tools\go\bin;' + $env:PATH
$env:GOFLAGS = '-mod=vendor'; $env:GOPROXY = 'off'
go vet ./...
go build ./...
go test ./... -count=1 -timeout 240s -skip '^TestDiagnosisFast$'
go test ./... -short -count=1
go run ./cmd/bridgelab -mode both -rounds 3
go run ./cmd/bridgelab -mode both -rounds 3 -local-relay-port 34800  # 仅绑本机 127.0.0.1:34800
go run ./cmd/bridgelab -print-config -data-port 46310 -disc-port 46320
```

`bridgelab` 只做回环模拟，不连接云服务器、不注入游戏进程、不需要管理员权限、不开 Wintun。

原生回归测试 `native/injciv6/tests/bridge_discovery.cpp` 使用内存中的 `EngineIO`，覆盖直连目的端口和原始回退、默认与自定义 Bridge 索引映射、房主应答和客机加入端口。可在仓库根目录用打包脚本使用的 Zig 工具链运行。

```powershell
New-Item -ItemType Directory -Path build -Force | Out-Null
zig c++ -target x86_64-windows-gnu -std=gnu++17 -Inative/injciv6/inc `
    native/injciv6/tests/bridge_discovery.cpp native/injciv6/src/overlay_engine.cpp `
    native/injciv6/src/icv6_config.cpp native/injciv6/src/icv6_log.cpp `
    -lws2_32 -o build/bridge-discovery-test.exe
.\build\bridge-discovery-test.exe
```

正式构建由 `scripts/package.ps1` 调用 `scripts/build-inject.ps1` 重建 DLL 和注入工具，生成 `build/inject-sha256.txt`，并用 Go 链接参数固定两个 SHA-256。

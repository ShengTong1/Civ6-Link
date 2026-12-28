# injciv6 云传输

云会话由 CivLink 宿主创建。宿主在加载 DLL 前创建 Windows 本机命名管道，使用
字节流、`PIPE_REJECT_REMOTE_CLIENTS`，并将管道 ACL 限定为当前用户 SID 和 SYSTEM。
宿主核验连接客户端的游戏 PID。DLL 核验管道服务端的 PID，再发送 Hello。宿主
验证 Hello 中的 nonce 和 generation，随后发送 Ready。DLL 核验 Ready 的
generation、peer ID 与配置角色后开放云路由。

## 配置

在 `injciv6-config.json` 顶层写入以下字段。省略 `transport` 时使用 `local`，
继续使用现有 `mode`（包括 `auto`）与网卡策略。

| 字段 | 云模式的值 |
| --- | --- |
| `transport` | `"cloud"` |
| `relay_pipe` | 本机管道短名，可写 `\\.\pipe\<name>` 全名，DLL 会移除该前缀（不区分大小写）。短名应由宿主随机生成，不能包含路径分隔符。 |
| `relay_local_nonce` | 32 个十六进制字符表示 16 字节，大小写均可。 |
| `relay_generation` | JSON 十进制无符号 64 位整数。每次创建或重建本机管道会话时严格递增。 |
| `relay_broker_pid` | JSON 十进制整数，范围为 1 到 4294967295，应等于创建管道的宿主 PID。 |
| `role` | 使用现有的 `host` 或 `client`。 |
| `game_port` | 当前进程托管游戏套接字的本地端口。 |
| `discovery_port_base` | 游戏监听或搜索的发现基址，默认 62900。云模式只承载基址起的四个索引。 |

云模式强制关闭 P2P 和 LAN 发现扇出，跳过 host 地址解析与网卡发送策略。
`host_port` 和 `bridge_discovery_base` 只供本地模式使用。云配置缺字段、配置拒绝、
握手失败或断线时托管远端流量暂停。云会话切换回本地模式，需要卸载并重新加载 DLL。
重建本机管道应同时写入新 generation 并触发现有配置重载。

## ICRL v1

24 字节定长头，所有多字节数字均为网络字节序。帧体紧跟帧头。

| 偏移 | 宽度 | 字段 |
| --- | --- | --- |
| 0 | 4 | ASCII `ICRL` |
| 4 | 1 | 版本号 1 |
| 5 | 1 | kind |
| 6 | 1 | channel。控制帧和游戏为 0，发现索引 0–3 对应 1–4。 |
| 7 | 1 | flags，v1 为 0 |
| 8 | 8 | generation |
| 16 | 4 | peer ID。Data 发送为目标、接收为来源。Hello 为 0，其余控制帧忽略。 |
| 20 | 2 | payload 长度 |
| 22 | 2 | reserved，必须为 0 |

| kind | 方向 | payload |
| --- | --- | --- |
| 1 Hello | DLL → 宿主，首帧 | 配置中的 16 字节 nonce |
| 2 Ready | 宿主 → DLL | 本机 peer ID、房主 peer ID，各 4 字节。两者均非零，仅房主角色下相同。 |
| 3 Data | 双向 | 1–4116 字节的完整 ICV6 报文 |
| 4 Disconnected | 宿主 → DLL | 空或 4 字节断开原因码 |
| 5 PeerGone | 宿主 → DLL | 4 字节失效 peer ID |
| 6 Error | 宿主 → DLL | 4 字节错误码 |

DLL 在管道线程读满帧头并校验，再按已校验的长度读取 payload。连接和 Ready
各限时 5 秒，部分帧读取和单帧写入也限时 5 秒。每向数据队列最多 256 帧或
1 MiB，字节上限含帧头。排队上限以外最多各有一帧正在进行读写。队列满时拒绝
新帧并计数。入站控制队列独立保留 32 帧，控制队列满时关闭会话。终止事件
具有独立槽位，会清除当前队列。detour 与 OverlayEngine 通过内存队列交接，
管道 I/O 由独立线程处理，停止时取消申请并收回 OVERLAPPED 后关闭句柄。

## 路由与重连

客机发现仅发房主 peer。房主按索引匹配绑定中的发现套接字，客机按索引匹配
仍在五秒搜索窗口中的客机套接字。同索引存在歧义时丢弃并计数。游戏帧投递
至当前托管的游戏套接字。来自非中继地址的 ICV6 不进入云会话。普通回环流量
和未托管的套接字仍走既有路径。

房主按 RelayPeerID 绑定每个 ICV6 VIP，PeerTable 中的 observed family、端口
与地址清零。房主单播与广播分别对相关客机单独排队。客机间 ICV6 数据经房主
转发，房主在更新存活时间、统计和转发前核验源 VIP 对应的逻辑端点。
PeerGone 清理该 peer 对应的待收发数据、发现项和游戏路由。同一 peer 和同一
ICV6 nonce 的 Join 可在 VIP 冷却期内复用原 VIP。宿主需要在 PeerGone 前清理
该 peer 的旧数据，恢复后的正常 Join 才能重新建立路由。

管道断开会清除收发状态。相同房主 peer 上的新 generation 就绪时，若游戏
套接字仍在并曾选择该房主，DLL 会通过 ICV6 Join 恢复。generation 属于同一注入
会话；换房时应重新加载 DLL。现有 v3 共享内存仍为 10304 字节，通过已有
`dll_state`、`last_error_msg` 和 `dropped_packets` 观察等待、断开、错误与丢弃。

## 构建验证

正式构建入口为 `scripts/build-inject.ps1`，继续使用 Zig 目标
`x86_64-windows-gnu`。脚本将 `relay_transport.cpp` 编入 hook DLL，并生成
现有 SHA-256 清单供 `scripts/package.ps1` 使用。

Windows 验证使用 MSVC x64 19.51.36260（工具集目录 14.51.36231）和 Windows SDK
10.0.26100.0。从 x64 开发者命令提示符在临时构建目录运行 `cl`，C++ 公共参数为
`/std:c++17 /utf-8 /EHsc /DNOMINMAX /D_WIN32_WINNT=0x0A00`，头文件路径为
`native/injciv6/inc` 和 `native/injciv6/minhook/include`。

| 产物 | 源文件与链接 |
| --- | --- |
| `hookdll64.dll` | `/LD`，使用 `build-inject.ps1` 的 DLL 和 MinHook 源列表；链接 `ws2_32.lib iphlpapi.lib advapi32.lib`。 |
| `CivLinkInject.exe` | 分别用 `/c /Fo:<object>` 编译 `cli/inject.cpp` 和 `src/inject.cpp`，给两个对象使用不同的名称；链接 `shell32.lib advapi32.lib`。 |
| `nic_policy.exe` | `tests/nic_policy.cpp`、`src/nic_policy.cpp`（两个对象名须不同）及 `src/icv6_config.cpp`；链接 `ws2_32.lib iphlpapi.lib`。 |
| `bridge_discovery.exe` | `tests/bridge_discovery.cpp` 与 `src/` 的 `overlay_engine.cpp icv6_config.cpp icv6_log.cpp`；链接 `ws2_32.lib`。 |
| `cloud_transport.exe` | `tests/cloud_transport.cpp` 加上 Bridge 测试同一组 `src/` 文件和 `src/relay_transport.cpp`；链接 `ws2_32.lib`。 |

运行 `nic_policy.exe`、`bridge_discovery.exe` 和
`cloud_transport.exe .\hookdll64.dll`。第三项会自建命名管道并把 DLL 加载到测试
进程，验证实际 Winsock detour、v3 状态和失败配置重载。


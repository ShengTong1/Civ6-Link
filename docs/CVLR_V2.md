# CVLR v2 云中继协议

CVLR v2（`CVL2`）默认监听 UDP 34800，承载 ICV6 分片。数据及线上签发的会话凭据为**明文、不加密**。无法识别的报文只丢弃并计入 `Malformed`。

HMAC 用于凭据持有者鉴权和完整性检查。能够观察传输的参与方可以读取 ICV6 内容、JOIN 成功响应中的续接凭据以及房主收到的加入凭据。观察者拿到这些凭据后能以其授权范围行事。请在可信网络上使用，并通过可信渠道分发开房凭据和邀请。房间与关联只存在于中继内存，服务重启后需要重新开房。

## 帧格式

一个 UDP 数据报对应一帧。整数使用网络字节序，头部固定 28 字节。

| 偏移 | 字段 | 长度 |
| --- | --- | --- |
| 0 | 魔数 ASCII `CVL2` | 4 |
| 4 | 版本 `2` | 1 |
| 5 | 类型 | 1 |
| 6 | 通道，控制为 255，数据为 0–4 | 1 |
| 7 | flags，必须为零 | 1 |
| 8 | srcPeer | 4 |
| 12 | dstPeer | 4 |
| 16 | seq，从 1 开始 | 8 |
| 24 | payloadLen | 2 |
| 26 | reserved，必须为零 | 2 |
| 28 | payload | payloadLen |
| 28 + payloadLen | HMAC-SHA256 标签的前 16 字节 | 16 |

HMAC 覆盖头和完整 payload。单个 UDP 数据报最多 1232 字节。未知类型、错误通道或长度、非零保留字段和序号 0 均拒绝。关联的收、发分别维护序号，收端窗口为 256，允许窗内乱序。完成鉴权、结构和方向检查后才接受序号。

密钥派生使用 HMAC-SHA256，输入为 ASCII `CivLink CVLR v2/` 加下表标签。HMAC 输出的完整 32 字节用作帧密钥。

| 阶段 | 凭据 | 客机和房主出站标签 | 服务端出站标签 |
| --- | --- | --- | --- |
| CREATE | 32 字节管理员开房凭据 | `request/client` | `request/server` |
| JOIN | 32 字节加入凭据 | `request/client` | `request/server` |
| RESUME | 32 字节原续接凭据 | `request/client` | `request/server` |
| 已建立的关联 | 本代 32 字节续接凭据 | `member/client` | `member/server` |

## 控制消息

`requestID` 是发起方生成的 16 字节随机标识。CREATE、JOIN、RESUME 请求的 srcPeer 和 dstPeer 都为零，发起方使用 seq=1。首次请求的 16 字节 cookie 置零，收到经过鉴权的 `ERROR(Cookie)` 后用同一 requestID 填入 cookie 再发送。服务端用独立随机密钥把 cookie 绑定到来源 UDP 地址、请求类型、除 cookie 之外的请求体和 15 秒时间段，接受当前及上一时间段。挑战过程本身使用无状态 cookie。完成操作才写入幂等缓存，成功结果保留 60 秒并校验请求凭据、来源和成员世代。CREATE、JOIN、RESUME 的重试复用来源 UDP 地址。普通关联控制使用出站序号，ROTATE 重试保留 requestID 并使用新的出站序号。

地址解析返回多个 A/AAAA 记录时，客户端为每个候选地址各开一个 UDP socket，在收到有效 cookie 或经鉴权的响应前按 250 ms 一段轮流探测各候选（慢而可达的地址不会因一次超时被永久丢弃），在调用方期限或总预算内循环。首个候选确认后（cookie 挑战或成功响应）关闭其余候选并固定使用该源端点、该 requestID 和该 socket；此后重试只走这一端点。因此多 A 记录只解决"连上哪个服务器"，不保证同一房间分布在多台服务器上：房间状态与缓存只在单个 `civlink-relay` 进程内，独立部署的多 A 服务器不共享房间，Join/Resume 可能先在后端收到 `RoomMissing`。部署多 A 时需保持房间粘性（同一房间由同一进程服务）。

| 类型 | 值 | payload（字段按顺序） |
| --- | --- | --- |
| CREATE | 1 | requestID(16), cookie(16) |
| JOIN | 2 | requestID(16), roomID(16), roomEpoch(8), cookie(16) |
| RESUME | 3 | requestID(16), roomID(16), roomEpoch(8), peerID(4), cookie(16) |
| OK | 4 | 握手为下表的 132 字节会话体，轮换邀请为 requestID(16), 新加入凭据(32), 邀请到期 Unix 秒(8) |
| ERROR | 5 | requestID(16), 错误码(1)，Cookie 错误另带 cookie(16) |
| PING | 6 | 8 字节客户端时间戳（Unix 纳秒） |
| PONG | 7 | 原样返回 PING 的 8 字节体 |
| LEAVE | 8 | 空，房主离开时关房 |
| CLOSE | 9 | 房主请求为空，服务端通知带原因码(1) |
| PEER_GONE | 10 | 永久移除的客机 peerID(4)，通知房主 |
| DATA | 11 | 一片 ICV6 内层数据 |
| ROTATE_INVITE | 12 | requestID(16)，限房主 |

握手成功响应的 srcPeer 为 0，dstPeer 为分配的成员，seq 回显请求序号。握手错误的两端 peer 字段为 0。已建立关联之后，客户端控制请求的 srcPeer 为自己的 peerID，dstPeer 为 0，服务端控制消息反向填写。房主和客机使用各自的关联密钥。握手 OK 的字段如下。

| 偏移 | 字段 |
| --- | --- |
| 0 | requestID (16) |
| 16 | roomID (16) |
| 32 | roomEpoch (8，随机非零) |
| 40 | peerID (4) |
| 44 | hostPeerID (4，首版固定为 1) |
| 48 | 关联世代 (4，从 1 开始，每次续接增加 1) |
| 52 | 房间到期时间 (8，Unix 秒) |
| 60 | 邀请到期时间 (8，Unix 秒，客机为零) |
| 68 | 此成员的续接凭据 (32) |
| 100 | 加入凭据 (32，客机为全零) |

错误码 1 未授权，2 房间不存在或 epoch 不符，3 房间、邀请或续接时限已过，4 容量已满，5 版本不支持，6 限流，7 无效操作，8 已断开，9 需要回显 cookie。部分在鉴权前就能确定的错误使用全零 HMAC 密钥并回显 requestID，只能用于当前握手的失败提示。成功、cookie 挑战和已建立关联的消息使用相应凭据派生的密钥。服务端可直接丢弃超出限额或无法识别的包。

## 转发、分片和限额

- 每房拥有独立的 peerID 空间。房主与客机之间逐一单播，客机之间由游戏房主转发。服务器以关联确定来源，校验 srcPeer 和目标角色，广播 `dstPeer=0` 禁用。ICV6 的 VIP 及游戏状态由实际游戏房主管理。
- 通道 0 用于游戏，1–4 用于发现请求和应答。ICV6 内层片头固定 24 字节，内外通道须一致，内层 sessionID 等于发送方关联世代。同一世代中的 msgID 在所有通道上单调分配。片有效载荷默认最多 1136 字节，默认 UDP DATA 总长最多 1204 字节。完整 ICV6 长度为 1–4116 字节，4117 字节明确拒绝。缺片丢弃整帧，无数据重传。
- 默认每 5 秒带抖动心跳，15 秒无应答进入重连。服务端 45 秒无有效流量后释放地址绑定，再保留成员 60 秒。RESUME 保持 peerID 并旋转续接凭据，使旧地址和密钥失效。客户端更换 UDP socket，清空本地接收缓冲和重组状态，接收端见到更新的发送者世代即清理该发送者的旧片，并拒绝更旧世代。重连采用 0.5–8 秒抖动退避。
- 默认 64 房、512 个成员（含续接保留成员）、每房最多 16 人（含房主）。房间默认 24h，邀请默认 4h。房主离开或超过续接期限即关房。邀请超时只影响新加入。
- 默认每成员每方向 250 包/秒、256 KiB/s，单房出站 4000 包/秒、4 MiB/s，均允许两秒突发。按实际转发片的 UDP 长度计账。握手按来源 IP 8 包/秒、全局 128 包/秒（两秒突发），缓存上限 4096 项。关联控制流量另行计限，数据路径同步转发，避免用户态出站积压。客户端最多缓存 128 条完整数据报和 128 个组装项，每源最多 16 个未完成组装，默认 3 秒超时。

## CLB3 邀请和 Go 接口

CLB3 使用 `CLB3-` 加无填充 base64url 编码的 UTF-8 JSON，整个邀请最多 1024 字节。七个字段各出现一次。

| 字段 | 格式 |
| --- | --- |
| `v` | JSON 整数 3 |
| `relay_profile` | 小写 DNS 标签形态的 profile ID |
| `relay_endpoint` | 公网主机名或 IP 加数值 UDP 端口，IPv6 地址用方括号 |
| `room_id` | 16 字节 roomID 的 32 位小写十六进制文本 |
| `room_epoch` | 非零 u64 十进制字符串 |
| `join_cap` | 32 字节加入凭据的无填充 base64url |
| `expires_at` | JSON 整数，Unix 秒 |

邀请仅授权加入对应房间。通过已确认的 profile 和地址使用邀请，CLB3 不赋予地址信任。使用 `Dial` 的 `ClientConfig.Invite` 路径时，客户端要求选定地址与邀请一致并过滤 DNS 返回的私有地址。直接通过显式端点使用客户端库支持本机和私有环境的测试。

- `Dial(ctx, ClientConfig) (*Client, error)` 配置服务器地址、可选管理员开房凭据或邀请、可选 Windows `netx.NICSelection`。该 context 控制客户端整个生命周期，每项操作可以传入独立超时。默认系统路由，Windows 固定网卡通过 `netx.ListenPinnedUDP` 绑定和检查入口。
- `CreateRoom(ctx)`、`JoinRoom(ctx, Invite)`、`Resume(ctx)`、`ResumeSession(ctx, Session)` 和 `RotateInvite(ctx)` 均返回 `(Session, error)`。配置了 `ClientConfig.Invite` 时可传入零值 `Invite{}` 使用该邀请。房主使用 `Session.Invitation(profile, endpoint)` 和 `EncodeInvite` 生成 CLB3，客机用 `DecodeInvite` 解析。
- `SendICV6(dstPeer uint32, channel byte, payload []byte) error`、`RecvICV6(ctx) (Datagram, error)` 提供完整报文接口。收到的数据报带 srcPeer 和 channel。`PeerGone() <-chan uint32` 向房主报告永久离开的客机，`Snapshot() ClientStats` 查询计数、在线状态、RTT 和队列长度。
- `Leave() error`、房主专用 `EndRoom() error` 发送控制通知并释放连接。`Close()` 仅释放本机资源，房间成员按闲置和续接规则清理。`Done() <-chan struct{}` 提供关闭信号。后续桌面和 DLL 传输层可通过这些接口接入。

# cloudlab — CVLR v2 云中继测试工具

`cmd/cloudlab` 是 CVLR v2（云中继）的独立测试工具，一个二进制、`-mode` 选择运行方式，供本机仿真和之后 M5 跨公网验收使用。它只依赖 `core/relay` 的客户端/服务端 API，不修改任何已有代码。

## 模式

### `-mode local`（本机仿真，默认）

在进程内用 `127.0.0.1:0` 随机端口启动一个本地 CVLR v2 中继（测试用管理员凭据，非生产），驱动 1 个房主 + `-guests N` 个模拟客机（每个独立 Client/UDP socket）。覆盖：

- 房主 CreateRoom、CLB3 编解码往返、客机 Invite JoinRoom；
- 负面用例：错误管理员凭据、篡改邀请、错误 roomEpoch 均被拒；
- 数据面：channel 0 与 1..4 上，1/1135/1136/1137/1200/4096/4116 字节逐字节往返校验，4117 拒绝；
- 客机→客机被客户端拒绝、客机→房主→客机转发语义；
- 多房间隔离（第二房间数据不串入第一房间）；
- 生命周期：RESUME 重连后 peerID 不变、世代递增、继续收发。

输出断言统计与 `CLOUDLAB ALL PASS` / `CLOUDLAB FAIL`，失败退出码非 0。

```sh
go run ./cmd/cloudlab -mode local -guests 3
go run ./cmd/cloudlab -mode local -guests 15          # 16 人容量快速轮
go run ./cmd/cloudlab -mode local -guests 3 -rounds 3 -verbose
```

### `-mode host` / `-mode guest`（跨公网验收，本任务用本机回环自测）

- host：用 `-admin-credential-file` 读取 32 字节 hex 管理员凭据（内容不打印），在显式 `-relay` 上 CreateRoom，打印 CLB3 邀请（可 `-invite-out` 写文件），等待客机，收满 `-samples` 或 `-duration` 后打印 SUMMARY。
- guest：用 `-invite <CLB3>` 加入，向房主发带序号的样本并测量 RTT（房主回显），打印 SUMMARY。
- 双方按序号互发请求/应答，各自只按**自己的 seq** 匹配回显，统计每方向样本数、匹配数、丢包、重复、RTT P50/P95/min/max、字节/包数。`-json` 输出机器可读摘要。
- 必须显式传 `-relay`，绝不连接默认云主机；代码中无生产管理员凭据。

#### 样本协议与测量定义（修复后）

每个数据报带 12 字节固定头：`magic "CLS1"`、`kind`（1=request 请求 / 2=echo 回显）、`origin`（uint16，哪一端发起）、`seq`（uint32，该 origin 的单调序号），其后为确定性填充至 `-payload-size`。规则：

- 发送方每发一个样本先登记 `(seq, 发送时间)`；**只有携带自己 origin+seq 的 echo 才计入匹配 RTT**，对端发来的 request 绝不计作自己的回显。
- 收到 request 时原样回显（`kind` 翻为 echo，保留 origin+seq），供对端匹配。
- 统计字段：
  - `sent`：本端发出的样本数；
  - `recv`：本端收到的所有数据报数（request + echo）；
  - `matched`：收到对应自己 seq 回显的样本数；
  - `lost = sent - matched`（下限 0），`loss% = lost/sent`；
  - `dup`：重复回显（同一 seq 已匹配过）或从未发送过的 seq 的杂散回显，**不计入 matched**；
  - `rtt_count == matched`；RTT 从 matched 样本计算 `p50/p95/min/max`（无匹配时为 0）。
- 双向测量：host 也发样本、guest 也回显，但各自统计只按自己的 seq 匹配，互不混淆。
- 固定 `-samples` 跑完后，接收侧在短暂 grace（约 300ms）后停止，不再空等整个 `-duration`。

SUMMARY 行示例（字段名与 JSON 一致）：

```
SUMMARY mode=guest relay=43.155.178.217:34800 channel=0 payload=1136 sent=300 recv=612 matched=300 lost=0 loss=0.00% dup=0 bytes=... packets=... rtt_count=300 p50=..ms p95=..ms min=..ms max=..ms elapsed=..ms
```

JSON 字段：`mode relay channel payload_size sent recv matched lost loss_pct dup bytes packets rtt_count rtt_p50_ms rtt_p95_ms rtt_min_ms rtt_max_ms elapsed_ms`。

```sh
# 本机回环自测（两个进程 + 本地测试中继）
# admin.txt 包含测试用的 64 位十六进制开房凭据，权限设为 0600
CIVLINK_CLOUD_ADMIN="$(cat admin.txt)" civlink-relay -relay-bind 127.0.0.1:34800 &
cloudlab -mode host  -relay 127.0.0.1:34800 -admin-credential-file admin.txt \
         -invite-out invite.txt -duration 10s -samples 80 -allow-loopback &
# 在 host 写出 invite.txt 后，于另一个终端执行 guest
cloudlab -mode guest -relay 127.0.0.1:34800 -invite "$(cat invite.txt)" \
         -duration 10s -samples 80 -allow-loopback
```

`-allow-loopback` 说明：CLB3 只接受公网形态的 `relay_endpoint`，回环地址无法编码。该标志让 host 在 CLB3 中嵌入占位公网端点、guest 用真实 `-relay` 覆盖，从而支持本机两进程自测。公网模式使用与 CLB3 一致的 `-relay`。CVLR v2 数据明文传输，请仅在可信环境中测试。

## 主要 flag

| flag | 模式 | 含义 |
| --- | --- | --- |
| `-mode` | 全部 | `local`（默认）/`host`/`guest` |
| `-guests` | local | 客机数 1..15（含房主 ≤16） |
| `-rounds` | local | 数据面波次 |
| `-verbose` | local | 打印每条断言 |
| `-timeout` | 全部 | 整体墙钟预算（默认 60s） |
| `-relay` | host/guest | 中继 `host:port`（必填） |
| `-admin-credential-file` | host | 管理员凭据文件（内容不打印） |
| `-invite` / `-invite-out` | guest / host | CLB3 邀请读/写 |
| `-duration` / `-samples` / `-interval` | host/guest | 时长/样本数/间隔 |
| `-payload-size` | host/guest | ICV6 载荷字节 1..4116（默认 1136） |
| `-channel` | host/guest | 数据通道 0..4（默认 0） |
| `-json` | host/guest | JSON 摘要 |
| `-allow-loopback` | host/guest | 允许回环/私有 `-relay` 自测 |

## 测试

```sh
go test ./cmd/cloudlab -count=1
```

`TestLocalSmoke` 以 2 客机跑一轮快速冒烟；`-short` 下跳过。`TestSampleProtocol` 校验样本头编解码与 seq 匹配分类（对端 request 不计回显、重复/杂散回显计 dup）。`TestNetModeLoopbackStats` 是统计/竞争回归：本机 host/guest 经本地中继跑 200 样本×1136B，断言两端 `matched==sent`、`loss=0`、`rtt_count==matched`、p95 合理；`-count N` 多次运行不 flaky。

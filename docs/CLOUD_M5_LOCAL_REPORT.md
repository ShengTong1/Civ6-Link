# M5 跨公网实测摘要（CVLR v2 云中继）

完整报告与原始日志见证据目录 `D:\CivLink\test-evidence\cloud-relay-v2-20261228\`（`REPORT.md`）。本文件为摘要，不含任何凭据或邀请值。

## 结论

**通过**。云主机 `43.155.178.217`（civlink-relay v2.0.4-m3，cloud_v2 启用，UDP 34800+3478）做房主，本机家庭宽带 NAT 后（公网出口 20.78.103.120）做客机，经公网 UDP 34800 的 CVLR v2 云中继完成 CreateRoom / CLB3 邀请 / JoinRoom / 双向数据往返。修复 cloudlab 测量缺陷后，RTT 与丢包均为**可靠测量**：真实跨公网 RTT P50 约 306~329ms，真实丢包约 1~3%，中继侧 `SendErrors=0`。

## 测量修复（本轮）

首轮 cloudlab 的 host/guest 测量有 bug：`received` 含对端回显导致 `loss` 恒为 0；RTT 回显与常驻 responder goroutine 竞争导致 `rtt_count` 仅 1~3、RTT 不可靠。已重写 `cmd/cloudlab` netmode 为按 `(origin, seq)` 匹配的样本协议：发送方登记 `(seq, 发送时间)`，只有携带自己 origin+seq 的回显计入匹配 RTT；对端 request 不计回显；重复/杂散回显计 `dup` 不计 matched；`lost = sent - matched`，`rtt_count == matched`。详见 `docs/CLOUDLAB.md`。提交 `lab: fix cloudlab netmode seq-matched loss/RTT measurement`。

## 修复后实测结果（模拟器合成 ICV6 数据）

| 场景 | 载荷 | 样本 | guest sent/matched/lost | host sent/matched/lost | guest RTT P50/P95/max | 时长 |
| --- | --- | --- | --- | --- | --- | --- |
| 单客机 | 1136B | 300 | 300/293/7 (2.33%) | 300/292/8 (2.67%) | 325.8/336.2/345.6ms | 6.3s/32.9s |
| 单客机（分片） | 4096B | 100 | 100/98/2 (2.0%) | 100/99/1 (1.0%) | 307.0/307.9/312.0ms | 2.3s/20.0s |

- RTT 为真实跨公网往返（家庭宽带到腾讯云），抖动小；`rtt_count == matched`，不再是首轮 1~3 个样本。
- 真实丢包约 1~3%，属公网 UDP 正常水平；中继侧 `SendErrors=0`、`Unroutable=0`、`Malformed=0`，丢包发生在公网链路/端点而非中继转发错误。
- 4096B（超 MTU，分片/重组）经公网往返可用。

## 回归

`go vet ./...`、`go build ./...`、`go test ./... -count=1 -timeout 300s -skip '^TestDiagnosisFast$'`、`go test ./... -short -count=1`、`go run ./cmd/bridgelab -mode both -rounds 3`、`go run ./cmd/cloudlab -mode local -guests 3`（asserts=100 fails=0 / ALL PASS）全部通过。新增 `TestNetModeLoopbackStats`（200 样本×1136B 本机回环，断言 matched==sent、loss=0、rtt_count==matched、p95 合理），`-count=5` 无 flaky。

## 安全

云中继 v2 数据面**明文不加密**；管理员凭据与 CLB3 邀请未进入本文件/报告/日志，测试后临时文件（云主机 `/tmp/admin.txt`、邀请文件、二进制、日志）已清理；服务保持 active，旧 token 未改。

## 待办

真实游戏联机、两家庭 NAT 互测、16 人公网压测、更长时间序列的抖动分布评估。

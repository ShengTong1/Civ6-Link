# M5 跨公网实测摘要（CVLR v2 云中继）

完整报告与原始日志见证据目录 `D:\CivLink\test-evidence\cloud-relay-v2-20261228\`（`REPORT.md`）。本文件为摘要，不含任何凭据或邀请值。

## 结论

**通过**。云主机 `43.155.178.217`（civlink-relay v2.0.4-m3，cloud_v2 启用，UDP 34800+3478）做房主，本机家庭宽带 NAT 后（公网出口 20.78.103.120）做客机，经公网 UDP 34800 的 CVLR v2 云中继完成 CreateRoom / CLB3 邀请 / JoinRoom / 双向数据往返，所有实测轮次丢包 0、中继 SendErrors=0。

## 实测结果（模拟器合成 ICV6 数据）

| 场景 | 载荷 | 样本 | guest sent/recv/lost | host sent/recv/lost | 时长 |
| --- | --- | --- | --- | --- | --- |
| 单客机 | 1136B | 300 | 300/1353/0 | 300/1571/0 | 90s/120s |
| 单客机（分片） | 4096B | 100 | 100/161/0 | 100/203/0 | 60s/90s |
| 两客机并发 | 1136B | 各100 | A 100/380/0, B 100/283/0 | 200/710/0 | 60s/90s |

- 丢包全部 0；4096B 分片/重组经公网可用；两客机并发经中继可用。
- RTT 统计因 cloudlab 回显接收与 responder goroutine 竞争而不可靠（rtt_count 仅 1~3），仅供参考，不据此判定网络质量。

## 回归

`go vet ./...`、`go build ./...`、`go test -skip TestDiagnosisFast -short ./...`、`go run ./cmd/cloudlab -mode local -guests 3`（asserts=100 fails=0 / ALL PASS）全部通过。

## 安全

云中继 v2 数据面**明文不加密**；管理员凭据与 CLB3 邀请未进入本文件/报告/日志，测试后临时文件已清理；服务保持 active，旧 token 未改。

## 待办

真实游戏联机、两家庭 NAT 互测、16 人公网压测、可靠 RTT/抖动测量（需先修 cloudlab RTT 竞争）。

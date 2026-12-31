# CivLink 云中继服务端部署

`civlink-relay` 运行 CVLR v2，默认监听 `0.0.0.0:34800/UDP`。房主和客机都主动连接中继。云安全组和主机防火墙仅需允许参与联机的客户端访问入站 UDP 34800。

**CVLR v2 明文传输，不加密。** HMAC 用于完整性和鉴权。能够监听流量的一方可读取游戏数据及线上签发的加入、续接凭据。请限制中继入口，并通过可信渠道分发开房凭据和邀请。日志记录汇总计数，凭据、地址和游戏载荷应留在会话内。

## 离线安装

支持 Linux x86_64 和 aarch64。需要 systemd、常规 GNU 用户态工具、`ss`（iproute2）、`flock`（util-linux）和 `useradd`。归档内包含静态 Go 二进制。

1. 用 `uname -m` 检查架构。为 x86_64 选择 `linux-amd64`，为 aarch64 选择 `linux-arm64`。从可信渠道取得对应归档和外层 `SHA256SUMS`。
2. 核对哈希后解包并安装。以下为 amd64 示例。

   ```sh
   sha256sum civlink-relay-server-v2.0.3-linux-amd64.tar.gz
   mkdir civlink-relay-v2.0.3
   tar -xzf civlink-relay-server-v2.0.3-linux-amd64.tar.gz -C civlink-relay-v2.0.3
   cd civlink-relay-v2.0.3
   sudo ./relay-install.sh
   ```

3. 在云安全组和主机防火墙允许可信来源访问 UDP 34800。安装脚本会打印适用的防火墙命令示例，规则由管理员配置。
4. 检查服务和监听。仅在私密终端查看最后一条命令的凭据。

   ```sh
   sudo systemctl status civlink-relay.service
   sudo ss -lunp 'sport = :34800'
   sudo journalctl -u civlink-relay.service -n 80 --no-pager
   sudo cat /etc/civlink-relay/cloud.env
   ```

脚本检查包内 SHA-256 和 UDP 端口归属，安装至 `/usr/local/lib/civlink-relay/civlink-relay`，服务以专用系统账号运行。首次安装生成 `CIVLINK_CLOUD_ADMIN`，保存在 root 所有、权限为 0600 的 `/etc/civlink-relay/cloud.env`。systemd 通过 `EnvironmentFile` 读取凭据。

## 房间与运维

- 房主在桌面「云中继」填写中继的 `host:port`（IPv6 使用 `[地址]:端口`）和开房凭据中等号后的 64 位十六进制值。创建房间后私发 CLB3 邀请，客机凭邀请加入。房主可轮换邀请，从而撤销先前的加入凭据。参见[桌面说明](CLOUD_UI.md)和[协议说明](CVLR_V2.md)。
- 默认每房 16 人（含房主）、最多 64 房及 512 个成员。每成员每方向限 250 包/秒与 256 KiB/s，每房出站限 4000 包/秒与 4 MiB/s。用 `civlink-relay --help` 查看容量、限流与超时选项。
- `sudo ./relay-install.sh --upgrade` 替换服务二进制与 unit，保留已有开房凭据。脚本检查服务进程持有 UDP 34800，启动失败会恢复上次的二进制和 unit。
- `sudo ./relay-install.sh --uninstall` 停用服务并移除二进制与 unit。重装会复用保留的凭据。轮换凭据时，用系统随机源生成 32 字节的十六进制值，原子替换 `cloud.env` 并保持 root 所有和 0600 权限。重启、轮换和升级都会结束内存中的房间，维护后请房主重新开房。
- 自定义监听可用 systemd drop-in 重设 `ExecStart`，再为新命令传入 `--relay-bind IP:PORT`。默认安装脚本按 UDP 34800 检查端口和就绪状态，自定义端口由管理员按实际监听验证。
- 中继域名若配置多个 A/AAAA 记录，客户端会在未确认前轮流尝试各候选并最终固定到确认的那台。但房间、成员和幂等缓存只存在于单个 `civlink-relay` 进程内存中：多台独立进程不共享房间，Join/Resume 可能在没有该房间的实例上得到 `RoomMissing`。多 A 部署须保持房间粘性（同一房间由同一进程/同一地址服务，例如只发布一个地址或由同一实例承接），或改用单地址部署。

| 现象 | 检查项 |
| --- | --- |
| 端口占用 | 用 `sudo ss -uanp 'sport = :34800'` 确认占用进程。升级只允许当前 unit 的主进程占用该端口。 |
| 启动失败 | 从 `journalctl` 查看错误，并核对架构、绑定地址、凭据文件和格式。 |
| 客户端无法连接 | 核对公网地址、UDP 端口、云安全组及主机防火墙。 |
| 房间不存在、凭据无效或邀请过期 | 核对客户端的凭据和邀请，按需重新开房或轮换邀请。 |

## 只读管理接口（默认关闭）

`civlink-relay` 可选地启动一个**只读** HTTP 管理接口，用于查看房间、人数、在线成员与到期时间。它**默认关闭**：不传 `--admin-listen` 时不会新增任何监听，行为与之前完全一致。

- 仅 `GET`。`GET /v1/health`、`GET /v1/stats`、`GET /v1/rooms`、`GET /v1/rooms/{room_id}`；其他方法一律 `405`（`Allow: GET`）。没有 POST/PUT/DELETE，不会修改房间状态。
- **只监听回环**：`--admin-listen` 只接受 `127.0.0.1:端口` 或 `[::1]:端口`；`0.0.0.0`、`::`、私网或公网地址会在启动时直接失败。
- **绝不返回凭据/密钥/原始地址**。`room_id` 默认遮蔽为前 8 位十六进制加 `…`；只有本机请求加 `?full=1` 才返回完整 id（例：`curl 'http://127.0.0.1:34801/v1/rooms?full=1'`）。不提供 RTT/丢包（服务端不持有这些统计），如实给出 `online`、`last_seen_age_s`、`generation`、`idle_deadline_at`、`expires_at` 等。
- 每次 `/v1/*` 访问写一行结构化审计日志（`remote`、`path`、`status`、`duration_ms`），不记查询参数与响应体。

> **安全警告**：**禁止**把 `--admin-listen` 绑到非回环地址；**不要**为管理端口放行防火墙或云安全组（`ufw allow 34801`、`firewall-cmd --add-port=34801/tcp` 都不要做）。管理接口**没有线上鉴权**，信任只来自「回环 + SSH」。**不要**复用开房凭据 `CIVLINK_CLOUD_ADMIN` 做管理鉴权。

启用方式：用 systemd drop-in 追加参数（不改发行包 unit，等价于默认仍关闭）。

```ini
# /etc/systemd/system/civlink-relay.service.d/admin.conf
[Service]
ExecStart=
ExecStart=/usr/local/lib/civlink-relay/civlink-relay --relay-bind 0.0.0.0:34800 --admin-listen 127.0.0.1:34801
```

```sh
sudo mkdir -p /etc/systemd/system/civlink-relay.service.d
sudoedit /etc/systemd/system/civlink-relay.service.d/admin.conf   # 粘贴上面的内容
sudo systemctl daemon-reload
sudo systemctl restart civlink-relay.service
sudo ss -ltnp 'sport = :34801'   # 应只见 127.0.0.1:34801，绝无 0.0.0.0
```

本机访问与远程运维（经 SSH 隧道，不新增公网端口）：

```sh
curl -s http://127.0.0.1:34801/v1/health
curl -s http://127.0.0.1:34801/v1/stats
curl -s http://127.0.0.1:34801/v1/rooms
sudo /usr/local/lib/civlink-relay/civlink-relay rooms              # 本机只读子命令

# 在运维机上开隧道后访问（等价于在服务器本机 curl）：
ssh -N -L 34801:127.0.0.1:34801 <user>@<服务器地址>
curl -s http://127.0.0.1:34801/v1/rooms
civlink-relay rooms --addr 127.0.0.1:34801 --json
```

回滚：删除 drop-in 后 `sudo systemctl daemon-reload && sudo systemctl restart civlink-relay.service`，管理端口消失，UDP 34800 不受影响。`relay-install.sh --upgrade` 只替换 unit 与二进制，**保留**已放置的 drop-in。

> **部署注意**：现场部署可能把凭据文件命名为 `/etc/civlink-relay/relay.env`，而仓库 unit 使用 `/etc/civlink-relay/cloud.env`。改用 drop-in 时不要顺带改动 `EnvironmentFile`；沿用机器上已有的路径，否则升级/重启后服务可能因找不到凭据文件而无法启动。

管理子命令 `civlink-relay rooms [--addr 127.0.0.1:34801] [--json] [--watch]` 在管理接口未开启时打印提示并以退出码 `2` 退出；它只读且不输出凭据。

## 本地构建归档

在仓库根目录使用 PowerShell、Go 和支持 mtree 的 bsdtar（Windows 自带的 `tar.exe` 可用）。

```powershell
.\scripts\build-relay-package.ps1 -Go go -Version v2.0.3
```

脚本使用仓库内的 vendor 依赖，并输出至 `dist/relay-server/`。每个归档包含 `ARCH`、二进制、安装脚本、systemd unit、部署与协议说明及包内 `SHA256SUMS`。输出目录的 `SHA256SUMS` 对应两个归档。

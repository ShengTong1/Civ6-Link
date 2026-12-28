# CivLink B 线服务端部署

`civlink-relay` 在同一进程中运行 CVLR v1 UDP 中继和 STUN Binding 应答器。Bridge 客户端经 CVLR 注册、交换打洞信令，直连不可用时经中继传输。STUN 返回客户端 UDP 套接字的公网映射地址，是否能打通取决于双方的 NAT 和防火墙。

| 线路 | 服务 | 默认监听 | 云安全组和主机防火墙 |
| --- | --- | --- | --- |
| B | CVLR v1 中继和打洞信令 | `0.0.0.0:34800/UDP` | 允许参与联机的客户端访问 |
| B | RFC 5389 STUN Binding | `0.0.0.0:3478/UDP` | 客户端配置使用这台 STUN 时放行 |
| A | EasyTier Hub QUIC | `0.0.0.0:34837/UDP` | 仅运行 A 线 Hub 时按其部署配置放行 |
| A | EasyTier Hub RPC | `127.0.0.1:34838/TCP` | 保持回环访问 |

A、B 两线使用独立协议和服务，可以部署在同一台机器。B 线打洞使用本机的 STUN 时，需要同时放行 **34800/UDP 和 3478/UDP**。使用独立 STUN 时，仅在对应 STUN 服务器放行其端口，B 线中继服务器仍须放行 34800/UDP。

## 离线安装

适用于 x86_64 或 aarch64 的 Linux 主机，安装脚本要求以 systemd 为系统服务管理器，且系统已有常规 GNU 用户态工具、`ss`（iproute2）、`flock`（util-linux）和 `useradd`（shadow-utils/passwd）。Ubuntu、Debian、Rocky 和使用 systemd 的 CentOS 均使用同样的流程。旧版 systemd 支持的沙箱指令较少。服务二进制为 `CGO_ENABLED=0` 的静态 Go 构建，服务器无需 Go 或网络下载。

1. 用 `uname -m` 选择安装包，`x86_64` 对应 `linux-amd64`，`aarch64` 对应 `linux-arm64`。上传对应归档，也通过可信渠道取得外层 `SHA256SUMS` 或公布的哈希。
2. 在服务器上校验、解包并安装。以下以 amd64 为例。

   ```sh
   sha256sum civlink-relay-server-v2.0.3-linux-amd64.tar.gz
   mkdir civlink-relay-v2.0.3
   tar -xzf civlink-relay-server-v2.0.3-linux-amd64.tar.gz -C civlink-relay-v2.0.3
   cd civlink-relay-v2.0.3
   sudo ./relay-install.sh
   ```

3. 在云控制台的实例安全组放行入站 UDP 34800 和 3478。为主机防火墙选择对应的入站规则。规则来源优先限制为已知的客户端公网地址或网段。安装脚本打印检测到的 UFW 或 firewalld 命令示例，防火墙规则由管理员设置。
4. 检查监听、日志和 token。最后一条命令只在私密终端运行。

   ```sh
   sudo systemctl status civlink-relay.service
   sudo ss -lunp 'sport = :34800 or sport = :3478'
   sudo journalctl -u civlink-relay.service -n 80 --no-pager
   sudo cat /etc/civlink-relay/relay.env
   ```

安装会校验包内文件的 SHA256，检查端口归属，创建专用的 `civlink-relay` 系统账号，并将程序放在 `/usr/local/lib/civlink-relay/civlink-relay`。首次安装生成随机非零十进制 u64 token，由 root 持有且文件权限为 0600。systemd 通过 `EnvironmentFile` 将 token 传给进程。服务命令行和日志均不包含 token。服务以非 root 账号运行，清空 capability 边界集，限制套接字地址族并开启 `NoNewPrivileges`、`ProtectSystem=strict` 等加固。

命令支持 `--help`、`--version`、`--relay-bind IP:PORT`、`--stun-bind IP:PORT`（使用 `off` 可单独禁用一路）。可用 `[IPv6地址]:端口` 显式绑定 IPv6，并配置对应的云网络和防火墙。需要自定义监听时，用 `sudo systemctl edit civlink-relay.service` 新增 drop-in，先写空的 `ExecStart=`，再写带自定义绑定的新 `ExecStart`。安装脚本的端口检查和就绪确认基于默认两路端口。使用自定义绑定的服务应由管理员按实际端口手工维护。命令行也支持 `--token`，部署建议交由 systemd 从环境文件读取，避免把 token 暴露在进程参数中。

## 客户端和房间邀请

1. 房主进入桌面端「开始联机 → 路线 B → 中继设置」，把服务器的公网主机名或 IP 加实际中继 UDP 端口填为中继地址，例如 `relay.example.com:34800`。IPv6 格式为 `[IPv6地址]:端口`。
2. 从 `/etc/civlink-relay/relay.env` 获取 `CIVLINK_RELAY_TOKEN=` 后的十进制数，粘贴到 token 密码框。要使用同一服务器上的 STUN，在 STUN 栏填公网 `地址:3478`（或实际监听端口），替换预设。可用逗号或空格分隔多个 STUN 地址，留空会跳过 STUN 查询。点击「保存」。
3. 双方开启 Bridge，并选好房主或客机。房主生成并复制 `CLB2-` 邀请，只发给信任的玩家。客机粘贴即可使用同一中继、token、STUN 列表和房间号。房主和客机需使用支持 CLB2 的客户端，旧 CLB1 邀请请重新生成。注入和停止步骤见 [桌面 Bridge 工作流](BRIDGE_M2.md#可选开关与回滚)。

每个服务进程只有一个注册 token，持有者可注册到该实例上的任何房间。房间号用于 CVLR 分流。token 可从邀请解码，且 CVLR 注册在网络上以明文传输。请私发邀请并限制 UDP 中继端口的入站来源。每台独立部署的服务器应使用自己的 token。切换服务器时更新房主设置里的中继地址、token 及 STUN 列表，再重新生成并分发邀请。

## 升级、卸载和轮换 token

- 在新版本归档的解包目录中运行 `sudo ./relay-install.sh --upgrade`。脚本保留原 token，替换二进制和 unit 后重启，检查服务进程持有两个 UDP 监听。就绪检查失败时恢复此前文件。升级会短暂中断中继，建议选择联机窗口之外的时间。
- 运行 `sudo ./relay-install.sh --uninstall` 停用服务并移除 unit 和二进制。保留配置、专用系统账号及自行创建的 systemd drop-in。重新安装会复用原 token。
- 轮换 token 时，用 `sudo -i` 在私密终端进入 root shell，执行以下命令。重启会清空注册表。房主随后在桌面「中继设置」中保存新 token，重新生成并分发受影响的邀请。

  ```sh
  umask 077
  token=$(od -An -N8 -tu8 /dev/urandom | tr -d '[:space:]')
  case "$token" in
      ''|0|*[!0-9]*) echo '未生成有效 token，请重试' ;;
      *)
          tmp=$(mktemp /etc/civlink-relay/.relay.env.XXXXXX) &&
          printf 'CIVLINK_RELAY_TOKEN=%s\n' "$token" > "$tmp" &&
          mv -f "$tmp" /etc/civlink-relay/relay.env &&
          systemctl restart civlink-relay.service
          ;;
  esac
  unset token tmp
  ```

## 运行和排障

| 现象 | 检查项 |
| --- | --- |
| 安装报端口已占用 | 用 `sudo ss -uanp 'sport = :34800 or sport = :3478'` 查看进程。若已有旧版 relay 或 STUN，先安排迁移或改端口。升级只允许本 unit 的主进程占用默认端口。 |
| 服务启动失败 | 查看 `sudo journalctl -u civlink-relay.service -n 80`，核对架构、unit 配置、冲突和 token 格式。token 范围为 1 至 18446744073709551615。 |
| CVLR 返回错误码 2，或桌面 Bridge 注册超时 | 核对中继公网地址、UDP 端口和防火墙，并用当前 `CIVLINK_RELAY_TOKEN` 重新生成邀请。 |
| 服务运行但无流量 | 核对客户端使用的公网地址、端口和协议，以及云安全组与主机防火墙。日志每分钟记录累计 CVLR 注册、转发、丢弃和 STUN 应答数。仅产生 STUN 应答表示 STUN 路径可达，应继续检查 CVLR 34800。 |
| 可中继但打洞失败 | 检查双方 Bridge 的 STUN 配置和对应端口，核对 NAT 类型、客户端防火墙和候选地址的入站可达性。继续使用 relay 回退路径。 |

生产 relay 按 CVLR v1 使用固定 24 字节头、8 字节大端 token 和 1376 字节载荷上限。注册后的心跳与数据来自原 UDP 端点，45 秒无活动即失效。广播改写目标 peer 并跳过发送端。CVLR v1 的 token 是共享注册凭据，线上的注册和数据均为明文。把 token 和邀请作为秘密分发，限制入站来源，定期核查版本并在维护窗口安排升级。STUN 是基本的无鉴权 Binding 服务，按需对可信客户端开放。健康信息通过 systemd 状态和日志提供。

## 本地重建发布包

在仓库根目录使用 PowerShell、Go 和支持 mtree 的 bsdtar。Windows 自带的 `tar.exe` 可用，Linux 上可用 `-Tar bsdtar` 指定已安装的工具。

```powershell
.\scripts\build-relay-package.ps1 -Go D:\CivLink\CivLink-work\tools\go\bin\go.exe -Version v2.0.3
```

构建走本地 vendor，输出到 `dist/relay-server/`。每个归档带有其架构标记、Linux 二进制、安装脚本、systemd unit、本文（`README.md`）及包内 `SHA256SUMS`。目录中的外层 `SHA256SUMS` 对应两个归档。

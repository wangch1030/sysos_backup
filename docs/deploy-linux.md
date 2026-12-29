# Linux 服务器部署指南

本文面向**把 sysos_backup 部署到 Linux 服务器**的运维者：一台服务器做备份服务端
（一体机角色），若干台 Linux 服务器作为被备份的客户端。原理见
[principles.md](principles.md)，格式与接口见 [design.md](design.md)。

## 1. 架构与角色

```
┌────────────────────────── 备份服务端（一体机） ──────────────────────────┐
│  sysos_backup web serve <仓库目录>       Web 控制台 + 调度（:8080）      │
│  sysos_backup server run <服务目录>      mTLS 接入 + 任务编排 + 管理 API │
│    · 内容寻址存储（服务端只见 agent 上传的密文与索引）                    │
│    · 任务派发：对任意主机下发 文件备份/恢复、镜像备份/恢复                 │
└────────────────────────────────────────────────────────────────────────┘
        ▲ mTLS（每机一张客户端证书，CN=主机标识）
        │ 常驻 agent：接收派发任务、回传进度/结果；块级幂等重传
┌───────┴────────┐ ┌──────────────┐ ┌──────────────┐
│ 被备份主机 A    │ │ 被备份主机 B   │ │ 被备份主机 C   │  ← agentd 守护
└────────────────┘ └──────────────┘ └──────────────┘
```

- **服务端**：存放数据与控制台；可以就在你要部署的这台 Linux 服务器上。
- **被备份主机**：装同一个二进制，跑常驻 agent（`agent run`），由服务端
  派发任务——包括**异机恢复**（A 机备份、B 机恢复）。块级幂等使失败重传安全。
- 也可以不用守护模式：客户端用 systemd timer 定时自跑 `remote-backup`
  （见 §5 模式二）。

**目录约定**：仓库目录与 agent 服务目录**必须分开**（两者都在 `data/`
下存块，但编码不同：前者是本地引擎的压缩加密块，后者是 agent 上传的
不透明密文）。建议 `/var/lib/sysos-backup`（控制台仓库）与
`/var/lib/sysos-backup-server`（mTLS 服务）。控制台可用 `--mtls-addr`
`--server-dir` 在同进程承载两者，目录仍须独立。

## 2. 系统要求

| 项 | 要求 |
|---|---|
| 架构 | linux/amd64 或 linux/arm64（CI 产出交叉编译二进制） |
| 初始化 | systemd（用 timer 做定时；cron 亦可） |
| 文件备份 | 对备份源目录的读权限 |
| 整机镜像备份 | 读裸设备（`/dev/sd*`、`/dev/nvme*`）：root 或设备授权 |
| 端口 | 服务端默认 `127.0.0.1:8080`（仅本机）；对外需反代+TLS |

## 3. 安装服务端

```bash
# 构建（或从发布包取二进制）
GOOS=linux GOARCH=amd64 go build -o sysos_backup ./cmd/sysos_backup

# 一键安装（创建用户/目录/systemd 服务并启动）
sudo ./deploy/install.sh --binary ./sysos_backup --repo /var/lib/sysos-backup --addr 127.0.0.1:8080
```

手动安装等价步骤：创建系统用户 `sysos-backup`、目录 `/var/lib/sysos-backup`（0700）、
拷贝二进制到 `/usr/local/bin`、安装
[deploy/systemd/sysos-backup-server.service](../deploy/systemd/sysos-backup-server.service)
并 `systemctl enable --now sysos-backup-server`。

服务管理：

```bash
systemctl status sysos-backup-server
journalctl -u sysos-backup-server -f          # 日志（含首启生成的口令位置）
```

**控制台口令**：首启生成于 `<仓库目录>/web-password`（0600），登录后可在
控制台「设置」页直接修改（仓库加密口令也在那里改——加密仓库启动控制台时
需加 `--repo-pass-file` 或 `--repo-key-file` 提供凭据）。登录后请把它和
`key-export` 导出的仓库密钥一起离线保存——**口令或密钥丢失，备份数据不可恢复**。

## 4. 对外提供控制台（可选）

默认只监听 `127.0.0.1:8080`。需要远程访问时，**不要**直接裸暴露 HTTP：
用 Nginx/Caddy 反向代理并终止 TLS，或限制源 IP：

```nginx
server {
    listen 443 ssl;
    server_name backup.example.com;
    # ssl_certificate ...; ssl_certificate_key ...;
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
    }
}
```

## 5. 被备份主机接入

### 5.1 两种模式

| | 模式一：常驻 agent（推荐） | 模式二：定时自跑 |
|---|---|---|
| 进程 | `agent run` 守护（systemd `Restart=always`） | systemd timer 拉起 `remote-backup` |
| 任务来源 | **服务端派发**（文件/镜像 备份与恢复，含异机恢复） | 客户端本地配置（只有备份） |
| 适用 | 集中管理、按需恢复、异机恢复 | 简单定时备份、无需常驻连接 |

### 5.2 公共步骤：证书与密钥

1. 服务端签发客户端证书（在服务端机器上，`<服务目录>` 是 `server run` 的目录）：
   ```bash
   sysos_backup server add-host /var/lib/sysos-backup-server web-node-01 --out /etc/sysos-backup-node01
   sysos_backup server keygen /var/lib/sysos-backup-server   # 团队仓库密钥（一次性，离线保管）
   ```
2. 把 `agent-cert.pem / agent-key.pem / server-ca.pem / team.key` 分发到被备份主机
   `/etc/sysos-backup/`（0600，仅 root 可读）。

### 5.3 模式一：常驻 agent

```bash
# 服务端（推荐）：控制台同进程启用 mTLS 接入 + 任务编排
sysos_backup web serve /var/lib/sysos-backup --addr 127.0.0.1:8080 \
    --mtls-addr :8443 --server-dir /var/lib/sysos-backup-server
# 之后在控制台「节点」页签发凭据、下载 agent 接入包与程序，无需命令行 add-host。

# 带宽受限（生产网/广域网）时，agent 可加全局限速，任务级限速可覆盖：
#   sysos_backup agent run ... --rate-limit 512KB
# 派发接口/管理 API 的任务字段 rate_limit_kb（KB/s）优先于 agent 默认值。

# 或者：控制台与 mTLS 服务分开跑（服务目录仍须独立）
sysos_backup server run /var/lib/sysos-backup-server --addr :8443 --admin-addr 127.0.0.1:8081

# 被备份主机：安装接入包（解压后放入程序，root 执行）
sudo ./install-agent.sh          # 或手动部署 deploy/systemd/sysos-backup-agentd.service
sudo systemctl enable --now sysos-backup-agentd
```

**派发任务**（管理 API，令牌在服务端 `<服务目录>/admin-token`，0600）：

```bash
TOKEN=$(cat /var/lib/sysos-backup-server/admin-token)
API=http://127.0.0.1:8081

# 在线 agent
curl -s -H "Authorization: Bearer $TOKEN" $API/agents

# 对 web-node-01 做文件备份
curl -s -X POST -H "Authorization: Bearer $TOKEN" $API/tasks \
  -d '{"kind":"backup","host":"web-node-01","source":"/home","tag":"manual"}'

# 把某恢复点恢复到另一台主机（异机恢复）
curl -s -X POST -H "Authorization: Bearer $TOKEN" $API/tasks \
  -d '{"kind":"restore","host":"web-node-02","snapshot_id":"<快照ID>","dest":"/mnt/restore"}'

# 整机镜像：备份到镜像 / 从镜像恢复（zero_fill 可选清零未存储区域）
curl -s -X POST -H "Authorization: Bearer $TOKEN" $API/tasks \
  -d '{"kind":"image-backup","host":"web-node-01","device":"/dev/sda","tag":"weekly"}'
curl -s -X POST -H "Authorization: Bearer $TOKEN" $API/tasks \
  -d '{"kind":"image-restore","host":"web-node-02","image_id":"<镜像ID>","dest":"/dev/sdb"}'

# 任务进度/结果
curl -s -H "Authorization: Bearer $TOKEN" $API/tasks/<任务ID>
```

任务记录在内存中（进程重启后历史不保留；备份产物本身在存储中不受影响）。

日常操作推荐用控制台「节点」页：每个节点一行，**文件备份（快照）与
整机备份（镜像）分开呈现**；每节点有「文件备份…」「整机备份…」「恢复…」
三个入口——恢复对话框里选恢复点后，**目标节点可以是其他在线节点**
（异机还原），进度统一在任务页查看。管理 API 适合脚本化/集成场景。

### 5.4 模式二：定时自跑

```bash
sudo cp deploy/systemd/sysos-backup-agent.{service,timer} /etc/systemd/system/
sudo systemctl enable --now sysos-backup-agent.timer
systemctl list-timers sysos-backup-agent.timer
```

单元里的备份源与频率按需修改。验证：客户端手动跑一次
`sysos_backup remote-backup ...`，服务端索引应出现记录。

## 6. 整机镜像备份注意事项

- 需要读裸设备权限；`systemd` 单元默认不开设备访问（见单元内注释），
  确需时在服务端以 root 运行或授予 `DeviceAllow`。
- 运行中的系统做镜像属于**崩溃一致性**：建议配合 LVM 快照或停机窗口；
  恢复演练是硬门槛（见 principles.md §8）。
- 恢复是 thin 写入：只回写存储过的块；`--zero-fill` 可选清零未存储区域。
- 镜像定期用 `image-verify` 校验；整机还原（含裸机场景与引导修复）
  见 [recovery.md](recovery.md)。

## 7. 升级与回滚

```bash
sudo systemctl stop sysos-backup-server
sudo install -m 0755 <新二进制> /usr/local/bin/sysos_backup
sudo systemctl start sysos-backup-server
```
仓库格式向后兼容声明见 design.md §4；升级前对仓库做一次 `verify` 与备份自身。

## 8. 备份这个服务自身

一体机自身的仓库与控制台配置也要备份（3-2-1）：

```bash
# 在服务端机器上，用本工具备份自身仓库与配置（排除运行中的锁文件影响较小）
sysos_backup backup /var/backups/sysos-backup-self /var/lib/sysos-backup --tag self
sysos_backup backup /var/backups/sysos-backup-self /etc/sysos-backup --tag self-conf
```
注意：备份运行中的仓库得到的是**崩溃一致性**快照；更稳妥的做法是停机窗口备份，
或依赖仓库自身的原子落盘与 `verify`。

## 9. Linux 冒烟自测

部署前后建议在目标 Linux 服务器上跑一遍全链路冒烟（构建、单元测试、
加密仓库文件备份/恢复、整机镜像备份/恢复、完整性校验、删除保护、
服务健康检查）：

```bash
bash deploy/smoke-linux.sh    # 依赖 go ≥ 1.23 与 curl；任何一步失败即非零退出
```

开发侧的 Linux 门禁：`GOOS=linux go vet ./...`（含 Unix 标签测试文件的
类型检查）与 `GOOS=linux go test -c`（测试二进制交叉编译）。真实块设备
（`/dev/sd*`）上的整机备份需要 root 与可写的裸设备访问，冒烟脚本用
文件盘覆盖同一条代码路径。

## 10. 故障排查

| 现象 | 排查 |
|---|---|
| 服务起不来 | `journalctl -u sysos-backup-server`；端口占用 `ss -ltnp` |
| 控制台打不开 | 确认监听地址与防火墙/反代；`curl http://127.0.0.1:8080/api/health` |
| 通知收不到 | 控制台「通知」页发送测试通知看分渠道结果；SMTP 端口/防火墙（25/465/587）；服务端日志 `journalctl -u sysos-backup-server` 有分发失败记录 |
| 客户端连不上 | 证书 CN 与 `--host-id` 是否一致；CA 是否分发正确；时间偏差 |
| agent 反复重连 | `journalctl -u sysos-backup-agentd`；证书是否过期；网络/防火墙 8443 |
| 派发任务失败 | `GET /agents` 确认主机在线；任务记录里的 error 字段 |
| 镜像备份失败 | 裸设备读权限；分区表是否可解析（控制台镜像详情看注记） |
| 口令/密钥丢失 | **不可恢复**——这就是为什么要离线保存两份 |

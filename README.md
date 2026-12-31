# sysos_backup

[English](#english) | 简体中文

sysos_backup 是一个用 Go 编写的内容寻址（content-addressed）备份引擎：
把目录备份到自动去重、压缩的仓库，按时间点完整恢复，无需任何常驻缓存。

- **永久增量**：备份只读文件元数据，未变化的文件零读取；有变化的文件用
  内容定义分块（CDC）切块，只写入仓库缺失的块。
- **整机镜像备份**：整块磁盘的块级镜像，解析 GPT/MBR 只采集分区结构区与
  分区数据，跳过未分区空隙与全零块；内置 ext4/NTFS 位图采集器，进一步跳过
  分区内未分配的簇（含已删除文件的残留）——500G 盘只用 100G 的场景，采集
  与落盘都只针对有效数据；恢复默认 thin 写入，只回写有效块。
- **自动去重 + 压缩**：块级全局去重，zstd 压缩，块级校验（SHA-256）。
- **静态加密（可选）**：`init -crypto -pass-file 口令文件` 一条命令启用，
  **口令自定义**、**算法可选**（AES-256-GCM 默认 / ChaCha20-Poly1305）。
  数据与快照元数据（含路径、权限）落盘前全部加密；口令经 scrypt 解锁
  仓库密钥（repokey 模式），密钥可导出离线保管；去重在加密仓库上照常
  工作。口令可随时修改（`passwd` 或控制台「设置」页，只重包裹密钥、
  不动数据）；控制台支持加密仓库（启动时提供口令/密钥凭据）。
- **多机集中备份（server/agent）**：一台服务端集中存储，任意主机安装代理
  经 mTLS 接入；**服务端派发任务**——对任意主机做文件备份与整机镜像备份，
  也可把恢复点派发到**其他主机**恢复（异机恢复）；块与快照在客户端本地
  加密后上传，服务端只见密文与索引（E2E）。
- **安全恢复**：恢复点即完整视图，恢复时逐块校验完整性；路径越界防护、
  符号链接/目录联接防写穿，被篡改的快照元数据会被拒绝。
- **数据可靠**：写入全部原子落盘（临时文件 + fsync + rename），断电不会
  产生半截文件；`verify`/`image-verify` 可随时校验仓库或单个恢复点。
- **空间治理**：恢复点删除（delete/image-delete）+ 孤儿块回收（gc，
  mark-and-sweep）+ 调度保留策略（keep-last 与 GFS 日/周/月/年分级保留，
  支持"模拟"预览将删除哪些）+ 磁盘水位阈值告警。
- **告警通知**：任务失败即时外发（webhook JSON 回调 / 邮件 SMTP，
  支持 STARTTLS 与隐式 TLS），可选任务成功通知；控制台「通知」页
  配置并可发送测试通知。
- **带宽限速**：agent 级 `--rate-limit`（如 512KB）与任务级 `rate_limit_kb`
  覆盖，令牌桶实现，备份不打爆生产链路。
- **删除保护（防勒索阶段一）**：快照可锁定至指定时刻，锁定期内删除、
  保留裁剪、模拟预览全部绕开该恢复点；过期自动失效。
- **异常检测（防勒索阶段二）**：按备份源的历史基线监测变化率与备份
  体量突增（勒索加密特征），异常即告警并经通知渠道外发；只告警不
  阻断，判定阈值可调。
- **纯 Go、无 cgo**：单一二进制，Windows / Linux / macOS / BSD 交叉编译友好。

## 快速开始

```bash
go build -o sysos_backup ./cmd/sysos_backup

# 明文仓库
./sysos_backup init /path/to/repo
# 或静态加密仓库（口令自定义；数据与元数据加密，口令丢失即数据不可恢复）
./sysos_backup init /path/to/repo -crypto -pass-file ./passphrase.txt
./sysos_backup init /path/to/repo -crypto -pass-file ./passphrase.txt -cipher chacha20-poly1305
./sysos_backup passwd /path/to/repo -new-pass-file ./new-passphrase.txt -pass-file ./passphrase.txt  # 改口令（数据不动）

./sysos_backup backup /path/to/repo ~/data -tag first -pass-file ./passphrase.txt
./sysos_backup backup /path/to/repo ~/data -pass-file ./passphrase.txt   # 无变化时零读取零写入
./sysos_backup backup /path/to/repo ~/data -mode full -pass-file ./passphrase.txt          # 完全备份
./sysos_backup backup /path/to/repo ~/data -mode differential -pass-file ./passphrase.txt  # 累计增量（相对最近完全备份）
./sysos_backup snapshots /path/to/repo -pass-file ./passphrase.txt
./sysos_backup restore /path/to/repo <快照ID> ~/restore -pass-file ./passphrase.txt

# 整机镜像备份（块级，跳过未分区空隙与零块）
./sysos_backup image-backup /path/to/repo /dev/sda -tag weekly -pass-file ./passphrase.txt   # Windows: \\.\PhysicalDrive1
./sysos_backup images /path/to/repo -pass-file ./passphrase.txt
./sysos_backup image-verify /path/to/repo [镜像ID] -pass-file ./passphrase.txt               # 逐块校验镜像完整性
./sysos_backup image-restore /path/to/repo <镜像ID> /dev/sda -pass-file ./passphrase.txt

./sysos_backup verify /path/to/repo -pass-file ./passphrase.txt
./sysos_backup stats /path/to/repo -pass-file ./passphrase.txt
./sysos_backup key-export /path/to/repo -pass-file ./passphrase.txt -out key.txt  # 密钥离线保管

# 恢复点管理（删除只移除文档；gc 才物理回收孤儿块）
./sysos_backup delete /path/to/repo <快照ID> -pass-file ./passphrase.txt
./sysos_backup gc /path/to/repo -dry-run -pass-file ./passphrase.txt  # 先统计；去 -dry-run 实删
```

运行测试：

```bash
go test ./...
```

## 工作原理

```
扫描(路径+大小+修改时间)
 ├─ 未变化文件 → 复用上一份快照的块清单（零读取、零传输）
 └─ 变化文件 → CDC 分块 → 逐块:
      ├─ 全零块 → 只记指纹，不存储
      ├─ 指纹已存在 → 复用（去重）
      └─ 新块 → zstd 压缩 → 原子落盘
→ 写快照元数据（文件树 → 块清单 + 统计）
```

存储格式、分块参数与安全设计的详细说明见 [docs/design.md](docs/design.md)；
每个机制"为什么这样做、代价与边界"的完整推导见 [docs/principles.md](docs/principles.md)（原理详解）；
数据怎么拿回来（文件/整机/异机/裸机还原与引导修复）见 [docs/recovery.md](docs/recovery.md)（恢复指南）。

## Roadmap

- [x] 存储引擎（CDC 去重 + zstd + 校验）与文件备份/恢复闭环
- [x] 静态加密（AES-256-GCM，数据与元数据落盘前加密，密钥可离线导出）
- [x] 块级镜像备份（GPT/MBR 感知、跳过未分区空隙与零块、thin 恢复）
- [x] 位图采集器（ext4 位图 / NTFS $Bitmap，跳过分区内未分配簇；失败自动退化）
- [ ] 镜像一致性快照（Windows VSS / Linux LVM）
- [x] 裸机恢复介质（Linux ISO：deploy/rescue）与引导修复（WinPE 待定）
- [x] server / agent 拆分（mTLS + 帧协议，E2E 加密，服务端只存密文与索引）
- [x] 服务端任务编排：常驻 agent 守护进程、任务派发、异机恢复、管理 API
- [x] 备份模式：完全 / 增量 / 累计增量（differential）
- [x] 定时策略与调度、告警通知（文件与整机镜像，可派发到主机）
- [x] Web 控制台（总览/文件备份/整机备份/任务/调度/节点/通知/设置 + agent 接入下载）
- [x] 节点视图：每节点文件备份与整机备份分开呈现，恢复可派发到任意在线节点（异机还原）
- [x] 镜像完整性校验（CLI image-verify + 控制台）
- [x] 恢复指南：四种恢复场景 + 裸机还原与引导修复（docs/recovery.md）
- [x] 恢复介质 ISO（Linux：一键构建 + 引导还原/备份 + VM 自检验证；WinPE 待定）
- [x] 恢复点删除 + 孤儿块回收（GC）+ 调度保留策略（retain N 份）
- [x] 告警通知外发（webhook / 邮件 SMTP，控制台配置 + 测试发送）
- [x] 容量水位告警（阈值外发通知）+ GFS 分级保留（日/周/月/年 + 模拟预览）
- [x] 传输限速（令牌桶：agent 级 --rate-limit + 任务级 rate_limit_kb）
- [x] 删除保护 / 保留锁阶段一（快照锁定，删除与裁剪拒绝）
- [x] 保留锁阶段二：备份异常检测告警（变化率/体量突增，勒索特征）
- [ ] pack 打包（小块合并为大文件，降低 inode/目录项开销）
- [ ] 不可变存储（append-only）

欢迎通过 issue 讨论与贡献，见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## Linux 服务器部署

最终受众是 Linux 服务器：一台做备份服务端（一体机角色），若干台做被备份客户端。

```bash
# 服务端（systemd 一键安装）
GOOS=linux GOARCH=amd64 go build -o sysos_backup ./cmd/sysos_backup
sudo ./deploy/install.sh --binary ./sysos_backup

# 客户端常驻 agent（服务端派发任务；systemd 守护）
sudo cp deploy/systemd/sysos-backup-agentd.service /etc/systemd/system/
sudo systemctl enable --now sysos-backup-agentd

# 或者：客户端定时自跑备份（systemd timer）
sudo cp deploy/systemd/sysos-backup-agent.{service,timer} /etc/systemd/system/
sudo systemctl enable --now sysos-backup-agent.timer
```

完整步骤（证书签发、防火墙、镜像备份权限、升级回滚、故障排查）见
[docs/deploy-linux.md](docs/deploy-linux.md)。部署前后建议跑一遍
Linux 全链路冒烟自测：`bash deploy/smoke-linux.sh`。

系统盘故障需要裸机还原时，用 `deploy/rescue` 构建救援 ISO
（引导还原/备份菜单 + 自检模式，VM 验证通过）：
[deploy/rescue/README.md](deploy/rescue/README.md)。

## 授权许可（产品使用许可）

**社区版与商业版均需要许可**：未安装有效许可时，控制台的功能接口被锁定
（备份/恢复/调度/派发/GC 等不可用；只读视图与已备份数据不受影响）。

- **申请 / 续期**：微信 **wang_chang_c**
- **激活**：控制台登录后的激活门粘贴 `license.json` 内容（或选择文件）；
  许可写入仓库目录 `license.json` 后立即生效
- **版本**：社区版（community）与商业版（commercial）由许可中的 `edition`
  字段区分；商业版的增值功能按 edition 放行
- **到期**：许可到期后功能重新锁定（数据与配置完好，续期即恢复）；
  到期前 30 天控制台显示续期横幅
- 许可采用 Ed25519 官方签名，验签公钥内置于代码；**签发工具与私钥与
  本仓库分离，不随源码分发**。格式与校验机制详见
  [docs/license.md](docs/license.md)。

## License

本项目源码以 [Apache License 2.0](LICENSE) 发布。第三方组件的许可信息见
[THIRD-PARTY-NOTICES.md](THIRD-PARTY-NOTICES.md)。上文"授权许可"是产品
使用授权（运行时功能门禁），与源码许可证是两回事。

---

<a name="english"></a>
## English

sysos_backup is a content-addressed backup engine written in Go. It backs up
directories into a deduplicating, compressed repository and restores them
point-in-time, with no resident client-side cache.

- **Forever incremental**: unchanged files are detected by metadata and never
  re-read; changed files are split with content-defined chunking (CDC) and only
  missing chunks are written.
- **Deduplication + compression**: global chunk-level dedup, zstd compression,
  SHA-256 verification on every read.
- **Multi-host orchestration (server/agent)**: one server stores everything;
  agents on arbitrary hosts connect over mTLS. The server **dispatches tasks**
  — file and whole-disk image backup on any host, and restore of a recovery
  point to **a different host** (cross-host restore). Chunks and snapshots are
  encrypted client-side (E2E); the server only sees ciphertext and an index.
- **Safe restores**: snapshots are complete logical views with integrity checks;
  path-escape protection, symlink/junction traversal protection, and validation
  of untrusted snapshot metadata.
- **Reliability**: all writes are atomic (temp file + fsync + rename); `verify`
  checks the whole repository or a single snapshot on demand.
- **Pure Go**: single binary, no cgo, cross-compiles to Windows / Linux / macOS / BSD.

See [docs/design.md](docs/design.md) for the storage format and design details.

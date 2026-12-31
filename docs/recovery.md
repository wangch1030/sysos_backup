# 恢复指南：从文件快照到整机裸机还原

本文回答"数据怎么拿回来"：四种恢复场景的操作路径、裸机还原的引导修复，
以及各场景的诚实边界。机制原理见 [principles.md](principles.md)，
部署见 [deploy-linux.md](deploy-linux.md)。

## 1. 四种恢复场景

| 场景 | 入口 | 说明 |
|---|---|---|
| ① 文件快照 → 原机/任意目录 | 控制台「文件快照」→ 恢复此快照；CLI `restore` | 恢复出完整目录树 |
| ② 整机镜像 → 原机（同盘/另一块盘） | 控制台「镜像」→ 恢复此镜像；CLI `image-restore` | 块级回写，默认 thin |
| ③ 整机/文件 → **另一台主机**（异机恢复） | 控制台远程恢复点 → "恢复到主机…"（派发到目标机 agent） | 见 deploy-linux.md §5.3 |
| ④ 裸机还原（原机起不来/换新硬件） | 任意 Linux 启动 U 盘 + 本工具，见 §3 | 恢复后需引导修复 |

所有恢复都是**逐块校验**的：读取每个块时重算 SHA-256（加密仓库同时验证
GCM 认证标签），坏块会当场报错而不是静默写坏数据。恢复前可先跑
`image-verify` / 控制台"校验完整性"预检。

## 2. 同机与异机恢复要点

- **文件快照恢复**只回写快照中存储的块；目标目录已存在的符号链接会被
  拒绝（防写穿），路径越界同样被拒绝。
- **整机镜像恢复**默认 thin 写入：只回写存储过的块（分区结构区 + 有效数据），
  未存储区域保持目标盘现状。要把"快照里的零区域"显式清零加 `-zero-fill`
  （或界面勾选）。
- **异机恢复**（场景③）：源主机与目标主机只是两条派发记录。要求：
  - 目标盘 ≥ 源盘容量（分区表按源盘原样恢复；目标盘更大时尾部为未分配
    空间，可用 parted/growpart 扩展分区）；
  - 硬件差异过大（如源机是物理机、目标机是不同芯片组的云主机）时，
    Windows 可能因驱动缺失无法启动——先用"修复安装"思路注入驱动，
    Linux 一般可直接启动（initramfs 需含目标存储驱动，见 §3.3）。
- **崩溃一致性**：镜像采集的是运行中系统的字节快照，恢复后文件系统
  可能处于"断电时"的状态——ext4/xfs 会自动回放日志，NTFS 会chkdsk。
  关键系统建议配合 LVM/VSS 快照或停机窗口采集（路线图项）。

## 3. 裸机还原（场景④）

原机无法启动、或要把整机镜像落到全新硬件时，首选本项目自带的**救援介质**：
`deploy/rescue/mkrescue-iso.sh` 一键构建（busybox + sysos_backup + 引导还原/
备份菜单，VM 自检验证过，见 [deploy/rescue/README.md](../deploy/rescue/README.md)）；
任意 Linux live U 盘（Ubuntu/Debian -live 等）也可以。引导后：

### 3.1 准备工具与凭据

```bash
# 启动 U 盘环境里（联网或预先拷贝）：
#   方式 A：本机仓库——把仓库目录与凭据（口令文件/密钥文件）拷到 U 盘
#   方式 B：远程仓库——拷贝 sysos_backup 二进制 + agent 凭据
#           （agent-cert/agent-key/server-ca）+ team.key
sysos_backup --version   # 确认二进制可用（静态单文件，无需安装）
```

### 3.2 恢复镜像到裸盘

```bash
lsblk    # 确认目标盘（切勿选错盘！）

# 方式 A（本机仓库）：
sysos_backup image-restore /path/to/repo <镜像ID> /dev/sdX -pass-file ./pass.txt
# 方式 B（远程仓库，镜像在服务端）：
sysos_backup remote-image-restore <服务端地址> <镜像ID> /dev/sdX \
    --host-id rescue --ca ca.pem --cert cert.pem --agent-key key.pem --repo-key team.key
```

> 注：`remote-image-restore` 即"以一次性 agent 身份执行镜像恢复"，
> 与常驻 agent 的 image-restore 任务走同一引擎。

### 3.3 引导修复

恢复出来的是**磁盘字节与分区结构**，"能启动"还差引导这一步：

**Linux（GRUB）**：

```bash
# 挂载根分区与 EFI 分区（示例 /dev/sda2 根、/dev/sda1 EFI）：
mount /dev/sda2 /mnt
mount /dev/sda1 /mnt/boot/efi          # UEFI 才需要
# 从 U 盘 chroot 进恢复的系统：
for d in dev proc sys run; do mount --rbind /$d /mnt/$d; done
chroot /mnt
# UEFI：
grub-install --target=x86_64-efi --efi-directory=/boot/efi --boot-directory=/boot /dev/sda
# BIOS（Legacy）：
grub-install /dev/sda
update-grub    # 或 grub-mkconfig -o /boot/grub/grub.cfg
exit && reboot
```

若 chroot 内识别不到存储/RAID 驱动，回到 U 盘环境确认内核模块可用，
或改用与源系统一致的发行版 live 介质。

**Windows（BCD）**：用 WinPE 启动 → 命令提示符：

```
bootrec /fixmbr          # BIOS
bootrec /fixboot         # BIOS
bootrec /rebuildBCD      # 重建 BCD（BIOS/UEFI 通用思路）
# UEFI 另有 EFI 分区引导项修复（bcdboot C:\Windows /s S: /f UEFI）
```

### 3.4 诚实边界

- 当前裸机还原依赖**通用启动 U 盘**；自带工具的恢复介质
  （定制 Linux ISO / WinPE 镜像，内置本工具与引导修复脚本）在路线图上，
  完成后此节将简化为"U 盘启动 → 选择镜像 → 一键恢复"。
- 异机还原到**不同容量布局**的盘（如源 500G → 目标 250G）不受支持：
  分区表按源盘恢复，目标盘必须装得下。
- 动态磁盘/LVM 跨盘卷、BitLocker 等场景未做专门处理：恢复的是字节，
  引导与解密钥匙（BitLocker 恢复密钥）需按系统自身机制准备。

## 4. 恢复演练是硬门槛

备份的价值在"恢复成功"那一刻才成立。建议：

1. **定期抽验**：`image-verify` / `verify` 全量或抽样；
2. **恢复演练**：每季度把最新镜像恢复到一个临时盘/目录，验证可挂载、
   可引导（虚拟机里最方便）；
3. **密钥演练**：确认口令文件与 team.key 的离线副本真的能找到、能打开。

口令或密钥丢失，备份数据**不可恢复**——这不是修辞，是密码学的现状。

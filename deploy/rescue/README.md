# Linux 救援介质（Rescue ISO）

构建可引导的 x86_64 救援 ISO：内置 sysos_backup 引擎 + busybox 救援环境，
用于系统盘故障后的**裸机整机还原**与应急备份。配套自检验证模式可接入
VMware/CI 流水线对介质质量做回归。

## 构建

前置：go ≥ 1.23、python3 + pycdlib（`pip install pycdlib`）、curl。
首次运行需联网拉取依赖（Alpine v3.20 CDN），缓存在构建目录；离线环境用
`--*-apk`/`--alpine-iso` 参数指向本地缓存即可完全不联网。

```bash
bash deploy/rescue/mkrescue-iso.sh              # → deploy/rescue/build-rescue/sysos-rescue.iso
bash deploy/rescue/mkrescue-iso.sh --selftest   # ISO 固化自检参数（验证用）
```

选项：`--work-dir` / `--out` / `--selftest` / `--linux-virt-apk` /
`--busybox-apk` / `--musl-apk` / `--alpine-iso` / `--go`（见 `--help`）。

## 介质内容

- **内核**：Alpine linux-virt 6.6.142（x86_64；isolinux El Torito 引导，
  构建时按实际布局重写 Boot Info Table——`boot_info_table`，缺它会静默不引导）
- **initramfs**：busybox 1.36.1 + musl 运行时（busybox 为动态链接，
  `ld-musl` 必须随介质且带执行位）+ sysos_backup 静态二进制 +
  存储/文件系统模块闭包（sd_mod 依赖链、ext4/jbd2、vfat、usb-storage、
  xhci/uhci/ehci、virtio_blk、sr_mod；AHCI/libata/virtio 总线内核内建）
- **控制台**：VGA + 串口（`console=ttyS0,115200`，isolinux `SERIAL`）

## 使用

从 ISO 引导进入救援菜单：

1. **救援 shell**——完整 busybox + `/bin/sysos_backup`（backup/restore/images/
   image-backup/image-restore/verify/gc…）
2. **引导还原**——仓库目录 → 列出镜像 → 目标盘设备名二次确认 →
   `image-restore` + `image-verify`
3. **引导备份**——磁盘整机镜像或目录备份到指定仓库目录
4. **关机**

仓库需从救援环境可达：常见做法是仓库在另一块盘/USB 上，shell 里
`mount /dev/sdX1 /mnt` 后把 `/mnt` 作为仓库目录（v1 未内置网络配置，
需要时 shell 里手动 `udhcpc`/`ip`）。

## 自检模式（介质质量验证）

`--selftest` 构建的 ISO 在 isolinux.cfg 固化 `rescue.selftest=1`：
种子盘（MBR+双分区+零洞）→ 文件备份/还原 → 整机镜像 `/dev/sda` 备份 →
`/dev/sdb` 还原 → 逐字节 cmp，结束打印 `RESCUE-SELFTEST-DONE rc=N` 并关机。
需要两块 IDE/SATA 盘（sda=源、sdb=目标），适合 VMware/CI 无人值守回归。

## 第三方组件

busybox（GPL-2.0）、Alpine linux-virt 内核（GPL-2.0）、isolinux/syslinux
（GPL-2.0）、musl（MIT）。本目录脚本与介质内 sysos_backup 同仓库许可
（Apache-2.0）；发行介质时请随附各组件许可证文本。

## 限制（v1）

- 仅 x86_64；无自动网络配置；UEFI 引导未内置（BIOS/El Torito）
- Windows 系统盘的引导修复（BCD/EFI）流程见 [../../docs/recovery.md](../../docs/recovery.md)
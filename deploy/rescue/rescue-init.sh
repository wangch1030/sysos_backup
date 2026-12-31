#!/bin/sh
# sysos_backup 救援环境 init（initramfs /init，busybox ash）。
#
# 启动模式：
#   缺省                        → 交互式救援菜单（救援 shell / 引导还原 / 引导备份 / 关机）
#   内核命令行 rescue.selftest=1 → 内置自检（种子盘 → 文件备份/还原 → 整机镜像
#                                 /dev/sda 备份 → /dev/sdb 还原 → 逐字节 cmp），
#                                 结束打印 RESCUE-SELFTEST-DONE rc=N 并关机；
#                                 供 VM/CI 对救援介质做质量验证。
#
# 介质内工具：/bin/sysos_backup（引擎 CLI）、busybox applet 集、/modules（存储/文件系统驱动）。

PATH=/bin:/sbin
export PATH
FAIL=0

log() { echo "[rescue] $*"; }

# 从多行输出提取 "键=值"（值到第一个空格为止）；ash 原生实现。
extract_id() {
  F="$1"
  K="$2"
  V=""
  while read -r LINE; do
    case "$LINE" in
      *"$K="*)
        V="${LINE#*$K=}"
        V="${V%% *}"
        break
        ;;
    esac
  done < "$F"
  echo "$V"
}

step() {
  NAME="$1"
  shift
  log "== $NAME"
  if "$@"; then
    log "PASS $NAME"
  else
    log "FAIL $NAME"
    FAIL=$((FAIL + 1))
  fi
}

wait_dev() {
  W="$1"
  I=0
  while [ ! -b "$W" ] && [ "$I" -lt 30 ]; do
    sleep 1
    I=$((I + 1))
  done
  [ -b "$W" ]
}

# 按构建器写出的拓扑顺序加载模块（依赖在前）。
setup_modules() {
  if [ ! -f /modules/order ]; then
    log "模块清单缺失: /modules/order"
    return 0
  fi
  log "/modules 内容: $(ls /modules 2>&1 | tr '\n' ' ')"
  mkdir -p /tmp/mods
  N=0
  while read -r m; do
    [ -n "$m" ] || continue
    if [ ! -f "/modules/$m.ko.gz" ]; then
      log "模块文件缺失: /modules/$m.ko.gz"
      continue
    fi
    gunzip -c "/modules/$m.ko.gz" > "/tmp/mods/$m.ko" 2>/dev/null || { log "gunzip 失败: $m"; continue; }
    insmod "/tmp/mods/$m.ko" 2>/dev/null || { log "insmod $m 失败（跳过）"; continue; }
    N=$((N + 1))
  done < /modules/order
  log "模块加载完成: $N 个"
}

list_disks() {
  ls /dev/sd[abc] /dev/vd[a-z] /dev/nvme0n1 2>/dev/null
  cat /proc/partitions 2>/dev/null
}

# ---------------------------------------------------------------- 自检模式

st_seed() {
  dd if=/seed/mbr.bin of=/dev/sda bs=512 count=1 conv=notrunc || return 1
  yes "RESCUE-SEED-P1-0123456789abcdef" | head -c 51200000 |
    dd of=/dev/sda bs=64k seek=16 conv=notrunc || return 1
  dd if=/dev/zero of=/dev/sda bs=1M seek=24 count=8 conv=notrunc || return 1
  yes "RESCUE-SEED-P2-fedcba9876543210" | head -c 51200000 |
    dd of=/dev/sda bs=64k seek=2048 conv=notrunc || return 1
  sync
  log "seeded /dev/sda（MBR + 双分区模式数据 + p1 内零洞）"
  return 0
}

st_files() {
  mkdir -p /tmp/src
  echo "hello rescue media" > /tmp/src/a.txt
  yes "RESCUE-FILE-PAYLOAD-0123456789" | head -c 1048576 > /tmp/src/big.bin
  /bin/sysos_backup init /tmp/repo >/tmp/r1.out 2>&1 || { tail -3 /tmp/r1.out; return 1; }
  /bin/sysos_backup backup /tmp/repo /tmp/src -tag rescue-selftest >/tmp/r2.out 2>&1 || { tail -3 /tmp/r2.out; return 1; }
  SID=$(extract_id /tmp/r2.out 快照ID)
  [ -n "$SID" ] || { log "快照ID解析失败"; return 1; }
  rm -rf /tmp/restored
  /bin/sysos_backup restore /tmp/repo "$SID" /tmp/restored >/tmp/r3.out 2>&1 || { tail -3 /tmp/r3.out; return 1; }
  (cd /tmp/src && find . -type f | sort) > /tmp/fl1 || return 1
  (cd /tmp/restored && find . -type f | sort) > /tmp/fl2 || return 1
  cmp /tmp/fl1 /tmp/fl2 || return 1
  while read -r f; do
    cmp "/tmp/src/$f" "/tmp/restored/$f" || return 1
  done < /tmp/fl1
  log "文件备份→还原一致（快照 $SID）"
  return 0
}

st_image() {
  [ -b /dev/sdb ] || { log "/dev/sdb 缺失（自检需要第二块盘做还原目标）"; return 1; }
  /bin/sysos_backup image-backup /tmp/repo /dev/sda -tag rescue-selftest >/tmp/r4.out 2>&1 || { tail -5 /tmp/r4.out; return 1; }
  IID=$(extract_id /tmp/r4.out 镜像ID)
  [ -n "$IID" ] || { log "镜像ID解析失败"; return 1; }
  /bin/sysos_backup image-verify /tmp/repo "$IID" >/tmp/r5.out 2>&1 || { tail -3 /tmp/r5.out; return 1; }
  /bin/sysos_backup image-restore /tmp/repo "$IID" /dev/sdb >/tmp/r6.out 2>&1 || { tail -3 /tmp/r6.out; return 1; }
  cmp /dev/sda /dev/sdb || { log "还原盘与源盘不一致！"; return 1; }
  log "整机镜像：/dev/sda 备份→/dev/sdb 还原，逐字节一致（镜像 $IID）"
  return 0
}

do_selftest() {
  log "=== sysos_backup 救援介质自检开始 ==="
  if ! wait_dev /dev/sda; then
    log "FATAL: /dev/sda 未出现（自检需要 sda/sdb 两块盘）"
    echo "RESCUE-SELFTEST-DONE rc=1"
    poweroff -f
  fi
  step st_seed st_seed
  [ "$FAIL" -eq 0 ] && step st_files st_files
  [ "$FAIL" -eq 0 ] && step st_image st_image
  sync
  log "=== SUMMARY fail=$FAIL ==="
  echo "RESCUE-SELFTEST-DONE rc=$FAIL"
  poweroff -f
}

# ---------------------------------------------------------------- 交互模式

guided_restore() {
  printf '仓库目录（本机路径，如 /mnt/repo；仓库在未挂载设备上时先用选项 1 进 shell 挂载）: '
  read -r REPO
  if [ ! -d "$REPO" ]; then
    log "目录不存在: $REPO"
    return
  fi
  /bin/sysos_backup images "$REPO" || return
  printf '要还原的镜像 ID: '
  read -r IID
  [ -n "$IID" ] || return
  printf '目标盘设备（其上数据全部被覆盖，如 /dev/sdb）: '
  read -r DEV
  printf '再输入一次设备名确认: '
  read -r DEV2
  if [ "$DEV" != "$DEV2" ]; then
    log "设备名不一致，取消还原"
    return
  fi
  /bin/sysos_backup image-restore "$REPO" "$IID" "$DEV" &&
    /bin/sysos_backup image-verify "$REPO" "$IID"
}

guided_backup() {
  printf '仓库目录（本机路径，如 /mnt/repo）: '
  read -r REPO
  [ -d "$REPO" ] || { log "目录不存在: $REPO"; return; }
  printf '磁盘设备（整机镜像，如 /dev/sda；直接回车改为目录备份）: '
  read -r DEV
  printf '标签: '
  read -r TAG
  if [ -n "$DEV" ]; then
    [ -b "$DEV" ] || { log "不是块设备: $DEV"; return; }
    /bin/sysos_backup image-backup "$REPO" "$DEV" -tag "$TAG"
  else
    printf '要备份的目录: '
    read -r DIR
    /bin/sysos_backup backup "$REPO" "$DIR" -tag "$TAG"
  fi
}

menu() {
  echo
  echo "==== sysos_backup 救援环境 ===="
  echo "块设备:"
  list_disks | sed 's/^/  /'
  echo "引擎 CLI: /bin/sysos_backup（backup/restore/images/image-backup/image-restore/verify/gc…）"
  while :; do
    echo
    printf '1) 救援 shell   2) 引导还原(仓库→磁盘)   3) 引导备份(磁盘/目录→仓库)   4) 关机: '
    read -r C || sleep 2
    case "$C" in
      1) sh ;;
      2) guided_restore ;;
      3) guided_backup ;;
      4) sync; poweroff -f ;;
      *) log "无效选项" ;;
    esac
  done
}

# ---------------------------------------------------------------- 入口

mount -t proc proc /proc 2>/dev/null
mount -t sysfs sysfs /sys 2>/dev/null
mount -t devtmpfs devtmpfs /dev 2>/dev/null
hostname rescue 2>/dev/null
setup_modules

if grep -q "rescue.selftest=1" /proc/cmdline 2>/dev/null; then
  do_selftest
fi
menu
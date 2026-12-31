#!/usr/bin/env bash
# 构建 sysos_backup Linux 救援 ISO（x86_64，El Torito 可引导）。
#
# 前置：go ≥ 1.23、python3 + pycdlib（pip install pycdlib）、curl；
#       首次运行需联网拉取依赖（Alpine v3.20 CDN），缓存在 --work-dir。
#       Linux 或 Git Bash 均可运行。
#
# 用法：
#   bash mkrescue-iso.sh [选项]
#     --work-dir DIR     构建目录（默认 <脚本目录>/build-rescue）
#     --out FILE         输出 ISO 路径（默认 <work-dir>/sysos-rescue.iso）
#     --selftest         ISO 内固化 rescue.selftest=1 内核参数（介质质量验证用）
#     --linux-virt-apk P 本地内核 apk（缺省自动下载）
#     --busybox-apk P    本地 busybox apk（缺省自动下载）
#     --musl-apk P       本地 musl apk（缺省自动下载）
#     --alpine-iso P     本地 Alpine ISO（isolinux 来源；缺省自动下载）
#     --go BIN           go 可执行文件（默认 $GO 或 PATH 中的 go）
set -eu
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"

WORK="$SCRIPT_DIR/build-rescue"
OUT=""
SELFTEST=0
GO="${GO:-go}"
CDN="https://dl-cdn.alpinelinux.org/alpine/v3.20/main/x86_64"
REL="https://dl-cdn.alpinelinux.org/alpine/v3.20/releases/x86_64"
BUSYBOX_APK_NAME="busybox-1.36.1-r31.apk"
MUSL_APK_NAME="musl-1.2.5-r4.apk"
KERNEL_APK_NAME="linux-virt-6.6.142-r0.apk"
ALPINE_ISO_NAME="alpine-virt-3.20.3-x86_64.iso"

O_KERNEL="" O_BUSYBOX="" O_MUSL="" O_ISO=""

while [ $# -gt 0 ]; do
  case "$1" in
    --work-dir)      WORK="$2"; shift 2 ;;
    --out)           OUT="$2"; shift 2 ;;
    --selftest)      SELFTEST=1; shift ;;
    --linux-virt-apk) O_KERNEL="$2"; shift 2 ;;
    --busybox-apk)   O_BUSYBOX="$2"; shift 2 ;;
    --musl-apk)      O_MUSL="$2"; shift 2 ;;
    --alpine-iso)    O_ISO="$2"; shift 2 ;;
    --go)            GO="$2"; shift 2 ;;
    -h|--help)       grep '^#' "$0" | head -16; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done
[ -n "$OUT" ] || OUT="$WORK/sysos-rescue.iso"
mkdir -p "$WORK"

fetch() { # fetch <url> <dest>：已存在则跳过（缓存）
  if [ ! -s "$2" ]; then
    echo "[fetch] $1"
    curl -sSL --fail -o "$2" "$1"
  fi
}

KERNEL_APK="${O_KERNEL:-$WORK/$KERNEL_APK_NAME}"
BUSYBOX_APK="${O_BUSYBOX:-$WORK/$BUSYBOX_APK_NAME}"
MUSL_APK="${O_MUSL:-$WORK/$MUSL_APK_NAME}"
ALPINE_ISO="${O_ISO:-$WORK/$ALPINE_ISO_NAME}"
[ -n "$O_KERNEL" ]  || fetch "$CDN/$KERNEL_APK_NAME"  "$KERNEL_APK"
[ -n "$O_BUSYBOX" ] || fetch "$CDN/$BUSYBOX_APK_NAME" "$BUSYBOX_APK"
[ -n "$O_MUSL" ]    || fetch "$CDN/$MUSL_APK_NAME"    "$MUSL_APK"
[ -n "$O_ISO" ]     || fetch "$REL/$ALPINE_ISO_NAME"  "$ALPINE_ISO"

PY="${PY:-python3}"
command -v "$PY" >/dev/null 2>&1 || PY=python
"$PY" -c "import pycdlib" 2>/dev/null || {
  echo "需要 python3 + pycdlib：pip install pycdlib" >&2; exit 1; }

echo "[1/3] 抽取依赖到 initramfs 树"
"$PY" "$SCRIPT_DIR/build_rescue.py" extract \
  --work "$WORK" \
  --linux-virt-apk "$KERNEL_APK" \
  --busybox-apk "$BUSYBOX_APK" \
  --musl-apk "$MUSL_APK" \
  --alpine-iso "$ALPINE_ISO" \
  --rescue-init "$SCRIPT_DIR/rescue-init.sh"

echo "[2/3] 构建 sysos_backup（linux/amd64 静态）"
( cd "$REPO_ROOT" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 "$GO" build -ldflags "-s -w" \
    -o "$WORK/root/bin/sysos_backup" ./cmd/sysos_backup )

echo "[3/3] 打包 initramfs + 构建 ISO"
ST=""
[ "$SELFTEST" = "1" ] && ST="--selftest"
"$PY" "$SCRIPT_DIR/build_rescue.py" finalize --work "$WORK" --out "$OUT" $ST

echo "[done] $OUT"
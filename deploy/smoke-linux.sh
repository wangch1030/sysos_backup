#!/usr/bin/env bash
# sysos_backup Linux 冒烟测试：在目标 Linux 服务器上运行，验证完整产品链路。
#
# 覆盖：构建（本机原生）、单元测试、加密仓库、文件备份/恢复往返、
#       整机镜像（文件盘）备份/恢复往返、完整性校验、
#       删除保护（锁定拒绝删除）、GC dry-run、服务启动健康检查
#       （加密仓库凭据 + 无许可时功能锁定为预期行为）。
#
# 用法：bash deploy/smoke-linux.sh
# 依赖：go ≥ 1.23、curl、bash。任何一步失败即以非零码退出。
set -euo pipefail

cd "$(dirname "$0")/.."
TMPROOT=$(mktemp -d)
BIN="$TMPROOT/sysos_backup"
WORK="$TMPROOT/work"
mkdir -p "$WORK"
trap 'rm -rf "$TMPROOT"' EXIT

echo "== 1/7 构建（Linux 原生）=="
go build -o "$BIN" ./cmd/sysos_backup

echo "== 2/7 单元测试 =="
go test ./... -count=1 -timeout 600s

echo "== 3/7 加密仓库 + 文件备份/恢复往返 =="
mkdir -p "$WORK/src/sub"
echo "smoke data $(date)" > "$WORK/src/a.txt"
head -c 200000 /dev/urandom > "$WORK/src/sub/b.bin"
head -c 1048576 /dev/zero > "$WORK/src/zeros.bin" # 零块：不落盘不上传
echo "smoke-passphrase-123" > "$WORK/pass"
"$BIN" init "$WORK/repo" -crypto -pass-file "$WORK/pass"
"$BIN" backup "$WORK/repo" "$WORK/src" -tag smoke -pass-file "$WORK/pass"
SNAP=$("$BIN" snapshots "$WORK/repo" -pass-file "$WORK/pass" | awk 'NR==2{print $1}')
[ -n "$SNAP" ] || { echo "未产生快照"; exit 1; }
"$BIN" restore "$WORK/repo" "$SNAP" "$WORK/restored" -pass-file "$WORK/pass"
cmp "$WORK/src/a.txt" "$WORK/restored/a.txt"
cmp "$WORK/src/sub/b.bin" "$WORK/restored/sub/b.bin"
cmp "$WORK/src/zeros.bin" "$WORK/restored/zeros.bin"

echo "== 4/7 整机镜像（文件盘）备份/恢复往返 =="
head -c 33554432 /dev/urandom > "$WORK/disk.img" # 32MiB 随机"磁盘"
"$BIN" image-backup "$WORK/repo" "$WORK/disk.img" -tag smoke-img -pass-file "$WORK/pass"
IMG=$("$BIN" images "$WORK/repo" -pass-file "$WORK/pass" | awk 'NR==2{print $1}')
[ -n "$IMG" ] || { echo "未产生镜像"; exit 1; }
"$BIN" image-restore "$WORK/repo" "$IMG" "$WORK/disk-restored.img" -pass-file "$WORK/pass"
cmp "$WORK/disk.img" "$WORK/disk-restored.img"

echo "== 5/7 完整性校验 =="
"$BIN" verify "$WORK/repo" -pass-file "$WORK/pass"
"$BIN" image-verify "$WORK/repo" -pass-file "$WORK/pass"

echo "== 6/7 删除保护 + GC =="
"$BIN" lock "$WORK/repo" "$SNAP" --until "2030-01-01" -pass-file "$WORK/pass"
# 锁定期间删除必须失败
if "$BIN" delete "$WORK/repo" "$SNAP" -pass-file "$WORK/pass" 2>/dev/null; then
  echo "锁定快照竟然被删除了——删除保护失效"; exit 1
fi
"$BIN" lock "$WORK/repo" "$SNAP" --unlock -pass-file "$WORK/pass"
"$BIN" gc "$WORK/repo" -dry-run -pass-file "$WORK/pass"

echo "== 7/7 服务启动健康检查（加密仓库凭据）=="
echo "web-pass-12345" > "$WORK/webpass"
"$BIN" web serve "$WORK/repo" --addr 127.0.0.1:18099 --password-file "$WORK/webpass" \
  --repo-pass-file "$WORK/pass" &
SRV=$!
sleep 2
curl -sf "http://127.0.0.1:18099/api/health" > /dev/null
echo "health ok（无许可时功能接口锁定为预期行为，健康检查不受许可门禁）"
kill $SRV 2>/dev/null || true
wait $SRV 2>/dev/null || true

echo "SMOKE PASS"

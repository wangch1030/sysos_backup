#!/usr/bin/env bash
# sysos_backup 服务端 Linux 安装脚本（systemd）。
# 用法：
#   sudo ./install.sh [--binary /path/to/sysos_backup] [--repo /var/lib/sysos-backup]
#                     [--addr 127.0.0.1:8080] [--user sysos-backup]
# 不做的事：不下载二进制（请自行构建或从发布包提供 --binary），不开放防火墙。
set -euo pipefail

BIN=""
REPO="/var/lib/sysos-backup"
ADDR="127.0.0.1:8080"
USER="sysos-backup"
HERE="$(cd "$(dirname "$0")" && pwd)"

while [ $# -gt 0 ]; do
  case "$1" in
    --binary) BIN="$2"; shift 2 ;;
    --repo)   REPO="$2"; shift 2 ;;
    --addr)   ADDR="$2"; shift 2 ;;
    --user)   USER="$2"; shift 2 ;;
    -h|--help) sed -n '2,8p' "$0"; exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

[ "$(id -u)" = "0" ] || { echo "需要 root（sudo）" >&2; exit 1; }
[ -n "$BIN" ] && [ -x "$BIN" ] || { echo "需要 --binary 指向可执行的 sysos_backup" >&2; exit 1; }

# 1. 专用用户与目录
if ! id "$USER" >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin "$USER"
fi
install -d -o "$USER" -g "$USER" -m 0700 "$REPO"

# 2. 二进制
install -m 0755 "$BIN" /usr/local/bin/sysos_backup

# 3. systemd 单元（地址注入）
install -m 0644 "$HERE/systemd/sysos-backup-server.service" /etc/systemd/system/sysos-backup-server.service
sed -i "s|--addr 127.0.0.1:8080|--addr $ADDR|" /etc/systemd/system/sysos-backup-server.service
sed -i "s|User=sysos-backup|User=$USER|; s|Group=sysos-backup|Group=$USER|" /etc/systemd/system/sysos-backup-server.service
sed -i "s|/var/lib/sysos-backup|$REPO|g" /etc/systemd/system/sysos-backup-server.service

systemctl daemon-reload
systemctl enable --now sysos-backup-server

echo
echo "已安装并启动 sysos-backup-server（$ADDR，仓库 $REPO）。"
echo "  查看状态: systemctl status sysos-backup-server"
echo "  查看日志: journalctl -u sysos-backup-server -f"
echo "  控制台口令: 首次启动生成于 $REPO/web-password（0600），登录后请妥善保管"
echo "  提示: 默认只监听 $ADDR；对外提供需反向代理 + TLS，或改 --addr 并配置防火墙"

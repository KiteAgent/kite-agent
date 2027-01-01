#!/usr/bin/env bash
# kite-agent 会话每小时快照：
#   data/sessions/*.jsonl → data/backups/hourly/sessions-<YYYYmmdd-HHMMSS>.tar.gz
# 保留最近 24 小时（按 mtime）。只读 sessions，不修改任何会话文件。
set -euo pipefail
umask 077
# 数据目录：默认 /var/lib/kite-agent，可用 KITE_DATA_DIR 环境变量覆盖
# （systemd unit 里也设了这个变量，两处保持一致即可）。
DATA_DIR="${KITE_DATA_DIR:-/var/lib/kite-agent}"
SRC="$DATA_DIR/sessions"
DEST="$DATA_DIR/backups/hourly"
mkdir -p "$DEST"
if [ ! -d "$SRC" ]; then
  echo "kite-agent-backup: skip（$SRC 不存在）"
  exit 0
fi
TS="$(date +%Y%m%d-%H%M%S)"
TMP="$DEST/.sessions-$TS.tar.gz.tmp"
trap 'rm -f "$TMP"' EXIT
tar -czf "$TMP" -C "$SRC" .
mv -f "$TMP" "$DEST/sessions-$TS.tar.gz"
trap - EXIT
find "$DEST" -maxdepth 1 -type f -name 'sessions-*.tar.gz' -mmin +1440 -delete
echo "kite-agent-backup: $DEST/sessions-$TS.tar.gz"

#!/usr/bin/env bash
# 每日 SQLite 在线备份 + 按日期轮转。由 dujiao-next-backup.timer 每天调用一次。
#
# 备份走 SQLite 在线备份 API（python3 标准库 sqlite3.Connection.backup），
# 源库在整个过程中可继续读写，不需要停服；备份完立刻做一次 PRAGMA integrity_check。
# 宿主一般没有 sqlite3 CLI，所以只用 python3，不额外装包。
#
# 用法：backup-sqlite-daily.sh [部署根目录，默认 /opt/dujiao-next]
# 依赖：python3（标准库 sqlite3）。
set -Eeuo pipefail

readonly KEEP_DAYS=7
readonly ROOT="${1:-/opt/dujiao-next}"
readonly DB_FILE="${ROOT}/data/db/dujiao.db"
readonly DEST_DIR="${ROOT}/backups/daily"

[[ -r "$DB_FILE" ]] || {
  printf '数据库不可读：%s\n' "$DB_FILE" >&2
  exit 1
}
mkdir -p -- "$DEST_DIR"
target="${DEST_DIR}/dujiao-$(date +%Y%m%d).db"

python3 - "$DB_FILE" "$target" <<'PY'
import os
import sqlite3
import sys

source_file, target_file = sys.argv[1], sys.argv[2]
try:
    with sqlite3.connect(f"file:{source_file}?mode=ro", uri=True) as source, sqlite3.connect(target_file) as copy:
        source.backup(copy)
        state = copy.execute("PRAGMA integrity_check").fetchone()[0]
    if state != "ok":
        raise RuntimeError(f"PRAGMA integrity_check = {state}")
except Exception as error:  # noqa: BLE001 - 备份失败一律非 0 退出并清掉半成品
    if os.path.exists(target_file):
        os.remove(target_file)
    sys.exit(f"备份失败：{error}")
print(f"备份完成：{target_file}（integrity_check=ok）")
PY

# 轮转：文件名里的日期可排序，保留最新 KEEP_DAYS 份，其余删除。
# 用 while read 而不是 mapfile：macOS 自带的 bash 3.2 没有 mapfile。
backups=()
while IFS= read -r file; do backups+=("$file"); done \
  < <(printf '%s\n' "${DEST_DIR}"/dujiao-*.db | sort)
for ((index = 0; index < ${#backups[@]} - KEEP_DAYS; index++)); do
  rm -f -- "${backups[index]}"
  printf '已删除过期备份：%s\n' "${backups[index]}"
done
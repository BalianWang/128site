#!/usr/bin/env bash
# 部署前数据完整性断言。必须在切换镜像 tag 之前运行，通过后才允许部署。
#
# 防的事故：用一份漏了 `./data/db:/app/db` 的 compose 起容器，数据写进容器可写层，
# 重建即丢；或者挂到了别的目录，起了一个全新空库，而部署脚本毫不知情地宣布成功。
#
# 检查三件事：
#   1. 实际生效的 compose 里 app 服务的 /app/db 是宿主绑定挂载，且源路径等于数据目录；
#   2. 宿主上的 dujiao.db 存在且可读；
#   3. 关键表行数不低于上次记录的基线（基线由本脚本在通过时写回）。
#
# 任一不满足即非 0 退出并打印具体原因，调用方必须中止部署。
# 用法：verify-deploy-state.sh [部署根目录，默认 /opt/dujiao-next]
# 依赖：docker compose、jq、python3（仅标准库 sqlite3）。
set -Eeuo pipefail

readonly REQUIRED_TABLES=(orders products payment_channels)
readonly ROOT="${1:-/opt/dujiao-next}"
readonly COMPOSE_FILE="${ROOT}/docker-compose.yml"
readonly DB_DIR="${ROOT}/data/db"
readonly DB_FILE="${DB_DIR}/dujiao.db"
readonly BASELINE_FILE="${ROOT}/backups/deploy-baseline.json"

fail() {
  printf '部署前数据完整性断言失败：%s\n' "$*" >&2
  printf '部署已中止，未切换镜像。\n' >&2
  exit 1
}

[[ -f "$COMPOSE_FILE" ]] || fail "找不到 compose 清单 ${COMPOSE_FILE}"

mount=$(docker compose -f "$COMPOSE_FILE" config --format json 2>/dev/null \
  | jq -r '.services.app.volumes[]? | select(.target == "/app/db") | "\(.type) \(.source)"' 2>/dev/null) \
  || fail "无法解析 ${COMPOSE_FILE}（docker compose config 失败）"

[[ -n "$mount" ]] || fail "app 服务没有挂载 /app/db，数据会写进容器可写层，重建即丢"
mount_type=${mount%% *}
mount_source=${mount#* }
[[ "$mount_type" == "bind" ]] || fail "/app/db 是 ${mount_type} 挂载，必须是宿主绑定挂载"

expected=$(cd "$DB_DIR" 2>/dev/null && pwd -P) || fail "数据目录不存在：${DB_DIR}"
# 两边都按真实路径比较：compose 一般保留符号链接原样，pwd -P 会解析掉。
resolved_source=$(cd "$mount_source" 2>/dev/null && pwd -P || printf '%s' "$mount_source")
[[ "$resolved_source" == "$expected" ]] || fail "/app/db 挂到了 ${mount_source}，期望 ${expected}"

[[ -r "$DB_FILE" ]] || fail "数据库文件不存在或不可读：${DB_FILE}"

counts=$(python3 - "$DB_FILE" "${REQUIRED_TABLES[@]}" <<'PY'
import json
import sqlite3
import sys

db_file, tables = sys.argv[1], sys.argv[2:]
connection = sqlite3.connect(f"file:{db_file}?mode=ro", uri=True)
try:
    counts = {table: connection.execute(f"SELECT count(*) FROM {table}").fetchone()[0] for table in tables}
finally:
    connection.close()
print(json.dumps(counts))
PY
) || fail "无法读取 ${DB_FILE} 的行数（库损坏或无权限）"

if [[ -f "$BASELINE_FILE" ]]; then
  regressions=$(jq -rn --argjson current "$counts" --slurpfile base "$BASELINE_FILE" '
    ($base[0]) as $b | $current | to_entries[]
    | select(.value < ($b[.key] // 0))
    | "\(.key) \(.value) < \($b[.key])"' 2>/dev/null) \
    || fail "基线文件不可解析：${BASELINE_FILE}"
  [[ -z "$regressions" ]] || fail "关键表行数低于上次基线：${regressions//$'\n'/, }"
fi

mkdir -p -- "$(dirname -- "$BASELINE_FILE")"
printf '%s\n' "$counts" | jq . >"$BASELINE_FILE"
printf '部署前断言通过：/app/db ← %s，行数 %s（基线已更新）\n' "$expected" "$counts"
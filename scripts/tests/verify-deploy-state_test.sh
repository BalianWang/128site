#!/usr/bin/env bash
# verify-deploy-state.sh 的行为测试：用假 docker 提供 compose config 输出，
# 覆盖"正常通过 / 缺 /app/db 挂载 / DB 缺失 / 行数回退"四条路径。
set -Eeuo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
VERIFY_SCRIPT=$(cd "${SCRIPT_DIR}/.." && pwd)/verify-deploy-state.sh

TEST_TMP=$(mktemp -d "${TMPDIR:-/tmp}/verify-deploy-state-test.XXXXXX")
trap 'rm -rf -- "$TEST_TMP"' EXIT

passed=0
failed=0
skipped=0

pass() {
  printf 'ok - %s\n' "$1"
  passed=$((passed + 1))
}

fail() {
  printf 'not ok - %s\n' "$1" >&2
  failed=$((failed + 1))
}

skip() {
  printf 'ok - %s # SKIP %s\n' "$1" "$2"
  skipped=$((skipped + 1))
}

if ! command -v jq >/dev/null 2>&1; then
  skip "verify-deploy-state tests" "jq is not installed"
  printf '\n%d passed, %d failed, %d skipped\n' "$passed" "$failed" "$skipped"
  exit 0
fi

# 假 docker：只实现 compose config --format json，输出由 FAKE_COMPOSE_JSON 指定。
mkdir -p "${TEST_TMP}/bin"
cat >"${TEST_TMP}/bin/docker" <<'SHIM'
#!/usr/bin/env bash
if [[ "${1:-}" == "compose" ]]; then
  cat "${FAKE_COMPOSE_JSON:?FAKE_COMPOSE_JSON not set}"
  exit 0
fi
printf 'fake docker: unsupported command %s\n' "$*" >&2
exit 1
SHIM
chmod +x "${TEST_TMP}/bin/docker"
export PATH="${TEST_TMP}/bin:${PATH}"

make_root() {
  local root=$1
  mkdir -p "${root}/data/db"
  python3 - "$root/data/db/dujiao.db" "${2:-10}" <<'PY'
import sqlite3
import sys

path, rows = sys.argv[1], int(sys.argv[2])
with sqlite3.connect(path) as connection:
    for table in ("orders", "products", "payment_channels"):
        connection.execute(f"CREATE TABLE {table} (id INTEGER PRIMARY KEY)")
        connection.executemany(f"INSERT INTO {table} (id) VALUES (?)", [(i,) for i in range(1, rows + 1)])
PY
  : >"${root}/docker-compose.yml"
}

write_compose_json() {
  local root=$1
  local target=$2
  local volume_entry=""
  if [[ -n "$target" ]]; then
    volume_entry=$(jq -cn --arg source "$target" --arg target "/app/db" '{type: "bind", source: $source, target: $target}')
  fi
  jq -cn --arg root "$root" --argjson volume "${volume_entry:-null}" '{
    services: {
      app: {
        volumes: (
          [{type: "bind", source: ($root + "/config.yml"), target: "/app/config.yml"}]
          + (if $volume then [$volume] else [] end)
        )
      }
    }
  }' >"${root}/compose.json"
  export FAKE_COMPOSE_JSON="${root}/compose.json"
}

run_verify() {
  local root=$1
  bash "$VERIFY_SCRIPT" "$root"
}

# 1. 正常通过：绑定挂载指向数据目录、库存在、无基线。
root_ok="${TEST_TMP}/ok"
make_root "$root_ok"
write_compose_json "$root_ok" "$(cd "$root_ok/data/db" && pwd -P)"
if output=$(run_verify "$root_ok" 2>&1) && [[ -f "${root_ok}/backups/deploy-baseline.json" ]]; then
  if jq -e '.orders == 10 and .products == 10 and .payment_channels == 10' \
    <"${root_ok}/backups/deploy-baseline.json" >/dev/null; then
    pass "正常部署：断言通过并写回基线"
  else
    fail "正常部署：基线内容不正确"
  fi
else
  fail "正常部署：应通过，实际失败：${output:-（无输出）}"
fi

# 2. 缺 /app/db 挂载：必须拒绝。
root_nomount="${TEST_TMP}/nomount"
make_root "$root_nomount"
write_compose_json "$root_nomount" ""
if output=$(run_verify "$root_nomount" 2>&1); then
  fail "缺挂载：应拒绝，实际通过"
elif [[ "$output" == *"/app/db"* ]]; then
  pass "缺挂载：拒绝并指出 /app/db"
else
  fail "缺挂载：拒绝原因不清楚：${output}"
fi

# 3. 挂错目录：必须拒绝。
root_wrong="${TEST_TMP}/wrong"
make_root "$root_wrong"
mkdir -p "${root_wrong}/other"
write_compose_json "$root_wrong" "$(cd "${root_wrong}/other" && pwd -P)"
if output=$(run_verify "$root_wrong" 2>&1); then
  fail "挂错目录：应拒绝，实际通过"
elif [[ "$output" == *"期望"* ]]; then
  pass "挂错目录：拒绝并打印期望路径"
else
  fail "挂错目录：拒绝原因不清楚：${output}"
fi

# 4. 数据库缺失：必须拒绝。
root_nodb="${TEST_TMP}/nodb"
make_root "$root_nodb"
write_compose_json "$root_nodb" "$(cd "$root_nodb/data/db" && pwd -P)"
rm -f -- "${root_nodb}/data/db/dujiao.db"
if output=$(run_verify "$root_nodb" 2>&1); then
  fail "DB 缺失：应拒绝，实际通过"
elif [[ "$output" == *"不存在或不可读"* ]]; then
  pass "DB 缺失：拒绝并说明库不可读"
else
  fail "DB 缺失：拒绝原因不清楚：${output}"
fi

# 5. 行数回退：基线 10 行、库里只剩 3 行，必须拒绝。
root_rollback="${TEST_TMP}/rollback"
make_root "$root_rollback" 10
write_compose_json "$root_rollback" "$(cd "$root_rollback/data/db" && pwd -P)"
run_verify "$root_rollback" >/dev/null 2>&1 || fail "行数回退：准备基线时脚本意外失败"
python3 - "${root_rollback}/data/db/dujiao.db" <<'PY'
import sqlite3
import sys

with sqlite3.connect(sys.argv[1]) as connection:
    connection.execute("DELETE FROM orders WHERE id > 3")
PY
if output=$(run_verify "$root_rollback" 2>&1); then
  fail "行数回退：应拒绝，实际通过"
elif [[ "$output" == *"低于上次基线"* ]]; then
  pass "行数回退：拒绝并指出回退的表"
else
  fail "行数回退：拒绝原因不清楚：${output}"
fi

printf '\n%d passed, %d failed, %d skipped\n' "$passed" "$failed" "$skipped"
((failed == 0))
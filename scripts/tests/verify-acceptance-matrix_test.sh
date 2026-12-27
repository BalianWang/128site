#!/usr/bin/env bash
# verify-acceptance-matrix.sh 的行为自测：用构造的 go test -json 事件样本驱动离线判定，
# 覆盖缺环境 / 空输出 / 漏一项 / 重复一项 / 某项 skip / 截断 JSON / 完整通过 七类，
# 外加额外子测试、父测试失败、包失败三类反例。本测试不跑 go test、不连 PG / Redis。
set -Eeuo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
VERIFY_SCRIPT=$(cd "${SCRIPT_DIR}/.." && pwd)/verify-acceptance-matrix.sh

TEST_TMP=$(mktemp -d "${TMPDIR:-/tmp}/verify-acceptance-matrix-test.XXXXXX")
trap 'rm -rf -- "$TEST_TMP"' EXIT

readonly PKG="github.com/dujiao-next/internal/app/httpserver/integrationtest"
readonly PARENT="TestAcceptanceMatrix"
readonly CHILDREN=(
  "01_callback_concurrency"
  "02_crash_recovery"
  "03_response_lost"
  "04_settlement_recovery"
  "05_decision_exclusivity"
  "06_refund_idempotency"
  "07_inventory_evidence"
  "08_auto_verification"
  "09_breaker_recovery"
  "10_legacy_link_payment"
  "11_overdue_todo"
  "12_runtime_dependencies"
)

passed=0
failed=0

pass() {
  printf 'ok - %s\n' "$1"
  passed=$((passed + 1))
}

fail() {
  printf 'not ok - %s\n' "$1" >&2
  failed=$((failed + 1))
}

# event <file> <action> [test]
event() {
  local file="$1" action="$2" test="${3:-}"
  if [[ -n "$test" ]]; then
    printf '{"Action":"%s","Package":"%s","Test":"%s"}\n' "$action" "$PKG" "$test" >>"$file"
  else
    printf '{"Action":"%s","Package":"%s"}\n' "$action" "$PKG" >>"$file"
  fi
}

# write_full_sample <file> [skip_child] [dup_child]
# 生成完整通过样本；skip_child 以 skip 收尾，dup_child 多跑一轮 run/pass。
write_full_sample() {
  local file="$1" skip_child="${2:-}" dup_child="${3:-}"
  : >"$file"
  event "$file" run
  event "$file" run "$PARENT"
  for child in "${CHILDREN[@]}"; do
    event "$file" run "$PARENT/$child"
    if [[ "$child" == "$skip_child" ]]; then
      event "$file" skip "$PARENT/$child"
    else
      event "$file" pass "$PARENT/$child"
    fi
    if [[ "$child" == "$dup_child" ]]; then
      # 重复一轮：第二次 run + pass 必须被判为重复。
      event "$file" run "$PARENT/$child"
      event "$file" pass "$PARENT/$child"
    fi
  done
  event "$file" pass "$PARENT"
  event "$file" pass
}

# expect_rc <desc> <expected_rc> <actual_rc>
expect_rc() {
  local desc="$1" expected="$2" actual="$3"
  if [[ "$actual" -eq "$expected" ]]; then
    pass "$desc (rc=$actual)"
  else
    fail "$desc (期望 rc=$expected, 实际 rc=$actual)"
  fi
}

run_judge() {
  local file="$1"
  set +e
  bash "$VERIFY_SCRIPT" --judge "$file" >"${TEST_TMP}/stdout" 2>"${TEST_TMP}/stderr"
  local rc=$?
  set -e
  printf '%s' "$rc"
}

# 1. 缺环境：--check-env 在缺任一夹具时必须非零；两者齐备时为 0。
set +e
env -u GPT_RECHARGE_TEST_PG_DSN -u GPT_RECHARGE_TEST_REDIS_ADDR \
  bash "$VERIFY_SCRIPT" --check-env >/dev/null 2>&1
rc_env_missing=$?
set -e
expect_rc "缺 PG/Redis 夹具时 --check-env 拒绝" 2 "$rc_env_missing"

set +e
GPT_RECHARGE_TEST_PG_DSN="host=127.0.0.1 port=55432 dbname=dujiao_t21" \
  GPT_RECHARGE_TEST_REDIS_ADDR="127.0.0.1:56379" \
  bash "$VERIFY_SCRIPT" --check-env >/dev/null 2>&1
rc_env_ok=$?
set -e
expect_rc "夹具齐备时 --check-env 通过" 0 "$rc_env_ok"

# DSN 指向非隔离库也必须拒绝。
set +e
GPT_RECHARGE_TEST_PG_DSN="host=127.0.0.1 dbname=other_db" \
  GPT_RECHARGE_TEST_REDIS_ADDR="127.0.0.1:56379" \
  bash "$VERIFY_SCRIPT" --check-env >/dev/null 2>&1
rc_env_db=$?
set -e
expect_rc "DSN 未指向 dujiao_t21 时拒绝" 2 "$rc_env_db"

# 2. 空输出。
: >"${TEST_TMP}/empty.json"
expect_rc "空输出判失败" 1 "$(run_judge "${TEST_TMP}/empty.json")"

# 3. 漏一项：缺 03_response_lost。
write_full_sample "${TEST_TMP}/missing.json"
# 删掉 03 的 run/pass 两行。
grep -v '03_response_lost' "${TEST_TMP}/missing.json" >"${TEST_TMP}/missing.trimmed"
expect_rc "漏一项判失败" 1 "$(run_judge "${TEST_TMP}/missing.trimmed")"

# 4. 重复一项：07 多一轮。
write_full_sample "${TEST_TMP}/dup.json" "" "07_inventory_evidence"
expect_rc "重复一项判失败" 1 "$(run_judge "${TEST_TMP}/dup.json")"

# 5. 某项 skip：05 走 skip。
write_full_sample "${TEST_TMP}/skip.json" "05_decision_exclusivity"
expect_rc "某项 skip 判失败" 1 "$(run_judge "${TEST_TMP}/skip.json")"

# 6. 截断 JSON：完整样本后追加半行未闭合 JSON。
write_full_sample "${TEST_TMP}/truncated.json"
printf '{"Action":"fail","Package":"%s","Test":"%s/09_breaker' "$PKG" "$PARENT" >>"${TEST_TMP}/truncated.json"
expect_rc "截断 JSON 判失败" 1 "$(run_judge "${TEST_TMP}/truncated.json")"

# 7. 完整通过样本。
write_full_sample "${TEST_TMP}/full.json"
expect_rc "完整通过样本判通过" 0 "$(run_judge "${TEST_TMP}/full.json")"

# 反例 A：额外直属子测试。
write_full_sample "${TEST_TMP}/extra.json"
event "${TEST_TMP}/extra.json" run "$PARENT/99_unexpected"
event "${TEST_TMP}/extra.json" pass "$PARENT/99_unexpected"
expect_rc "额外子测试判失败" 1 "$(run_judge "${TEST_TMP}/extra.json")"

# 反例 B：父测试 fail。
write_full_sample "${TEST_TMP}/parent_fail.json"
printf '{"Action":"fail","Package":"%s","Test":"%s"}\n' "$PKG" "$PARENT" >>"${TEST_TMP}/parent_fail.json"
expect_rc "父测试 fail 判失败" 1 "$(run_judge "${TEST_TMP}/parent_fail.json")"

# 反例 C：包结果 fail。
write_full_sample "${TEST_TMP}/pkg_fail.json"
printf '{"Action":"fail","Package":"%s"}\n' "$PKG" >>"${TEST_TMP}/pkg_fail.json"
expect_rc "包结果非 ok 判失败" 1 "$(run_judge "${TEST_TMP}/pkg_fail.json")"

printf '\n%d passed, %d failed\n' "$passed" "$failed"
[[ "$failed" -eq 0 ]]

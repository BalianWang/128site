#!/usr/bin/env bash
# reset_args 等夹具函数输出受控参数，需要按词拆分；文件级关闭 SC2046/SC2086。
# shellcheck disable=SC2046,SC2086
# cleanup-gpt-test-channel.sh 的行为自测：
# - 默认 dry-run 只读、不改 DB（前后哈希一致），列出终态与未完成前置；
# - 缺 backup_id / Access 凭据 / 未显式 force 时绝不调用 reset；
# - 存在未完成 MOCK001 测试单（或支付/卡密/任务前置）时拒绝强制 reset；
# - 全部终态且参数齐备时，携带备份 ID、Access 头与合法 Origin/Sec-Fetch-Site
#   调用 Worker 管理 reset（confirm=true, force=true）。
# 用 python3 sqlite3 构造夹具，不依赖真实生产数据。
set -Eeuo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "${SCRIPT_DIR}/../.." && pwd)
CLEANUP_SCRIPT="${REPO_ROOT}/scripts/cleanup-gpt-test-channel.sh"
STUB="${SCRIPT_DIR}/helpers/mock_http_stub.py"

TMP_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/cleanup-gpt-test.XXXXXX")
cleanup_server() {
  if [[ -n "${SERVER_PID:-}" ]]; then
    kill -TERM "$SERVER_PID" 2>/dev/null || true
    for _ in $(seq 1 20); do
      kill -0 "$SERVER_PID" 2>/dev/null || break
      sleep 0.05
    done
    kill -KILL "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
    SERVER_PID=""
  fi
}
trap 'rm -rf -- "$TMP_ROOT"; cleanup_server' EXIT

passed=0
failed=0
pass() { printf 'ok - %s\n' "$1"; passed=$((passed + 1)); }
fail() { printf 'not ok - %s\n' "$1" >&2; failed=$((failed + 1)); }

# build_db <path> <state>：state=blockers|clean。
build_db() {
  local db="$1" state="$2"
  python3 - "$db" "$state" <<'PY'
import sqlite3, sys
db, state = sys.argv[1], sys.argv[2]
con = sqlite3.connect(db)
cur = con.cursor()
cur.executescript("""
CREATE TABLE product_skus (id INTEGER PRIMARY KEY, sku_code TEXT, product_id INTEGER);
CREATE TABLE orders (
  id INTEGER PRIMARY KEY, order_no TEXT, status TEXT,
  created_at TEXT, updated_at TEXT, deleted_at TEXT
);
CREATE TABLE order_items (
  id INTEGER PRIMARY KEY, order_id INTEGER, sku_snapshot_json TEXT
);
CREATE TABLE payments (
  id INTEGER PRIMARY KEY, order_id INTEGER, status TEXT, amount TEXT
);
CREATE TABLE order_refund_records (
  id INTEGER PRIMARY KEY, order_id INTEGER, amount TEXT, created_at TEXT
);
CREATE TABLE card_secrets (
  id INTEGER PRIMARY KEY, sku_id INTEGER, status TEXT,
  quarantined_at TEXT, deleted_at TEXT
);
CREATE TABLE gpt_recharge_tasks (
  id INTEGER PRIMARY KEY, child_order_id INTEGER, parent_order_id INTEGER,
  status TEXT, deleted_at TEXT
);
""")
cur.execute("INSERT INTO product_skus VALUES (3,'PLUS',1),(99,'MOCK001',1)")

def order(oid, no, status, item_code, plan):
    cur.execute("INSERT INTO orders(id,order_no,status) VALUES (?,?,?)", (oid,no,status))
    import json
    snap = json.dumps({"sku_code": item_code, "plan_type": plan})
    cur.execute("INSERT INTO order_items(order_id,sku_snapshot_json) VALUES (?,?)", (oid,snap))

if state == "blockers":
    # 未完成的 MOCK001 单：支付发起 + 卡密预留 + 任务处理中。
    order(1001, "00000000-0000-4000-8000-000000000001", "pending_payment", "MOCK001", "mock001")
    cur.execute("INSERT INTO payments(order_id,status,amount) VALUES (1001,'initiated','0.01')")
    cur.execute("INSERT INTO card_secrets(sku_id,status,quarantined_at) VALUES (99,'reserved',NULL)")
    cur.execute("INSERT INTO gpt_recharge_tasks(child_order_id,parent_order_id,status) VALUES (1001,NULL,'processing')")
    # 真实 PLUS 未完成单不得计入测试通道阻塞。
    order(1002, "00000000-0000-4000-8000-000000000002", "pending_payment", "PLUS", "plus")
    cur.execute("INSERT INTO payments(order_id,status,amount) VALUES (1002,'initiated','128.00')")
else:
    # 全部终态：已完成订单/成功支付/已用卡/成功任务/退款记录（退款无独立状态列）。
    order(1001, "00000000-0000-4000-8000-000000000001", "completed", "MOCK001", "mock001")
    cur.execute("INSERT INTO payments(order_id,status,amount) VALUES (1001,'success','0.01')")
    cur.execute("INSERT INTO order_refund_records(order_id,amount,created_at) VALUES (1001,'0.01','2026-12-30T00:00:00Z')")
    cur.execute("INSERT INTO card_secrets(sku_id,status,quarantined_at) VALUES (99,'used',NULL)")
    cur.execute("INSERT INTO gpt_recharge_tasks(child_order_id,parent_order_id,status) VALUES (1001,NULL,'succeeded')")

# 另一笔已取消的 MOCK 单（终态）。
order(1003, "00000000-0000-4000-8000-000000000003", "canceled", "MOCK001", "mock001")
cur.execute("INSERT INTO payments(order_id,status,amount) VALUES (1003,'failed','0.01')")
cur.execute("INSERT INTO card_secrets(sku_id,status,quarantined_at) VALUES (99,'available',NULL)")

con.commit(); con.close()
PY
}

start_reset_stub() {
  local dir="$1"
  local routes="$dir/routes.json"
  cat >"$routes" <<'JSON'
{
  "routes": [
    {"method": "GET", "path": "/__admin/api/orders", "status": 200,
     "body": {"orders": [{"order_no": "00000000-0000-4000-8000-000000000001", "status": "pending"}]}},
    {"method": "POST", "path": "/__admin/api/reset", "status": 200,
     "body": {"ok": true, "reset": true, "forced": true, "counts": {"orders": 1}}}
  ],
  "default": {"status": 404, "body": {"code": 40404}}
}
JSON
  REQUEST_LOG="$dir/requests.jsonl"
  : >"$REQUEST_LOG"
  python3 "$STUB" "$routes" "$REQUEST_LOG" >"$dir/stub.out" 2>&1 &
  SERVER_PID=$!
  for _ in $(seq 1 50); do
    grep -q '^PORT=' "$dir/stub.out" 2>/dev/null && break
    kill -0 "$SERVER_PID" 2>/dev/null || { cat "$dir/stub.out" >&2; return 1; }
    sleep 0.1
  done
  PORT=$(sed -n 's/^PORT=//p' "$dir/stub.out" | head -1)
  ADMIN_URL="http://127.0.0.1:${PORT}"
}

stop_stub() {
  cleanup_server
}

reset_args() {
  local db="$1"
  printf '%s\n' \
    "--db ${db}" \
    "--force-reset-worker" \
    "--worker-admin-url ${ADMIN_URL}" \
    "--access-client-id test-cid" \
    "--access-client-secret test-csec" \
    "--backup-id backup-20261230"
}

# 1. 默认 dry-run：阻塞夹具退出 0、列出未完成单、DB 哈希不变。
dir="$TMP_ROOT/dry"
mkdir -p "$dir"
db="$dir/dujiao.db"
build_db "$db" blockers
before=$(shasum -a 256 "$db" | awk '{print $1}')
set +e
bash "$CLEANUP_SCRIPT" --db "$db" >"$dir/out" 2>"$dir/err"
rc=$?
set -e
after=$(shasum -a 256 "$db" | awk '{print $1}')
if [[ $rc -eq 0 ]]; then pass "dry-run 阻塞夹具退出码 0"; else fail "dry-run 应退出 0，实际 ${rc}：$(cat "$dir/err")"; fi
if [[ "$before" == "$after" ]]; then pass "dry-run 未修改 SQLite 文件"; else fail "dry-run 修改了 DB（哈希变化）"; fi
if grep -q '00000000-0000-4000-8000-000000000001' "$dir/out" && grep -qiE 'BLOCK|unfinished|未完成|阻塞' "$dir/out"; then
  pass "dry-run 列出未完成 MOCK001 订单"
else
  fail "dry-run 未正确列出阻塞单：$(cat "$dir/out")"
fi
if grep -q '00000000-0000-4000-8000-000000000002' "$dir/out"; then
  fail "真实 PLUS 订单不应计入 MOCK001 清理阻塞"
else
  pass "真实 PLUS 未完成单未混入测试通道统计"
fi
# 终态/表缺失容错：输出应包含表名与计数或 not found。
if grep -qiE 'orders|order_items|payments|card_secrets|gpt_recharge_tasks' "$dir/out"; then
  pass "dry-run 覆盖主要表统计"
else
  fail "dry-run 缺少表统计输出"
fi

# 2. 终态夹具 dry-run 报告无阻塞。
dir="$TMP_ROOT/clean-dry"
mkdir -p "$dir"
db="$dir/dujiao.db"
build_db "$db" clean
set +e
bash "$CLEANUP_SCRIPT" --db "$db" >"$dir/out" 2>"$dir/err"
rc=$?
set -e
if [[ $rc -eq 0 ]] && ! grep -q '^BLOCKER' "$dir/out"; then
  pass "全部终态时无 BLOCKER"
else
  fail "终态夹具不应有阻塞：rc=${rc}；$(cat "$dir/out")"
fi

# 3-5. 参数缺失：任何情况下都不得发起 reset。
dir="$TMP_ROOT/no-backup"
mkdir -p "$dir"; db="$dir/dujiao.db"; build_db "$db" clean
start_reset_stub "$dir"
set +e
bash "$CLEANUP_SCRIPT" --db "$db" --force-reset-worker \
  --worker-admin-url "$ADMIN_URL" \
  --access-client-id cid --access-client-secret sec >"$dir/out" 2>"$dir/err"
rc_no_backup=$?
set -e
if [[ $rc_no_backup -ne 0 ]]; then pass "缺 backup_id 拒绝 reset (rc=$rc_no_backup)"; else fail "缺 backup_id 应失败"; fi
if [[ -s "$REQUEST_LOG" ]]; then fail "缺 backup_id 时不应有 HTTP 请求"; else pass "缺 backup_id 未发请求"; fi
stop_stub

dir="$TMP_ROOT/no-cred"
mkdir -p "$dir"; db="$dir/dujiao.db"; build_db "$db" clean
start_reset_stub "$dir"
set +e
bash "$CLEANUP_SCRIPT" --db "$db" --force-reset-worker \
  --worker-admin-url "$ADMIN_URL" --backup-id bk >"$dir/out" 2>"$dir/err"
rc_no_cred=$?
set -e
if [[ $rc_no_cred -ne 0 ]]; then pass "缺 Access 凭据拒绝 reset (rc=$rc_no_cred)"; else fail "缺凭据应失败"; fi
if [[ -s "$REQUEST_LOG" ]]; then fail "缺凭据时不应有 HTTP 请求"; else pass "缺凭据未发请求"; fi
stop_stub

dir="$TMP_ROOT/no-force-flag"
mkdir -p "$dir"; db="$dir/dujiao.db"; build_db "$db" clean
start_reset_stub "$dir"
set +e
bash "$CLEANUP_SCRIPT" --db "$db" \
  --worker-admin-url "$ADMIN_URL" --backup-id bk \
  --access-client-id cid --access-client-secret sec >"$dir/out" 2>"$dir/err"
rc_dry=$?
set -e
if [[ $rc_dry -eq 0 ]]; then pass "未显式 --force-reset-worker 时保持 dry-run"; else fail "dry-run 应成功，rc=$rc_dry"; fi
if [[ -s "$REQUEST_LOG" ]]; then fail "未 force 时不应 POST reset"; else pass "未 force 未发 reset 请求"; fi
stop_stub

# 6. 有未完成测试单时，即使参数齐备也拒绝 reset，且不调用 Worker。
dir="$TMP_ROOT/blocked-force"
mkdir -p "$dir"; db="$dir/dujiao.db"; build_db "$db" blockers
start_reset_stub "$dir"
set +e
# shellcheck disable=SC2046
bash "$CLEANUP_SCRIPT" $(reset_args "$db") >"$dir/out" 2>"$dir/err"
rc_blocked=$?
set -e
if [[ $rc_blocked -ne 0 ]]; then pass "存在未完成测试单时拒绝强制 reset (rc=$rc_blocked)"; else fail "阻塞时强制 reset 应失败"; fi
if [[ -s "$REQUEST_LOG" ]]; then fail "阻塞时不应请求 Worker reset"; else pass "阻塞时未发 reset 请求"; fi
if grep -qiE '拒绝|block|未完成|前置' "$dir/err" "$dir/out"; then pass "阻塞原因清晰输出"; else fail "缺少阻塞说明"; fi
stop_stub

# 7. 终态 + 齐备参数：真正 POST reset，请求体/头正确。
dir="$TMP_ROOT/force-ok"
mkdir -p "$dir"; db="$dir/dujiao.db"; build_db "$db" clean
start_reset_stub "$dir"
set +e
# shellcheck disable=SC2046
bash "$CLEANUP_SCRIPT" $(reset_args "$db") >"$dir/out" 2>"$dir/err"
rc_ok=$?
set -e
if [[ $rc_ok -eq 0 ]]; then pass "齐备参数的强制 reset 成功 (rc=0)"; else fail "强制 reset 失败 rc=${rc_ok}：$(cat "$dir/err")"; fi

python3 - "$REQUEST_LOG" "$ADMIN_URL" <<'PY'
import json, sys
log_path, admin = sys.argv[1], sys.argv[2]
posts = []
with open(log_path, encoding="utf-8") as f:
    for line in f:
        rec = json.loads(line)
        if rec["method"] == "POST" and rec["path"] == "/__admin/api/reset":
            posts.append(rec)
assert len(posts) == 1, f"expected 1 reset POST, got {len(posts)}"
r = posts[0]
assert r["body"]["confirm"] is True, "confirm must be true"
assert r["body"]["force"] is True, "force must be true"
assert r["body"]["backup_id"] == "backup-20261230", "backup_id mismatch"
h = r["headers"]
assert h.get("content-type", "").startswith("application/json"), h
assert h.get("origin") == admin, f"origin={h.get('origin')!r}"
assert h.get("sec-fetch-site") == "same-origin", h
assert h.get("cf-access-client-id") == "test-cid", h
assert h.get("cf-access-client-secret") == "test-csec", h
print("ok - reset 请求体与 Origin/Sec-Fetch/Access 头正确")
PY
stop_stub

# 8. 无本地 DB 时走 Worker admin API：远端仍有非终态订单则拒绝。
dir="$TMP_ROOT/remote-block"
mkdir -p "$dir"
start_reset_stub "$dir"
set +e
bash "$CLEANUP_SCRIPT" --force-reset-worker \
  --worker-admin-url "$ADMIN_URL" --backup-id bk \
  --access-jwt "eyJ.test.sig" >"$dir/out" 2>"$dir/err"
rc_remote=$?
set -e
if [[ $rc_remote -ne 0 ]]; then pass "远端未完成订单阻断 reset (rc=$rc_remote)"; else fail "远端阻塞应拒绝 reset"; fi
if grep -q '"path": "/__admin/api/reset"' "$REQUEST_LOG" 2>/dev/null; then
  fail "远端阻塞时不应 reset"
else
  pass "远端阻塞时未发 reset"
fi
if grep -qiE 'jwt|access' "$dir/out" "$dir/err" && grep -q 'eyJ.test.sig' "$dir/out" "$dir/err"; then
  fail "输出泄露 Access JWT"
else
  pass "未泄露 Access JWT"
fi
stop_stub

# 9. 不存在的表（如旧版本 schema）优雅报告 not found，而不是崩溃。
dir="$TMP_ROOT/missing-tables"
mkdir -p "$dir"; db="$dir/empty.db"
python3 - "$db" <<'PY'
import sqlite3, sys
con = sqlite3.connect(sys.argv[1]); con.execute("CREATE TABLE unrelated(id INTEGER)"); con.commit(); con.close()
PY
set +e
bash "$CLEANUP_SCRIPT" --db "$db" >"$dir/out" 2>"$dir/err"
rc_empty=$?
set -e
if [[ $rc_empty -eq 0 ]] && grep -qiE 'not found|不存在|missing' "$dir/out"; then
  pass "缺失表优雅降级"
else
  fail "缺失表处理异常 rc=$rc_empty out=$(cat "$dir/out") err=$(cat "$dir/err")"
fi

# 10. 传入带 /api/v1 业务前缀的管理 URL 时，reset 仍命中源站根路径，
#     且 Origin 头为剥离前缀后的源。
dir="$TMP_ROOT/force-prefix"
mkdir -p "$dir"; db="$dir/dujiao.db"; build_db "$db" clean
start_reset_stub "$dir"
set +e
bash "$CLEANUP_SCRIPT" --db "$db" --force-reset-worker \
  --worker-admin-url "${ADMIN_URL}/api/v1" \
  --access-client-id cid --access-client-secret sec \
  --backup-id backup-prefix >"$dir/out" 2>"$dir/err"
rc_prefix=$?
set -e
if [[ $rc_prefix -eq 0 ]]; then pass "带业务前缀的管理 URL 可规范化后 reset (rc=0)"; else fail "前缀 URL reset 失败 rc=${rc_prefix}：$(cat "$dir/err")"; fi
if grep -q '"path": "/__admin/api/reset"' "$REQUEST_LOG" 2>/dev/null; then
  pass "reset 请求命中根路径 /__admin/api/reset"
else
  fail "未命中根 reset 路径：$(cat "$REQUEST_LOG" 2>/dev/null)"
fi
if grep -q '/api/v1/__admin' "$REQUEST_LOG" 2>/dev/null; then
  fail "错误地保留了 /api/v1 管理前缀"
else
  pass "未出现 /api/v1/__admin 错误拼接"
fi
if grep -q "\"origin\": \"${ADMIN_URL}\"" "$REQUEST_LOG" 2>/dev/null; then
  pass "Origin 头使用剥离前缀后的源"
else
  fail "Origin 头不正确：$(grep -o '\"origin\": \"[^\"]*\"' "$REQUEST_LOG" 2>/dev/null | head -1)"
fi
stop_stub

# 11. 本地 SQLite 缺关键表（范围未知）时，若 Worker 远端订单清单可解析且无阻塞，
#     允许在备份+凭据+同源头齐备时 reset；远端有未终态单则仍被阻断。
dir="$TMP_ROOT/unknown-scope-remote-ok"
mkdir -p "$dir"; db="$dir/partial.db"
python3 - "$db" <<'PY'
import sqlite3, sys
con = sqlite3.connect(sys.argv[1])
con.execute("CREATE TABLE unrelated(id INTEGER)")
con.commit(); con.close()
PY
cat >"$dir/routes.json" <<'JSON'
{
  "routes": [
    {"method": "GET", "path": "/__admin/api/orders", "status": 200,
     "body": {"orders": []}},
    {"method": "POST", "path": "/__admin/api/reset", "status": 200,
     "body": {"ok": true, "reset": true, "counts": {"orders": 0}}}
  ],
  "default": {"status": 404, "body": {"code": 40404}}
}
JSON
REQUEST_LOG="$dir/requests.jsonl"; : >"$REQUEST_LOG"
python3 "$STUB" "$dir/routes.json" "$REQUEST_LOG" >"$dir/stub.out" 2>&1 &
SERVER_PID=$!
for _ in $(seq 1 50); do grep -q '^PORT=' "$dir/stub.out" 2>/dev/null && break; sleep 0.1; done
PORT=$(sed -n 's/^PORT=//p' "$dir/stub.out" | head -1); ADMIN_URL="http://127.0.0.1:${PORT}"
set +e
bash "$CLEANUP_SCRIPT" --db "$db" --force-reset-worker \
  --worker-admin-url "$ADMIN_URL" \
  --access-client-id cid --access-client-secret sec \
  --backup-id backup-unknown-scope >"$dir/out" 2>"$dir/err"
rc_unknown_ok=$?
set -e
if [[ $rc_unknown_ok -eq 0 ]]; then pass "本地范围未知但远端清单为空时可执行受控 reset (rc=0)"; else fail "应允许远端兜底 reset，rc=${rc_unknown_ok}：$(cat "$dir/err")"; fi
if grep -q '"path": "/__admin/api/reset"' "$REQUEST_LOG" 2>/dev/null; then
  pass "远端兜底后实际调用 reset"
else
  fail "未调用 reset；err=$(cat "$dir/err")"
fi
stop_stub

dir="$TMP_ROOT/unknown-scope-remote-blocked"
mkdir -p "$dir"; db="$dir/partial.db"
cp "$TMP_ROOT/unknown-scope-remote-ok/partial.db" "$db" 2>/dev/null || true
start_reset_stub "$dir"
set +e
bash "$CLEANUP_SCRIPT" --db "$db" --force-reset-worker \
  --worker-admin-url "$ADMIN_URL" \
  --access-client-id cid --access-client-secret sec \
  --backup-id backup-blocked >"$dir/out" 2>"$dir/err"
rc_unknown_blocked=$?
set -e
if [[ $rc_unknown_blocked -ne 0 ]]; then pass "远端存在未终态订单时拒绝 reset (rc=$rc_unknown_blocked)"; else fail "远端阻塞时不应成功 reset"; fi
if grep -q '"path": "/__admin/api/reset"' "$REQUEST_LOG" 2>/dev/null; then
  fail "存在远端阻塞单时不应 POST reset"
else
  pass "远端阻塞时未发 reset"
fi
stop_stub

# 12. 无本地 DB 时，远端订单响应结构异常/空状态必须 fail-closed：
#     即使有备份、Access、同源头且无已知阻塞，也不得 POST reset。
start_orders_stub() {
  local dir="$1" mode="$2" payload="$3"
  python3 - "$dir/routes.json" "$mode" "$payload" <<'PY'
import json, sys
out_path, mode, payload = sys.argv[1], sys.argv[2], sys.argv[3]
order_route = {
    "method": "GET",
    "path": "/__admin/api/orders",
    "status": 200,
}
if mode == "raw":
    order_route["body"] = {"raw": payload}
else:
    order_route["body"] = json.loads(payload)
reset_route = {
    "method": "POST",
    "path": "/__admin/api/reset",
    "status": 200,
    "body": {"ok": True},
}
json.dump({
    "routes": [order_route, reset_route],
    "default": {"status": 404, "body": {"code": 40404}},
}, open(out_path, "w", encoding="utf-8"), ensure_ascii=False)
PY
  REQUEST_LOG="$dir/requests.jsonl"; : >"$REQUEST_LOG"
  python3 "$STUB" "$dir/routes.json" "$REQUEST_LOG" >"$dir/stub.out" 2>&1 &
  SERVER_PID=$!
  for _ in $(seq 1 50); do grep -q '^PORT=' "$dir/stub.out" 2>/dev/null && break; sleep 0.1; done
  PORT=$(sed -n 's/^PORT=//p' "$dir/stub.out" | head -1)
  ADMIN_URL="http://127.0.0.1:${PORT}"
}

while IFS='|' read -r case_name mode payload; do
  dir="$TMP_ROOT/remote-scope-${case_name}"
  mkdir -p "$dir"
  start_orders_stub "$dir" "$mode" "$payload"
  set +e
  bash "$CLEANUP_SCRIPT" --force-reset-worker \
    --worker-admin-url "$ADMIN_URL" \
    --access-client-id cid --access-client-secret sec \
    --backup-id "bk-${case_name}" >"$dir/out" 2>"$dir/err"
  rc_bad_remote=$?
  set -e
  if [[ $rc_bad_remote -eq 3 ]]; then
    pass "远端范围不可确认（${case_name}）时退出码 3"
  else
    fail "远端异常响应（${case_name}）应退出 3，实际 ${rc_bad_remote}：$(cat "$dir/err")"
  fi
  if grep -q '"path": "/__admin/api/reset"' "$REQUEST_LOG" 2>/dev/null; then
    fail "远端范围未知（${case_name}）时不得 POST reset"
  else
    pass "远端范围未知（${case_name}）未调用 reset"
  fi
  stop_stub
done <<'CASES'
object|json|{"orders":{}}
empty-status|json|{"orders":[{"status":""}]}
invalid-json|raw|{not-valid-json
CASES

# 12b. 无 --db 时，完整且合法的空 Worker 订单清单可作为 Worker reset 范围确认；
#      但必须明确 Go 侧 payments/refunds/cards/tasks 未核验。
dir="$TMP_ROOT/remote-empty-known"
mkdir -p "$dir"
start_orders_stub "$dir" json '{"orders":[]}'
set +e
bash "$CLEANUP_SCRIPT" --force-reset-worker \
  --worker-admin-url "$ADMIN_URL" \
  --access-client-id cid --access-client-secret sec \
  --backup-id bk-empty-known >"$dir/out" 2>"$dir/err"
rc_empty_remote=$?
set -e
if [[ $rc_empty_remote -eq 0 ]]; then
  pass "完整空 Worker 订单清单允许受控 Worker reset (rc=0)"
else
  fail "合法空远端清单不应被拒绝：rc=${rc_empty_remote} err=$(cat "$dir/err")"
fi
if grep -q '"path": "/__admin/api/reset"' "$REQUEST_LOG" 2>/dev/null; then
  pass "合法空远端清单后实际调用 reset"
else
  fail "合法空远端清单未调用 reset：$(cat "$dir/err")"
fi
if grep -q 'Go payments/refunds/cards/tasks were NOT verified' "$dir/out" "$dir/err" 2>/dev/null; then
  pass "明确提示 Go 侧支付/退款/卡密/任务未核验"
else
  fail "缺少 Go 侧未核验范围提示"
fi
stop_stub

# 13. 阻塞型表缺少关键列（如 payments.status）也必须标记 scope_unknown。
dir="$TMP_ROOT/missing-blocker-column"
mkdir -p "$dir"; db="$dir/dujiao.db"
build_db "$db" blockers
python3 - "$db" <<'PY'
import sqlite3, sys
con = sqlite3.connect(sys.argv[1])
con.execute("ALTER TABLE payments DROP COLUMN status")
con.commit(); con.close()
PY
set +e
bash "$CLEANUP_SCRIPT" --db "$db" >"$dir/out" 2>"$dir/err"
rc_missing_col=$?
set -e
if [[ $rc_missing_col -eq 0 ]] && grep -q '^scope_unknown=1' "$dir/out"; then
  pass "缺少 payments.status 时标记 scope_unknown=1"
else
  fail "缺少阻塞列未正确标记范围：rc=$rc_missing_col out=$(cat "$dir/out") err=$(cat "$dir/err")"
fi
if grep -qi 'payments.*status' "$dir/out"; then
  pass "输出 payments.status 缺失明细"
else
  fail "未输出 payments.status 缺失明细"
fi

# 14. worker 管理 URL 含 userinfo 时拒绝；任何输出都不得包含密码。
dir="$TMP_ROOT/cleanup-userinfo"
mkdir -p "$dir"
set +e
bash "$CLEANUP_SCRIPT" --force-reset-worker \
  --worker-admin-url 'http://user:cleanup-secret-token@127.0.0.1:9999' \
  --access-client-id cid --access-client-secret sec \
  --backup-id bk >"$dir/out" 2>"$dir/err"
rc_cleanup_userinfo=$?
set -e
if [[ $rc_cleanup_userinfo -eq 2 ]]; then
  pass "cleanup 拒绝含 userinfo 的管理 URL (rc=2)"
else
  fail "cleanup userinfo URL 应参数错误退出，实际 $rc_cleanup_userinfo"
fi
if grep -q 'cleanup-secret-token' "$dir/out" "$dir/err" 2>/dev/null; then
  fail "cleanup 输出泄露 URL 密码"
else
  pass "cleanup 输出未包含 URL 密码"
fi

# 15. 显式 --origin 必须是纯来源；带路径或 userinfo 都在发请求前拒绝。
for bad_origin in 'https://shop.example/dj-admin' 'https://user:origin-secret@shop.example'; do
  dir="$TMP_ROOT/bad-origin-$(printf '%s' "$bad_origin" | shasum | cut -c1-8)"
  mkdir -p "$dir"
  set +e
  bash "$CLEANUP_SCRIPT" --force-reset-worker \
    --worker-admin-url 'http://127.0.0.1:9999' \
    --access-client-id cid --access-client-secret sec \
    --backup-id bk --origin "$bad_origin" >"$dir/out" 2>"$dir/err"
  rc_bad_origin=$?
  set -e
  if [[ $rc_bad_origin -eq 2 ]]; then
    pass "非法 --origin 被拒绝 (rc=2)"
  else
    fail "非法 --origin 应退出 2，实际 ${rc_bad_origin}"
  fi
  if grep -q 'origin-secret' "$dir/out" "$dir/err" 2>/dev/null; then
    fail "非法 --origin 输出泄露密码"
  else
    pass "非法 --origin 未泄露凭据"
  fi
done

echo
echo "cleanup shell tests: $passed passed, $failed failed"
if [[ $failed -ne 0 ]]; then exit 1; fi

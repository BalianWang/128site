#!/usr/bin/env bash
# 测试夹具参数来自受控临时 YAML/函数输出，需要按词拆分；文件级关闭 SC2046/SC2086。
# shellcheck disable=SC2046,SC2086
# verify-gpt-test-channel-config.sh 的行为自测。
# 用临时 YAML 与本地 Python HTTP fixture 模拟店铺/Worker/管理面，覆盖：
# 缺配置、真实/mock key 相同、公开目录泄露、plan 过滤返回真实档、搜索泄露、
# 支付最小金额超标、Worker 非 production、危险场景在允许列表、401/403、
# 生产缺 Access 凭据，以及全部通过的正常夹具。
# 不访问真实网络；不打印任何密钥。
set -Eeuo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "${SCRIPT_DIR}/../.." && pwd)
VERIFY_SCRIPT="${REPO_ROOT}/scripts/verify-gpt-test-channel-config.sh"
STUB="${SCRIPT_DIR}/helpers/mock_http_stub.py"

TMP_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/verify-gpt-test-channel.XXXXXX")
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

# write_config <path> <real_key> <mock_key> [enabled]
write_config() {
  local path="$1" real_key="$2" mock_key="$3" enabled="${4:-true}"
  cat >"$path" <<YAML
web:
  admin_path: "/dj-admin-test"
gpt_recharge:
  enabled: true
  product_id: "3"
  epay_channel_id: 1
  merchant_base_url: "https://merchant.example.test/api/v1"
  merchant_api_key: "${real_key}"
  merchant_contract_version: "real-contract-v1"
  account_probe_base_url: "https://chatgpt.com"
  account_probe_enabled: true
  test_sku_code: "MOCK001"
  test_sku_allowed_account_ids: ["1001", "1002"]
  test_sku_daily_order_limit: 10
  mock_merchant_enabled: ${enabled}
  mock_merchant_base_url: "https://mock-merchant.example.test"
  mock_merchant_api_key: "${mock_key}"
  mock_merchant_contract_version: "mock-contract-v1"
database:
  driver: sqlite
  dsn: "./db/test.db"
YAML
}

# write_fixture <dir> <case> 生成 routes.json；case 决定注入的失败响应。
write_fixture() {
  local dir="$1" case="$2"
  python3 - "$dir/routes.json" "$case" <<'PY'
import json, sys

out_path, case = sys.argv[1], sys.argv[2]
safe_scenarios = [
    "success", "pending_then_success", "manual", "pending_then_failed",
    "pending_verification_then_success", "verification_needs_attention",
    "verification_unpaid_attention", "success_unpaid",
    "verification_unknown_state", "query_wrong_attribution",
    "query_wrong_order_no", "query_missing_in_batch",
    "query_duplicate_in_batch", "query_result_conflict",
    "create_session_expired", "create_business_rejected",
    "create_card_not_found", "create_card_used",
    "create_idempotency_conflict",
]
plans_real = [
    {"sku_id": 3, "sku_code": "PLUS", "plan_type": "plus",
     "price": "128.00", "currency": "CNY", "saleable": True},
    {"sku_id": 4, "sku_code": "PRO5", "plan_type": "pro5",
     "price": "658.00", "currency": "CNY", "saleable": True},
]
plans_mock = [
    {"sku_id": 99, "sku_code": "MOCK001", "plan_type": "mock001",
     "price": "0.01", "currency": "CNY", "saleable": True},
]
products = [{
    "id": 3, "slug": "gpt-recharge", "name": "GPT 充值",
    "skus": [
        {"id": 3, "sku_code": "PLUS", "price": "128.00"},
        {"id": 4, "sku_code": "PRO5", "price": "658.00"},
    ],
}]
channels = [{
    "id": 1, "name": "易支付支付宝", "is_active": True,
    "provider_type": "epay", "channel_type": "alipay",
    "min_amount": "0.01", "currency": "CNY",
    "config_json": {
        "notify_url": "https://shop.example.test/api/v1/payments/webhook/dujiaopay",
        "return_url": "https://shop.example.test/pay/return",
    },
}]
admin_env = "production"
admin_status = 200
admin_body = {
    "environment": admin_env,
    "default_scenario": "manual",
    "next_scenario": [],
    "allowed_scenarios": safe_scenarios,
}
plans_default_body = {"code": 0, "message": "success", "data": {"plans": plans_real}}
plans_mock_body = {"code": 0, "message": "success", "data": {"plans": plans_mock}}
products_body = {"code": 0, "message": "success", "data": {"products": products}}
detail_body = {"code": 0, "message": "success", "data": products[0]}
channels_body = {"code": 0, "message": "success", "data": {"channels": channels}}

if case == "public_leak":
    products[0]["skus"].append(
        {"id": 99, "sku_code": "MOCK001", "price": "0.01", "plan_type": "mock001"})
    products_body = {"code": 0, "data": {"products": products}}
    detail_body = {"code": 0, "data": products[0]}
elif case == "plan_real_tiers":
    plans_mock_body = {"code": 0, "data": {"plans": plans_real}}
elif case == "search_leak":
    leak = [dict(products[0])]
    leak[0]["name"] = "MOCK001 测试商品"
    leak[0]["skus"] = [{"id": 99, "sku_code": "MOCK001", "price": "0.01"}]
    products_body = {"code": 0, "data": {"products": leak}}
elif case == "min_amount_high":
    channels[0]["min_amount"] = "10.00"
    channels_body = {"code": 0, "data": {"channels": channels}}
elif case == "worker_local":
    admin_body["environment"] = "local"
elif case == "local_ok":
    admin_body["environment"] = "local"
    # 本地期望：管理面允许无 Access 凭据；其余夹具保持干净。
elif case == "dangerous_listed":
    admin_body["allowed_scenarios"] = safe_scenarios + ["create_rate_limited"]
elif case == "admin_401":
    admin_status = 401
    admin_body = {"code": 40101, "message": "missing", "data": None}
elif case == "admin_403":
    admin_status = 403
    admin_body = {"code": 40301, "message": "forbidden", "data": None}
elif case == "callback_loopback":
    channels[0]["config_json"]["notify_url"] = "http://127.0.0.1:8787/callback"
    channels_body = {"code": 0, "data": {"channels": channels}}
elif case == "search_error":
    # 搜索接口对每个常见参数都返回 HTTP 400 业务错误；不能被当成“搜索无结果”。
    pass
elif case == "search_business_leak":
    # HTTP 200 但业务错误信封中仍可能携带泄露的测试 SKU；泄露扫描不能被业务成功判断跳过。
    pass

routes = [
    {"method": "GET", "path": "/__health", "status": 200,
     "body": {"status": "ok"}},
    {"method": "GET", "path": "/__admin/api/config",
     "status": admin_status, "body": admin_body},
    {"method": "GET", "path": "/api/v1/gpt-recharge/plans",
     "query": {"plan": ["mock001"]}, "status": 200, "body": plans_mock_body},
    {"method": "GET", "path": "/api/v1/gpt-recharge/plans",
     "status": 200, "body": plans_default_body},
    {"method": "GET", "path": "/api/v1/products", "status": 200,
     "body": products_body},
    {"method": "GET", "path": "/api/v1/products/gpt-recharge",
     "status": 200, "body": detail_body},
    {"method": "GET", "path": "/api/v1/admin/payment-channels",
     "status": 200, "body": channels_body},
]
with open(out_path, "w", encoding="utf-8") as handle:
    json.dump({"routes": routes, "default": {"status": 404, "body": {"code": 40404}}},
              handle, ensure_ascii=False)
PY

if [[ "$case" == "search_error" || "$case" == "search_business_leak" ]]; then
  for param in keyword q search; do
    if [[ "$case" == "search_business_leak" ]]; then
      route_status=200
      route_body='{"code":40000,"message":"MOCK001 search failure detail"}'
    else
      route_status=400
      route_body='{"code":40000,"message":"invalid search query"}'
    fi
    python3 - "$dir/routes.json" "$param" "$route_status" "$route_body" <<'PY'
import json, sys
path, param, status, body = sys.argv[1], sys.argv[2], int(sys.argv[3]), sys.argv[4]
with open(path, encoding="utf-8") as handle:
    config = json.load(handle)
config["routes"].append({
    "method": "GET",
    "path": "/api/v1/products",
    "query": {param: ["MOCK001"]},
    "status": status,
    "body": json.loads(body),
})
with open(path, "w", encoding="utf-8") as handle:
    json.dump(config, handle, ensure_ascii=False)
PY
  done
fi
}

# start_stub <case> <dir> 会设置 PORT/SERVER_PID/REQUEST_LOG。
start_stub() {
  local case="$1" dir="$2"
  REQUEST_LOG="$dir/requests.jsonl"
  : >"$REQUEST_LOG"
  write_fixture "$dir" "$case"
  python3 "$STUB" "$dir/routes.json" "$REQUEST_LOG" >"$dir/stub.out" 2>&1 &
  SERVER_PID=$!
  for _ in $(seq 1 50); do
    if grep -q '^PORT=' "$dir/stub.out" 2>/dev/null; then break; fi
    if ! kill -0 "$SERVER_PID" 2>/dev/null; then
      echo "stub failed:" >&2; cat "$dir/stub.out" >&2; return 1
    fi
    sleep 0.1
  done
  PORT=$(sed -n 's/^PORT=//p' "$dir/stub.out" | head -1)
  if [[ -z "$PORT" ]]; then echo "no port" >&2; return 1; fi
  BASE="http://127.0.0.1:${PORT}"
}

stop_stub() {
  cleanup_server
}

# common_args <dir>：输出除 --config 外的通用参数（含 Access 凭据）。
common_args() {
  local dir="$1"
  cat <<ARGS
--shop-url ${BASE}
--merchant-worker-url ${BASE}
--worker-admin-url ${BASE}
--expected-worker-env production
--access-client-id test-client-id
--access-client-secret test-client-secret
--admin-url ${BASE}
--admin-token test-admin-bearer-token
ARGS
}

run_verify() {
  local cfg="$1"; shift
  local dir="$1"; shift
  set +e
  bash "$VERIFY_SCRIPT" --config "$cfg" "$@" >"$dir/verify.out" 2>"$dir/verify.err"
  local rc=$?
  set -e
  printf '%s' "$rc"
}

assert_fail() {
  local name="$1" rc="$2" outfile="$3"
  if [[ "$rc" -ne 0 ]]; then
    pass "$name (rc=$rc)"
  else
    fail "${name}：期望非零退出，实际成功；输出：$(tail -n 20 "$outfile")"
  fi
}

assert_pass() {
  local name="$1" rc="$2" outfile="$3"
  if [[ "$rc" -eq 0 ]]; then
    pass "$name (rc=0)"
  else
    fail "${name}：期望成功，rc=${rc}；stderr：$(tail -n 30 "$outfile")"
  fi
}

# 1. 配置文件缺失：快速失败（rc=2），不产生 HTTP 依赖。
missing_dir="$TMP_ROOT/missing"
mkdir -p "$missing_dir"
set +e
bash "$VERIFY_SCRIPT" --config "$missing_dir/nope.yml" >"$missing_dir/out" 2>"$missing_dir/err"
rc_missing=$?
set -e
if [[ $rc_missing -ne 0 ]] && grep -qiE 'cannot|not found|不存在|读取' "$missing_dir/err"; then
  pass "缺少配置文件明确失败 (rc=$rc_missing)"
else
  fail "缺少配置文件应明确报错：rc=$rc_missing err=$(cat "$missing_dir/err")"
fi

# 2. PyYAML 缺失：给出明确安装提示（通过临时遮蔽 python3 yaml 不可行时，
#    至少保证脚本存在 yaml 导入检查；本机已装 PyYAML，这里只校验提示文案逻辑）。
if grep -q "import yaml" "$VERIFY_SCRIPT" && grep -qi "pyyaml\|python3-yaml" "$VERIFY_SCRIPT"; then
  pass "YAML 依赖缺失有明确安装提示"
else
  fail "脚本缺少 PyYAML 导入/安装提示"
fi

# 3-10. 每个失败注入场景。
run_failure_case() {
  local case="$1" cfg_extra="${2:-}" needle="${3:-}"
  local dir="$TMP_ROOT/case-$case"
  mkdir -p "$dir"
  write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
  start_stub "$case" "$dir"
  local args_file="$dir/args"
  common_args "$dir" >"$args_file"
  # shellcheck disable=SC2086 # 参数来自受控夹具，需要按词拆分
  local rc
  rc=$(run_verify "$dir/config.yml" "$dir" $(cat "$args_file") $cfg_extra)
  stop_stub
  assert_fail "verify 拒绝场景：$case" "$rc" "$dir/verify.err"
  if grep -qE 'secret-real-key-xyz|secret-mock-key-abc' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
    fail "$case 输出泄露了密钥值"
  else
    pass "$case 未回显密钥"
  fi
  if [[ -n "$needle" ]]; then
    if grep -qiE "$needle" "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
      pass "$case 命中预期拒绝原因：$needle"
    else
      fail "$case 未命中预期拒绝原因（$needle）；stderr 末尾：$(tail -n 10 "$dir/verify.err" | tr '\n' '|')"
    fi
  fi
}

# 3. 真实/mock key 相同必须失败（独立 key 要求）。
dir="$TMP_ROOT/case-same-key"
mkdir -p "$dir"
write_config "$dir/config.yml" "shared-secret-key-123" "shared-secret-key-123"
start_stub normal "$dir"
common_args "$dir" >"$dir/args"
rc=$(run_verify "$dir/config.yml" "$dir" $(cat "$dir/args"))
stop_stub
assert_fail "verify 拒绝真实/mock 相同 key" "$rc" "$dir/verify.err"
if grep -q 'shared-secret-key-123' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  fail "相同 key 失败输出泄露了密钥"
else
  pass "相同 key 失败输出未泄露密钥"
fi
if grep -qiE '不得与真实商户|独立' "$dir/verify.err" 2>/dev/null; then
  pass "相同 key 命中独立密钥拒绝原因"
else
  fail "相同 key 未命中独立密钥拒绝原因：$(tail -n 8 "$dir/verify.err" | tr '\n' '|')"
fi

run_failure_case public_leak "" "公开商品列表.*MOCK001"
run_failure_case plan_real_tiers "" "混入真实档位"
run_failure_case search_leak "" "公开搜索"
run_failure_case min_amount_high "" "min_amount"
run_failure_case worker_local "" "ENVIRONMENT=local"
run_failure_case dangerous_listed "" "危险场景"
run_failure_case admin_401 "" "HTTP 401"
run_failure_case admin_403 "" "HTTP 403"

# 11. 生产 Worker 缺 Access 凭据：不得跳过。
dir="$TMP_ROOT/case-no-access"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
start_stub normal "$dir"
BASE_ARG="--shop-url ${BASE} --merchant-worker-url ${BASE} --worker-admin-url ${BASE} --expected-worker-env production --admin-url ${BASE} --admin-token tok"
rc=$(run_verify "$dir/config.yml" "$dir" $BASE_ARG)
stop_stub
assert_fail "生产环境缺少 Worker Access 凭据时失败而非跳过" "$rc" "$dir/verify.err"
if grep -qiE 'Access JWT|Service Token' "$dir/verify.err" 2>/dev/null; then
  pass "缺少 Access 凭据命中明确拒绝原因"
else
  fail "缺少 Access 凭据未命中拒绝原因：$(tail -n 8 "$dir/verify.err" | tr '\n' '|')"
fi

# 12. 正常夹具全部通过，且携带 Access/管理 token 请求头。
dir="$TMP_ROOT/case-ok"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
start_stub normal "$dir"
common_args "$dir" >"$dir/args"
rc=$(run_verify "$dir/config.yml" "$dir" $(cat "$dir/args"))
if [[ $rc -eq 0 ]]; then
  pass "正常生产夹具 verify 通过 (rc=0)"
else
  fail "正常夹具应通过：rc=${rc}；stdout=$(tail -n 40 "$dir/verify.out") stderr=$(tail -n 40 "$dir/verify.err")"
fi

# 关键断言：默认目录无 MOCK001、plan=mock001 仅测试档、支付 0.01、
# Worker production、危险场景不在允许列表、管理面鉴权头确实发出。
for needle in \
  "MOCK001" \
  "mock001" \
  "allowed_scenarios" \
  "min_amount" \
  "Access"; do
  if grep -qi "$needle" "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
    pass "正常输出覆盖检查项：$needle"
  else
    fail "正常输出缺少检查项：$needle"
  fi
done
if grep -q '"CF-Access-Client-Id"' "$dir/requests.jsonl" 2>/dev/null || \
   grep -qi 'cf-access-client-id' "$dir/requests.jsonl"; then
  pass "Worker 管理请求携带 CF-Access-Client-Id"
else
  fail "未发现 CF-Access-Client-Id 请求头"
fi
if grep -qi 'authorization' "$dir/requests.jsonl"; then
  pass "店铺管理请求携带 Authorization"
else
  fail "未发现店铺 Authorization 请求头"
fi
if grep -qiE 'WAF|Service Token|Access' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  pass "输出包含人工 WAF/Access/Service Token 核验清单"
else
  fail "缺少人工 Cloudflare 核验步骤"
fi
if grep -qE 'secret-real-key-xyz|secret-mock-key-abc|test-admin-bearer-token' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  fail "正常输出泄露密钥/token"
else
  pass "正常输出未泄露密钥/token"
fi
stop_stub

# 13. 显式 local 期望时，loopback 无 Access 凭据也可做本地探测；
#    但生产凭据缺失的硬失败只在 production 期望下触发（由用例 11 覆盖）。
dir="$TMP_ROOT/case-local"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
# 本地配置把 mock URL 改为 loopback，避免“生产 URL 必须 HTTPS”误判。
sed -i.bak -e 's#https://mock-merchant.example.test#http://127.0.0.1:8787#' "$dir/config.yml" && rm -f "$dir/config.yml.bak"
start_stub local_ok "$dir"
BASE_ARG="--shop-url ${BASE} --merchant-worker-url ${BASE} --worker-admin-url ${BASE} --expected-worker-env local --admin-url ${BASE} --admin-token tok"
rc=$(run_verify "$dir/config.yml" "$dir" $BASE_ARG)
stop_stub
assert_pass "local 期望下允许无 Access 凭据的回环探测" "$rc" "$dir/verify.err"

# 14. 商户业务地址带 /api/v1 前缀时，健康检查与管理面仍应访问源站根路径；
#     未显式提供 --worker-admin-url 时，管理面由商户地址剥前缀派生。
dir="$TMP_ROOT/case-api-prefix"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
start_stub normal "$dir"
PREFIX_ARG="--shop-url ${BASE} \
  --merchant-worker-url ${BASE}/api/v1 \
  --expected-worker-env production \
  --access-client-id test-client-id \
  --access-client-secret test-client-secret \
  --admin-url ${BASE} --admin-token test-admin-bearer-token"
rc=$(run_verify "$dir/config.yml" "$dir" $PREFIX_ARG)
stop_stub
assert_pass "带 /api/v1 前缀的 Worker 地址不影响根路径健康/管理面检查" "$rc" "$dir/verify.err"
if grep -q '"/__health"' "$dir/requests.jsonl" 2>/dev/null; then
  pass "健康检查命中根路径 /__health（而非 /api/v1/__health）"
else
  fail "未记录根路径 /__health；请求日志：$(cat "$dir/requests.jsonl" 2>/dev/null | tail -n 5)"
fi
if grep -q '"/__admin/api/config"' "$dir/requests.jsonl" 2>/dev/null; then
  pass "管理配置命中根路径 /__admin/api/config"
else
  fail "未记录根路径 /__admin/api/config"
fi
if grep -q '/api/v1/__health' "$dir/requests.jsonl" 2>/dev/null; then
  fail "错误地在商户前缀下请求健康检查 /api/v1/__health"
else
  pass "未出现错误的 /api/v1/__health 拼接"
fi

# 15. 通道关闭且未提供 Worker 地址时，不应因“无法解析 Worker”而中断；
#     停用后的公开面/支付渠道回归仍要执行。
dir="$TMP_ROOT/disabled-no-worker"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc" false
sed -i.bak \
  -e 's#mock_merchant_base_url: "https://mock-merchant.example.test"#mock_merchant_base_url: ""#' \
  "$dir/config.yml" && rm -f "$dir/config.yml.bak"
start_stub normal "$dir"
DISABLED_ARG="--shop-url ${BASE} --admin-url ${BASE} --admin-token test-admin-bearer-token"
rc=$(run_verify "$dir/config.yml" "$dir" $DISABLED_ARG)
stop_stub
assert_pass "关闭且无 Worker 地址时公开面检查仍完成 (rc=0)" "$rc" "$dir/verify.err"
if grep -qi '跳过 Worker 远程核验' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  pass "明确跳过 Worker 远程核验"
else
  fail "未提示跳过 Worker：$(tail -n 15 "$dir/verify.out" "$dir/verify.err" 2>/dev/null | tr '\n' '|')"
fi
if grep -q '"/api/v1/products"' "$dir/requests.jsonl" 2>/dev/null; then
  pass "停用回归仍请求公开商品接口"
else
  fail "停用后未执行公开商品检查"
fi

# 16. Mock 关闭时，仍必须校验“已提供”的真实商户地址：不能指向 Mock host。
dir="$TMP_ROOT/disabled-real-mock-host"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc" false
sed -i.bak \
  -e 's#https://merchant.example.test/api/v1#https://mock-merchant.example.test/api/v1#' \
  "$dir/config.yml" && rm -f "$dir/config.yml.bak"
start_stub normal "$dir"
DISABLED_REAL_ARG="--shop-url ${BASE} --merchant-worker-url ${BASE} \
  --expected-worker-env production --access-client-id cid \
  --access-client-secret sec --admin-url ${BASE} --admin-token tok"
rc=$(run_verify "$dir/config.yml" "$dir" $DISABLED_REAL_ARG)
stop_stub
assert_fail "Mock 关闭但真实商户地址指向 Mock host 时仍失败" "$rc" "$dir/verify.err"
if grep -qiE '同一 host|mock.*host|host.*mock' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  pass "命中真实/Mock 同 host 拒绝原因"
else
  fail "未命中真实商户 host 校验：$(tail -n 12 "$dir/verify.err" | tr '\n' '|')"
fi

# 17. 后台 URL 带配置中的 SPA 路径（默认 /dj-admin-test）时，应剥离后拼 API。
dir="$TMP_ROOT/admin-spa-path"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
start_stub normal "$dir"
common_args "$dir" >"$dir/args"
rc=$(run_verify "$dir/config.yml" "$dir" $(cat "$dir/args") \
  --admin-url "${BASE}/dj-admin-test")
stop_stub
assert_pass "带 /dj-admin-test SPA 前缀的后台地址可正确访问支付 API" "$rc" "$dir/verify.err"
if grep -q '"/api/v1/admin/payment-channels"' "$dir/requests.jsonl" 2>/dev/null; then
  pass "支付渠道请求使用剥离 SPA 路径后的 /api/v1/admin 路径"
else
  fail "未命中支付 API：$(grep -o '"path": "[^"]*payment[^"]*"' "$dir/requests.jsonl" 2>/dev/null | tail -3)"
fi
if grep -q '/dj-admin-test/api/v1' "$dir/requests.jsonl" 2>/dev/null; then
  fail "错误保留了 SPA 前缀拼接 API"
else
  pass "未出现 /dj-admin-test/api/v1 错误拼接"
fi

# 18. 自定义 web.admin_path 同样生效；末尾斜杠可接受。
dir="$TMP_ROOT/admin-custom-path"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
sed -i.bak -e 's#/dj-admin-test#/custom-admin#' "$dir/config.yml" && rm -f "$dir/config.yml.bak"
start_stub normal "$dir"
common_args "$dir" >"$dir/args"
rc=$(run_verify "$dir/config.yml" "$dir" $(cat "$dir/args") \
  --admin-url "${BASE}/custom-admin/")
stop_stub
assert_pass "自定义后台 SPA 路径可正确剥离" "$rc" "$dir/verify.err"
if grep -q '"/api/v1/admin/payment-channels"' "$dir/requests.jsonl" 2>/dev/null; then
  pass "自定义 admin_path 剥离成功"
else
  fail "自定义路径未正确剥离"
fi

# 19. 搜索接口返回 400/404 JSON 错误体时，不能报告“搜索无泄露”的已验证通过。
dir="$TMP_ROOT/search-error"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
start_stub search_error "$dir"
common_args "$dir" >"$dir/args"
rc=$(run_verify "$dir/config.yml" "$dir" $(cat "$dir/args"))
stop_stub
if grep -q 'PASS: 公开搜索未返回' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  fail "搜索全部为业务错误时不应输出已验证无泄露的 PASS"
else
  pass "搜索错误未被误报为验证通过"
fi
if grep -qiE '未能自动验证公开搜索|人工搜索' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  pass "搜索不可用时给出人工核验警告"
else
  fail "缺少搜索不可用警告"
fi

# 20. URL userinfo 不得进入脚本输出；origin 只保留 scheme/host/port。
dir="$TMP_ROOT/url-userinfo"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
set +e
bash "$VERIFY_SCRIPT" --config "$dir/config.yml" \
  --merchant-worker-url 'http://user:userinfo-secret-token@127.0.0.1:9999' \
  --expected-worker-env local >"$dir/out" 2>"$dir/err"
rc_userinfo=$?
set -e
if [[ $rc_userinfo -eq 2 ]]; then pass "含 userinfo 的 Worker URL 以参数错误退出 (rc=2)"; else fail "应拒绝 userinfo URL，实际 rc=$rc_userinfo"; fi
if grep -q 'userinfo-secret-token' "$dir/out" "$dir/err" 2>/dev/null; then
  fail "脚本输出泄露 URL 密码"
else
  pass "输出未包含 URL 密码"
fi

# 21. 显式期望生产环境但无法解析 Worker 地址时，按 runbook 返回退出码 3；
#     非法 URL/userinfo 仍为参数错误 2（已由用例 20 覆盖）。
dir="$TMP_ROOT/explicit-missing-worker"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc" false
sed -i.bak -E \
  -e 's#^( *mock_merchant_base_url:).*#\1 ""#' \
  "$dir/config.yml" && rm -f "$dir/config.yml.bak"
rc_missing_worker=$(run_verify "$dir/config.yml" "$dir" --expected-worker-env production)
if [[ $rc_missing_worker -eq 3 ]]; then
  pass "显式生产 Worker 目标缺失时退出码为 3"
else
  fail "显式生产 Worker 目标缺失应退出 3，实际 ${rc_missing_worker}"
fi
if grep -q '无法确定 Worker 地址' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  pass "输出 Worker 地址缺失原因"
else
  fail "缺少 Worker 地址缺失原因"
fi

# 22. HTTP 200 但业务错误信封中包含 MOCK001 时，泄露扫描仍必须失败。
dir="$TMP_ROOT/search-business-leak"
mkdir -p "$dir"
write_config "$dir/config.yml" "secret-real-key-xyz" "secret-mock-key-abc"
start_stub search_business_leak "$dir"
common_args "$dir" >"$dir/args"
rc_search_biz_leak=$(run_verify "$dir/config.yml" "$dir" $(cat "$dir/args"))
stop_stub
assert_fail "HTTP 200 业务错误体中的 MOCK001 仍被判定为搜索泄露" "$rc_search_biz_leak" "$dir/verify.err"
if grep -q '公开搜索.*返回了测试 SKU' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  pass "业务错误信封中的泄露命中搜索失败规则"
else
  fail "未命中业务错误信封内的 MOCK001 泄露"
fi
if grep -q 'PASS: 公开搜索未返回' "$dir/verify.out" "$dir/verify.err" 2>/dev/null; then
  fail "业务错误响应不应输出搜索无泄露 PASS"
else
  pass "业务错误响应未被误报为搜索验证通过"
fi

echo
echo "verify shell tests: $passed passed, $failed failed"
if [[ $failed -ne 0 ]]; then exit 1; fi

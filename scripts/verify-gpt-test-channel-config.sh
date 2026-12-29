#!/usr/bin/env bash
# verify-gpt-test-channel-config.sh
# 上线前只读核验“内部测试通道（MOCK001 + 模拟商户）”配置与公开面隔离。
#
# 设计依据：docs/128site-merchant-mock-design.md §9.1/§9.3/§9.4、
# docs/ops/gpt-recharge-test-channel-runbook.md。
#
# 原则：
# - 只读核验，不创建订单、不改动配置、不调用任何写接口（Worker reset 除外，
#   但本脚本根本不调用 reset）。
# - 不打印任何密钥/token/API Key；URL 仅在需要排障时输出 host。
# - 生产 Worker 管理面缺少 Access 凭据时直接失败，不做“跳过”。
# - Cloudflare WAF/Access/Service Token 的真实边缘策略无法从应用内自动判定，
#   脚本只打印明确的人工核验命令与预期；不会假装已自动通过。
#
# 用法见 --help 与 runbook。退出码：0 全部自动检查通过；1 有失败项；
# 2 参数/配置/YAML 依赖错误；3 网络或 HTTP 非预期错误。
set -Eeuo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "${SCRIPT_DIR}/.." && pwd)
SCENARIOS_TS="${REPO_ROOT}/tools/merchant-mock/src/scenarios.ts"

CONFIG_PATH="config.yml"
SHOP_URL=""
MERCHANT_WORKER_URL=""
WORKER_ADMIN_URL=""
EXPECTED_WORKER_ENV="auto"
WORKER_ENV_EXPLICIT=0
ADMIN_URL=""
ADMIN_TOKEN=""
ACCESS_CLIENT_ID=""
ACCESS_CLIENT_SECRET=""
ACCESS_JWT=""
SCENARIOS_FILE=""

failures=0
warnings=0
manual_steps=0

log()  { printf '%s\n' "$*"; }
pass() { printf 'PASS: %s\n' "$*"; }
warn() { printf 'WARN: %s\n' "$*" >&2; warnings=$((warnings + 1)); }
fail() { printf 'FAIL: %s\n' "$*" >&2; failures=$((failures + 1)); }
info() { printf 'INFO: %s\n' "$*"; }

usage() {
  sed -n '2,40p' "$0"
  cat <<'USAGE'
参数：
  --config <path>                 应用 YAML 配置（默认 config.yml）
  --shop-url <url>                店铺站点 origin（如 https://128plus.com）
  --merchant-worker-url <url>     实际探测的 Mock Worker origin（默认取配置 mock_merchant_base_url）
  --worker-admin-url <url>        Worker 管理面 origin（默认与 worker URL 同源）
  --expected-worker-env <auto|production|local>
                                  期望的 Worker ENVIRONMENT；auto 按 URL 是否回环推断
  --access-client-id <id>         Cloudflare Access Service Token Client ID
  --access-client-secret <sec>    Cloudflare Access Service Token Client Secret
  --access-jwt <jwt>              或直接提供 Access JWT（Cf-Access-Jwt-Assertion）
  --admin-url <url>               店铺后台 origin（可选；提供后校验支付渠道）
  --admin-token <token>           店铺后台 Bearer token（与 --admin-url 配套）
  --scenarios-file <path>         危险场景清单源（默认解析 tools/.../scenarios.ts）
  -h, --help                      显示本帮助
USAGE
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --config) CONFIG_PATH="${2:-}"; shift 2 ;;
      --shop-url) SHOP_URL="${2:-}"; shift 2 ;;
      --merchant-worker-url) MERCHANT_WORKER_URL="${2:-}"; shift 2 ;;
      --worker-admin-url) WORKER_ADMIN_URL="${2:-}"; shift 2 ;;
      --expected-worker-env) EXPECTED_WORKER_ENV="${2:-auto}"; WORKER_ENV_EXPLICIT=1; shift 2 ;;
      --access-client-id) ACCESS_CLIENT_ID="${2:-}"; shift 2 ;;
      --access-client-secret) ACCESS_CLIENT_SECRET="${2:-}"; shift 2 ;;
      --access-jwt) ACCESS_JWT="${2:-}"; shift 2 ;;
      --admin-url) ADMIN_URL="${2:-}"; shift 2 ;;
      --admin-token) ADMIN_TOKEN="${2:-}"; shift 2 ;;
      --scenarios-file) SCENARIOS_FILE="${2:-}"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) echo "未知参数：$1" >&2; usage >&2; exit 2 ;;
    esac
  done
}

# 依赖检查：python3 + PyYAML（CI installer 安装 python3-yaml）。
check_python_deps() {
  if ! command -v python3 >/dev/null 2>&1; then
    echo "FAIL: 未找到 python3；请先安装 Python 3。" >&2
    exit 2
  fi
  if ! python3 -c 'import yaml' >/dev/null 2>&1; then
    cat >&2 <<'EOF'
FAIL: 缺少 PyYAML（python3 -c "import yaml" 失败）。
  Debian/Ubuntu: sudo apt-get install -y python3-yaml
  或临时用户安装: python3 -m pip install --user pyyaml
EOF
    exit 2
  fi
}

# 从 YAML 抽取 gpt_recharge 段为 shell 变量（经 shlex.quote 安全转义）。
# 列表/布尔/数字统一转成字符串；密钥只进入变量，绝不 echo。
load_config() {
  local yaml="$1"
  if [[ ! -f "$yaml" ]]; then
    echo "FAIL: 配置文件不存在或不可读：$yaml" >&2
    exit 2
  fi
  local dump
  if ! dump=$(python3 - "$yaml" <<'PY'
import sys, shlex
import yaml

path = sys.argv[1]
with open(path, "r", encoding="utf-8") as handle:
    cfg = yaml.safe_load(handle) or {}

gpt = (cfg.get("gpt_recharge") or {})
db = (cfg.get("database") or {})
web = (cfg.get("web") or {})

def scalar(value):
    if value is None:
        return ""
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (list, tuple)):
        return ",".join(str(x) for x in value)
    return str(value)

fields = {
    "GPT_ENABLED": gpt.get("enabled"),
    "GPT_PRODUCT_ID": gpt.get("product_id"),
    "REAL_BASE_URL": gpt.get("merchant_base_url"),
    "REAL_API_KEY": gpt.get("merchant_api_key"),
    "REAL_CONTRACT_VERSION": gpt.get("merchant_contract_version"),
    "PROBE_BASE_URL": gpt.get("account_probe_base_url"),
    "TEST_SKU_CODE": gpt.get("test_sku_code"),
    "TEST_ACCOUNT_IDS": gpt.get("test_sku_allowed_account_ids"),
    "TEST_DAILY_LIMIT": gpt.get("test_sku_daily_order_limit"),
    "MOCK_ENABLED": gpt.get("mock_merchant_enabled"),
    "MOCK_BASE_URL": gpt.get("mock_merchant_base_url"),
    "MOCK_API_KEY": gpt.get("mock_merchant_api_key"),
    "MOCK_CONTRACT_VERSION": gpt.get("mock_merchant_contract_version"),
    "WEB_ADMIN_PATH": web.get("admin_path"),
    "DB_DRIVER": db.get("driver"),
    "DB_DSN": db.get("dsn"),
}
for key, value in fields.items():
    print(f"{key}={shlex.quote(scalar(value))}")
PY
  ); then
    echo "FAIL: 无法解析 YAML 配置（请检查语法）：$yaml" >&2
    exit 2
  fi
  eval "$dump"
}

host_of() {
  python3 - "$1" <<'PY'
import sys
from urllib.parse import urlparse
try:
    print(urlparse(sys.argv[1]).hostname or "")
except Exception:
    print("")
PY
}

is_loopback_url() {
  local host
  host=$(host_of "$1")
  [[ "$host" == "127.0.0.1" || "$host" == "localhost" || "$host" == "::1" ]]
}

# origin_of 仅保留 scheme://host[:port]，剥离 path/query/fragment。
# Worker 的 /__health 与 /__admin/* 位于源站根路径，而商户业务前缀 /api/v1
# （mock_merchant_base_url）不能直接拼到管理面 URL 上。
origin_of() {
  python3 - "$1" <<'PY'
import sys
from urllib.parse import urlparse
try:
    u = urlparse(sys.argv[1])
    if u.scheme not in ("http", "https") or not u.hostname:
        raise ValueError("invalid origin")
    if u.username is not None or u.password is not None:
        raise ValueError("userinfo is forbidden")
    port = u.port
    if port and not (1 <= port <= 65535):
        raise ValueError("invalid port")
except Exception:
    sys.exit(2)

host = u.hostname
print(f"{u.scheme}://{host}" + (f":{port}" if port else ""))
PY
}

# 校验完整业务 URL（允许路径/查询），但拒绝 userinfo 与非法 scheme/host。
validate_http_url() {
  python3 - "$1" <<'PY'
import sys
from urllib.parse import urlparse
try:
    u = urlparse(sys.argv[1])
    if u.scheme not in ("http", "https") or not u.hostname:
        raise ValueError("invalid url")
    if u.username is not None or u.password is not None:
        raise ValueError("userinfo is forbidden")
    if u.port and not (1 <= u.port <= 65535):
        raise ValueError("invalid port")
except Exception:
    sys.exit(2)
PY
}

# 后台 SPA 可能挂载在 /dj-admin 等路径；支付渠道 API 位于同源 /api/v1/admin。
# 仅剥离精确匹配的已配置 SPA 路径（含尾斜杠），不猜测其他反向代理前缀。
admin_api_base() {
  local url="$1" admin_path="$2"
  python3 - "$url" "$admin_path" <<'PY'
import sys
from urllib.parse import urlparse

url, admin_path = sys.argv[1], sys.argv[2]
try:
    u = urlparse(url)
    if u.scheme not in ("http", "https") or not u.hostname:
        raise ValueError("invalid url")
    if u.username is not None or u.password is not None:
        raise ValueError("userinfo is forbidden")
    if u.port and not (1 <= u.port <= 65535):
        raise ValueError("invalid port")
except Exception:
    sys.exit(2)

if not admin_path or not admin_path.startswith("/"):
    admin_path = "/dj-admin"
admin_path = admin_path.rstrip("/") or "/"
path = (u.path or "/").rstrip("/") or "/"
if path == admin_path:
    path = ""

host = u.hostname
origin = f"{u.scheme}://{host}" + (f":{u.port}" if u.port else "")
print(origin + path)
PY
}

# path_of 返回 URL path（缺省为 "/"），用于判断商户 API 前缀。
path_of() {
  python3 - "$1" <<'PY'
import sys
from urllib.parse import urlparse
try:
    print(urlparse(sys.argv[1]).path or "/")
except Exception:
    print("/")
PY
}

# http_request <method> <url> [curl args...]
# 设置全局 HTTP_CODE / HTTP_BODY；网络错误码为 000 且不触发 set -e。
http_request() {
  local method="$1" url="$2"; shift 2
  local tmp
  tmp=$(mktemp)
  HTTP_CODE="000"
  set +e
  curl -sS --max-time 20 -X "$method" "$url" "$@" \
    -o "$tmp" -w '%{http_code}' >"${tmp}.code" 2>/dev/null
  local curl_rc=$?
  set -e
  HTTP_CODE=$(cat "${tmp}.code" 2>/dev/null || echo "000")
  HTTP_BODY=$(cat "$tmp" 2>/dev/null || true)
  rm -f "$tmp" "${tmp}.code"
  if [[ $curl_rc -ne 0 ]]; then
    return 1
  fi
  return 0
}

json_field() {
  # json_field <json> <python 表达式中使用的对象名> <字段路径...>
  # 仅用于非敏感的结构字段；密钥不经过本函数输出。
  python3 - "$1" "$2" "${@:3}" <<'PY'
import json, sys
try:
    data = json.loads(sys.argv[1])
except Exception:
    print("")
    sys.exit(0)
obj = data
for key in sys.argv[3:]:
    if isinstance(obj, dict):
        obj = obj.get(key)
    elif isinstance(obj, list) and key.isdigit():
        idx = int(key)
        obj = obj[idx] if idx < len(obj) else None
    else:
        obj = None
        break
if obj is None:
    print("")
elif isinstance(obj, (dict, list)):
    print(json.dumps(obj, ensure_ascii=False, separators=(",", ":")))
else:
    print(str(obj))
PY
}

decimal_le() {
  # decimal_le <value> <limit>：用 Decimal 比较，避免浮点误差。
  python3 - "$1" "$2" <<'PY'
import sys
from decimal import Decimal, InvalidOperation
try:
    a = Decimal(sys.argv[1]); b = Decimal(sys.argv[2])
except (InvalidOperation, IndexError):
    sys.exit(2)
sys.exit(0 if a <= b else 1)
PY
}

# HTTP 200 不代表业务成功：非空错误信封（code!=0 或 error 非空且无 data）
# 不能作为“搜索无 MOCK001”的验证证据。
response_is_business_success() {
  python3 - "$1" <<'PY'
import json, sys
try:
    data = json.loads(sys.argv[1])
except Exception:
    # 搜索接口的成功响应应为 JSON 信封或 JSON 数组；HTML/纯文本/空体通常是
    # 网关错误，不能作为“未返回 MOCK001”的验证证据。
    sys.exit(1)
if isinstance(data, dict):
    code = data.get("code")
    if code is not None:
        try:
            numeric_code = int(code)
        except (TypeError, ValueError):
            numeric_code = None
        if numeric_code not in (0, 200) and str(code) not in ("0", "200", "success"):
            sys.exit(1)
    error = data.get("error")
    if error and "data" not in data:
        sys.exit(1)
sys.exit(0)
PY
}

# 从 Worker 源码解析生产危险场景 ID；解析失败时使用内置清单（与 scenarios.ts 同步）。
danger_scenarios() {
  local source="$1"
  if [[ -n "$source" && -f "$source" ]]; then
    python3 - "$source" <<'PY'
import re, sys
text = open(sys.argv[1], encoding="utf-8").read()
m = re.search(r"const DANGEROUS_IDS\s*=\s*\[(.*?)\]", text, re.S)
if not m:
    sys.exit(1)
ids = re.findall(r'"([a-z0-9_]+)"', m.group(1))
print("\n".join(ids))
PY
    return $?
  fi
  cat <<'IDS'
create_rate_limited
create_server_error
create_maintenance
create_card_unavailable
create_protocol_invalid
create_timeout_before_commit
create_timeout_after_commit
create_merchant_disabled
query_rate_limited
query_server_error
query_bad_json
query_timeout
IDS
}

auth_curl_args() {
  # 输出 curl 鉴权头参数（调用方按词拆分）；绝不打印值。
  if [[ -n "$ACCESS_JWT" ]]; then
    printf '%s\n' "-H" "Cf-Access-Jwt-Assertion: ${ACCESS_JWT}"
  elif [[ -n "$ACCESS_CLIENT_ID" && -n "$ACCESS_CLIENT_SECRET" ]]; then
    printf '%s\n' "-H" "CF-Access-Client-Id: ${ACCESS_CLIENT_ID}"
    printf '%s\n' "-H" "CF-Access-Client-Secret: ${ACCESS_CLIENT_SECRET}"
  fi
}

require_worker_credentials_if_production() {
  local expected="$1"
  if [[ "$expected" == "production" ]]; then
    if [[ -z "$ACCESS_JWT" && \
          ( -z "$ACCESS_CLIENT_ID" || -z "$ACCESS_CLIENT_SECRET" ) ]]; then
      fail "生产 Worker 管理面校验必须提供 Access JWT 或 Service Token（Client ID/Secret）；" \
           "缺少凭据时不得跳过（见 runbook 的 Access/Service Token 步骤）"
      return 1
    fi
  fi
  return 0
}

# ---------------------------------------------------------------------------
# 阶段 A：配置静态校验。
# 真实商户字段在“已提供”时始终校验；MOCK001 测试通道专属要求仅在启用时执行。
# ---------------------------------------------------------------------------
validate_real_merchant() {
  local require_present="$1"
  local ok=1

  if [[ -n "$REAL_BASE_URL" ]]; then
    if ! validate_http_url "$REAL_BASE_URL"; then
      fail "真实 merchant_base_url 非法，或 URL 中包含用户名/密码（禁止把密钥放在 URL userinfo 中）"
      ok=0
    elif ! [[ "$REAL_BASE_URL" =~ ^https:// ]]; then
      fail "真实 merchant_base_url 必须为 HTTPS"
      ok=0
    elif is_loopback_url "$REAL_BASE_URL"; then
      fail "真实 merchant_base_url 不能指向回环地址"
      ok=0
    else
      pass "真实 merchant_base_url 格式合法且非回环（不输出 URL 凭据）"
    fi
  elif [[ "$require_present" == "1" ]]; then
    fail "merchant_base_url 为空"
    ok=0
  else
    info "未配置 merchant_base_url：跳过真实商户地址必填校验（仅校验已提供字段）"
  fi

  if [[ -n "$REAL_API_KEY" ]]; then
    pass "真实商户 API Key 已配置（值不打印）"
  elif [[ "$require_present" == "1" ]]; then
    fail "merchant_api_key 为空"
    ok=0
  else
    info "未配置 merchant_api_key：跳过真实密钥必填校验（仅校验已提供字段）"
  fi

  if [[ -n "$PROBE_BASE_URL" ]]; then
    if ! validate_http_url "$PROBE_BASE_URL"; then
      fail "account_probe_base_url 非法，或 URL 中包含用户名/密码"
      ok=0
    elif ! [[ "$PROBE_BASE_URL" =~ ^https:// ]]; then
      fail "account_probe_base_url 必须为 HTTPS"
      ok=0
    elif is_loopback_url "$PROBE_BASE_URL"; then
      fail "account_probe_base_url 不能指向回环地址"
      ok=0
    else
      pass "account_probe_base_url 格式合法且非回环"
    fi
  else
    warn "account_probe_base_url 未配置（将使用默认 https://chatgpt.com）"
  fi

  # 真实/探测地址不得与 Mock 同 host（防止误把生产流量打到测试 Worker）。
  if [[ -n "$REAL_BASE_URL" && -n "$MOCK_BASE_URL" ]]; then
    local real_host mock_host
    real_host=$(host_of "$REAL_BASE_URL")
    mock_host=$(host_of "$MOCK_BASE_URL")
    if [[ -n "$real_host" && "$real_host" == "$mock_host" ]]; then
      fail "真实 merchant_base_url 与 mock_merchant_base_url 指向同一 host（${real_host}）"
      ok=0
    fi
  fi
  if [[ -n "$PROBE_BASE_URL" && -n "$MOCK_BASE_URL" ]]; then
    local probe_host mock_host
    probe_host=$(host_of "$PROBE_BASE_URL")
    mock_host=$(host_of "$MOCK_BASE_URL")
    if [[ -n "$probe_host" && "$probe_host" == "$mock_host" ]]; then
      fail "account_probe_base_url 与 Mock 地址同 host"
      ok=0
    fi
  fi

  return $(( ok == 1 ? 0 : 1 ))
}

validate_config() {
  info "校验 gpt_recharge 配置（mock_merchant_enabled=${MOCK_ENABLED:-false}）"

  local ok=1
  local require_real=0
  if [[ "${MOCK_ENABLED}" == "true" ]]; then
    require_real=1
  fi

  validate_real_merchant "$require_real" || ok=0

  if [[ "${MOCK_ENABLED}" != "true" ]]; then
    warn "模拟商户通道未启用：跳过 MOCK001 测试 SKU/白名单/限额/Mock 密钥等启用态强校验；" \
         "已提供的真实商户、探测地址与 host 隔离字段仍会校验。"
    return $(( ok == 1 ? 0 : 1 ))
  fi

  # 固定测试 SKU（Task 6  ruling：改编码会使测试通道不可用）。
  if [[ "$TEST_SKU_CODE" != "MOCK001" ]]; then
    fail "test_sku_code 必须固定为 MOCK001，当前为 ${TEST_SKU_CODE:-<空>}"
    ok=0
  else
    pass "test_sku_code=MOCK001"
  fi

  if [[ -z "$TEST_ACCOUNT_IDS" ]]; then
    fail "test_sku_allowed_account_ids 为空：通道应保持关闭（生产验收需填专用 Free 测试账号）"
    ok=0
  else
    pass "测试账号白名单已配置（$(printf '%s' "$TEST_ACCOUNT_IDS" | tr ',' '\n' | grep -c '[^ ]') 个）"
  fi

  if ! [[ "$TEST_DAILY_LIMIT" =~ ^-?[0-9]+$ ]] || (( TEST_DAILY_LIMIT <= 0 )); then
    fail "test_sku_daily_order_limit 必须为正整数；0/负数按 fail-closed 拒绝全部测试单"
    ok=0
  else
    pass "测试单日限额=${TEST_DAILY_LIMIT}"
  fi

  # Mock 地址：生产形态必须 HTTPS 且非回环；本地回环仅允许在 local 期望下使用。
  if [[ -z "$MOCK_BASE_URL" ]]; then
    fail "mock_merchant_base_url 为空"
    ok=0
  elif ! validate_http_url "$MOCK_BASE_URL"; then
    fail "mock_merchant_base_url 非法，或 URL 中包含用户名/密码"
    ok=0
  elif is_loopback_url "$MOCK_BASE_URL"; then
    if [[ "$EXPECTED_WORKER_ENV" == "production" ]]; then
      fail "生产 Worker 的 mock_merchant_base_url 不能是回环地址"
      ok=0
    elif [[ ! "$MOCK_BASE_URL" =~ ^http://127\.0\.0\.1:|^http://localhost: ]]; then
      fail "回环 Mock 地址必须是 http://127.0.0.1:<port> 或 http://localhost:<port>"
      ok=0
    fi
  elif [[ ! "$MOCK_BASE_URL" =~ ^https:// ]]; then
    fail "非回环 mock_merchant_base_url 必须为 HTTPS"
    ok=0
  else
    pass "mock_merchant_base_url 格式合法（主机名不打印凭据）"
  fi

  if [[ -z "$MOCK_API_KEY" ]]; then
    fail "mock_merchant_api_key 为空"
    ok=0
  else
    if [[ "$MOCK_API_KEY" == "$REAL_API_KEY" ]]; then
      fail "mock_merchant_api_key 不得与真实商户 merchant_api_key 相同（必须独立轮换/独立密钥）"
      ok=0
    else
      pass "Mock 与真实商户 API Key 相互独立（值不打印）"
    fi
    if [[ "$EXPECTED_WORKER_ENV" == "production" && \
          "$MOCK_API_KEY" == local-test-only-* ]]; then
      fail "生产配置不得使用 local-test-only-* 占位密钥"
      ok=0
    fi
  fi

  if [[ -z "$MOCK_CONTRACT_VERSION" ]]; then
    fail "mock_merchant_contract_version 为空：模拟客户端授权能力不就绪（Task 6 fail-closed）"
    ok=0
  else
    pass "Mock 契约版本已声明"
  fi

  return $(( ok == 1 ? 0 : 1 ))
}

# 推断 Worker 期望环境与实际探测地址。
resolve_worker_target() {
  if [[ -z "$MERCHANT_WORKER_URL" ]]; then
    MERCHANT_WORKER_URL="$MOCK_BASE_URL"
  fi
  # 仅提供管理面 URL 时，健康检查与业务面共用同一源站。
  if [[ -z "$MERCHANT_WORKER_URL" && -n "$WORKER_ADMIN_URL" ]]; then
    MERCHANT_WORKER_URL="$WORKER_ADMIN_URL"
  fi
  # 管理面/健康检查在源站根路径：无论传入的是裸源还是带 /api/v1 的商户地址，
  # 都先剥离路径，避免拼出 /api/v1/__health 这类 404。
  local worker_origin
  if [[ -n "$MERCHANT_WORKER_URL" ]]; then
    if ! worker_origin=$(origin_of "$MERCHANT_WORKER_URL" 2>/dev/null); then
      echo "FAIL: --merchant-worker-url 非法，或 URL 中包含用户名/密码；请只提供 scheme://host[:port]（可含 /api/v1 业务前缀）" >&2
      return 2
    fi
    MERCHANT_WORKER_URL="$worker_origin"
  fi
  if [[ -z "$WORKER_ADMIN_URL" ]]; then
    # 管理面与业务面同源（Access 覆盖 /__admin/*）。
    WORKER_ADMIN_URL="$MERCHANT_WORKER_URL"
  else
    local admin_origin
    if ! admin_origin=$(origin_of "$WORKER_ADMIN_URL" 2>/dev/null); then
      echo "FAIL: --worker-admin-url 非法，或 URL 中包含用户名/密码；请不要在 URL 中内嵌凭据" >&2
      return 2
    fi
    WORKER_ADMIN_URL="$admin_origin"
  fi
  if [[ "$EXPECTED_WORKER_ENV" == "auto" ]]; then
    if is_loopback_url "$MERCHANT_WORKER_URL"; then
      EXPECTED_WORKER_ENV="local"
    else
      EXPECTED_WORKER_ENV="production"
    fi
  fi
  if [[ "$EXPECTED_WORKER_ENV" != "production" && "$EXPECTED_WORKER_ENV" != "local" ]]; then
    echo "FAIL: --expected-worker-env 只能是 auto/production/local" >&2
    exit 2
  fi
  if [[ -z "$MERCHANT_WORKER_URL" ]]; then
    # 通道关闭且未显式指定 Worker 环境/地址时，Worker 远程核验可跳过；
    # 公开目录、商品与支付渠道等停用后回归检查仍继续执行。
    if [[ "${MOCK_ENABLED:-false}" != "true" && "$WORKER_ENV_EXPLICIT" -eq 0 ]]; then
      return 0
    fi
    fail "无法确定 Worker 地址：请用 --merchant-worker-url 或在配置中设置 mock_merchant_base_url"
    return 3
  fi
}

# 阶段 B：Worker 健康与管理配置。
verify_worker() {
  info "核验 Mock Worker：${MERCHANT_WORKER_URL}（期望环境=${EXPECTED_WORKER_ENV}）"

  # 商户业务前缀提示（仅告警，不阻断）：Go 客户端在 base 后拼接
  # /third-party/orders/*，真实 Worker 挂载在 /api/v1 下。若前置网关会改写
  # 前缀，则可忽略本提示；健康检查/管理面始终使用根来源，不受此路径影响。
  if [[ "$EXPECTED_WORKER_ENV" == "production" && -n "$MOCK_BASE_URL" ]]; then
    local api_path norm_api_path
    api_path=$(path_of "$MOCK_BASE_URL")
    norm_api_path="${api_path%/}"
    [[ -z "$norm_api_path" ]] && norm_api_path="/"
    if [[ "$norm_api_path" != "/api/v1" && "$norm_api_path" != */api/v1 ]]; then
      warn "mock_merchant_base_url 路径为 '${norm_api_path}'；Worker 商户接口固定在 " \
           "/api/v1/third-party/orders/* 下。若网关未做路径改写，应配置为 " \
           "https://<mock-worker-domain>/api/v1（健康检查与管理面仍访问源站根路径）。"
    fi
  fi

  local health_url="${MERCHANT_WORKER_URL%/}/__health"
  if ! http_request GET "$health_url"; then
    fail "Worker 健康检查请求失败（HTTP ${HTTP_CODE}）；请确认 Worker 已部署且出口/网络可达"
    return 1
  fi
  if [[ "$HTTP_CODE" != "200" ]]; then
    fail "Worker /__health 返回 HTTP ${HTTP_CODE}"
    return 1
  fi
  local health_status
  health_status=$(json_field "$HTTP_BODY" x status)
  if [[ "$health_status" != "ok" ]]; then
    fail "Worker 健康响应缺少 status=ok"
    return 1
  fi
  pass "Worker /__health=200"

  # 生产环境强制 Access/Service Token；本地回环允许 Worker 自身的 local bypass。
  if ! require_worker_credentials_if_production "$EXPECTED_WORKER_ENV"; then
    return 1
  fi

  local admin_url="${WORKER_ADMIN_URL%/}/__admin/api/config"
  local -a auth_args=()
  while IFS= read -r line; do
    [[ -z "$line" ]] && continue
    auth_args+=("$line")
  done < <(auth_curl_args)

  if ! http_request GET "$admin_url" ${auth_args[@]+"${auth_args[@]}"}; then
    # 网络层失败与 4xx 区分：curl 对 4xx 默认仍返回 0（未加 -f），所以这里主要是连接失败。
    fail "Worker 管理配置请求失败（HTTP ${HTTP_CODE}）"
    return 1
  fi

  if [[ "$HTTP_CODE" == "401" || "$HTTP_CODE" == "403" ]]; then
    fail "Worker 管理面鉴权失败（HTTP ${HTTP_CODE}）：检查 Access 策略、Service Token 白名单（ADMIN_SERVICE_TOKEN_IDS）或 JWT 有效期"
    return 1
  fi
  if [[ "$HTTP_CODE" != "200" ]]; then
    fail "Worker /__admin/api/config 返回 HTTP ${HTTP_CODE}"
    return 1
  fi

  local actual_env
  actual_env=$(json_field "$HTTP_BODY" x environment)
  if [[ "$actual_env" != "$EXPECTED_WORKER_ENV" ]]; then
    fail "Worker ENVIRONMENT=${actual_env:-<空>}，期望 ${EXPECTED_WORKER_ENV}；" \
         "生产部署必须为 production，且不得使用 local-test-only-* 密钥"
    return 1
  fi
  pass "Worker environment=${actual_env}"

  local allowed_raw
  allowed_raw=$(json_field "$HTTP_BODY" x allowed_scenarios)
  if [[ -z "$allowed_raw" || "$allowed_raw" == "null" || "$allowed_raw" == "[]" ]]; then
    fail "Worker allowed_scenarios 为空或缺失（生产配置异常）"
    return 1
  fi

  local danger_file="${SCENARIOS_FILE:-$SCENARIOS_TS}"
  local danger_ids
  if ! danger_ids=$(danger_scenarios "$danger_file"); then
    warn "无法解析危险场景清单（${danger_file}），使用脚本内置清单"
    danger_ids=$(danger_scenarios "")
  fi

  local leaked=""
  while IFS= read -r danger; do
    [[ -z "$danger" ]] && continue
    if grep -q "\"${danger}\"" <<<"$allowed_raw"; then
      leaked="${leaked} ${danger}"
    fi
  done <<<"$danger_ids"

  if [[ -n "$leaked" ]]; then
    fail "生产 Worker allowed_scenarios 包含危险场景：${leaked}"
    return 1
  fi
  pass "生产 Worker 未暴露任何危险注入场景（清单与 scenarios.ts 同步）"

  # 生产允许列表应至少包含安全场景（防止错误地清空注册表导致管理面不可用）。
  if ! grep -q '"success"' <<<"$allowed_raw"; then
    warn "allowed_scenarios 未包含基础 success 场景，请确认 Worker 版本/环境变量"
  fi
  return 0
}

# 阶段 C：店铺公开面隔离。
# 解析 plans 数组（兼容 {data:{plans:[]}} 与 {plans:[]}）。
extract_plans() {
  python3 - "$1" <<'PY'
import json, sys
try:
    body = json.loads(sys.argv[1])
except Exception:
    print("[]")
    sys.exit(0)
data = body.get("data", body) if isinstance(body, dict) else body
plans = data.get("plans") if isinstance(data, dict) else None
if not isinstance(plans, list):
    plans = body.get("plans") if isinstance(body, dict) else None
print(json.dumps(plans if isinstance(plans, list) else [], ensure_ascii=False))
PY
}

# scan_test_sku_leak <body> <context>：原始文本与结构化字段双重检查 MOCK001/0.01。
# 命中时直接计入 failures；无命中打印 PASS。返回命中数（0=干净）。
scan_test_sku_leak() {
  local body="$1" context="$2"
  local bad=0
  if grep -qiE 'MOCK001|mock001' <<<"$body"; then
    fail "${context} 响应中出现 MOCK001/mock001 标识"
    bad=1
  fi
  # 仅对明显价格字段做数值判断（避免把说明文案里的 0.01 误判；这是专用目录接口）。
  local price_hits
  price_hits=$(python3 - "$body" <<'PY'
import json, sys
try:
    body = json.loads(sys.argv[1])
except Exception:
    sys.exit(0)
hits=[]
def walk(node, path=""):
    if isinstance(node, dict):
        for k,v in node.items():
            if k.lower() in ("price","unit_price","total_price","sale_price","original_unit_price"):
                try:
                    from decimal import Decimal
                    if Decimal(str(v)) <= Decimal("0.01") and Decimal(str(v)) > 0:
                        hits.append(f"{path}.{k}={v}")
                except Exception:
                    pass
            walk(v, f"{path}.{k}")
    elif isinstance(node, list):
        for i,v in enumerate(node):
            walk(v, f"{path}[{i}]")
walk(body)
print("\n".join(hits))
PY
)
  if [[ -n "$price_hits" ]]; then
    fail "${context} 出现 ≤0.01 的测试价字段：$(printf '%s' "$price_hits" | tr '\n' ' ')"
    bad=1
  fi
  if [[ $bad -eq 0 ]]; then
    pass "${context} 无 MOCK001/0.01"
  fi
  return $bad
}

verify_shop() {
  if [[ -z "$SHOP_URL" ]]; then
    if [[ "$EXPECTED_WORKER_ENV" == "production" ]]; then
      fail "生产核验必须提供 --shop-url 以检查默认目录/搜索/商品关联；未提供时不得视为通过"
      return 1
    fi
    warn "未提供 --shop-url：跳过公开目录/搜索/关联自动检查（仅本地排查可接受）"
    return 0
  fi

  local shop_origin
  if ! shop_origin=$(origin_of "$SHOP_URL" 2>/dev/null); then
    fail "--shop-url 非法，或 URL 中包含用户名/密码；请只提供店铺源站地址（不要内嵌凭据）"
    return 1
  fi
  SHOP_URL="$shop_origin"
  local base="$SHOP_URL"
  info "核验店铺公开面：${base}"

  # 1) 默认套餐目录不得包含测试 SKU。
  local plans_url="${base}/api/v1/gpt-recharge/plans"
  if ! http_request GET "$plans_url"; then
    fail "默认套餐目录请求失败（HTTP ${HTTP_CODE}）"
    return 1
  fi
  if [[ "$HTTP_CODE" != "200" ]]; then
    fail "默认套餐目录返回 HTTP ${HTTP_CODE}"
    return 1
  fi
  local default_plans
  default_plans=$(extract_plans "$HTTP_BODY")
  scan_test_sku_leak "$HTTP_BODY" "默认 /gpt-recharge/plans" || true
  # 结构化：默认目录中不得出现任何 mock001 plan_type 或 MOCK001 sku_code。
  if python3 - "$default_plans" <<'PY'
import json, sys
plans = json.loads(sys.argv[1])
bad = [p for p in plans if str(p.get("sku_code","")).upper()=="MOCK001"
       or str(p.get("plan_type","")).lower()=="mock001"]
sys.exit(1 if bad else 0)
PY
  then
    pass "默认目录结构化校验：无 mock001 档位"
  else
    fail "默认目录存在 mock001 档位（结构化字段命中）"
  fi

  # 2) ?plan=mock001 只能返回测试 SKU；真实四档不得混入。
  local mock_query_url="${plans_url}?plan=mock001"
  if ! http_request GET "$mock_query_url"; then
    fail "plan=mock001 查询失败（HTTP ${HTTP_CODE}）"
    return 1
  fi
  if [[ "$HTTP_CODE" != "200" ]]; then
    fail "plan=mock001 返回 HTTP ${HTTP_CODE}"
    return 1
  fi
  local mock_plans
  mock_plans=$(extract_plans "$HTTP_BODY")
  if [[ "$mock_plans" == "[]" ]]; then
    info "plan=mock001 返回空目录（白名单/开关未放行时的预期行为之一）"
  else
    local real_leak="" real_rc=0
    real_leak=$(python3 - "$mock_plans" <<'PY'
import json, sys
plans = json.loads(sys.argv[1])
real = {"PLUS","PRO5","PRO20","PRO50"}
bad=[]
for p in plans:
    code=str(p.get("sku_code","")).upper()
    ptype=str(p.get("plan_type","")).lower()
    if code in real or ptype in {"plus","pro5","pro20","pro50"}:
        bad.append(code or ptype)
sys.stdout.write(",".join(bad))
sys.exit(1 if bad else 0)
PY
) || real_rc=$?
    if [[ $real_rc -ne 0 ]]; then
      fail "plan=mock001 响应混入真实档位：${real_leak:-<解析失败>}"
    else
      pass "plan=mock001 仅返回 MOCK001 测试档（或为空）"
    fi
    # 若返回了 MOCK001，价格必须是 0.01（与生产准备一致）。
    python3 - "$mock_plans" <<'PY' || fail "plan=mock001 中 MOCK001 价格不是 0.01"
import json, sys
from decimal import Decimal
plans=json.loads(sys.argv[1])
for p in plans:
    if str(p.get("sku_code","")).upper()=="MOCK001":
        if Decimal(str(p.get("price","999"))) != Decimal("0.01"):
            sys.exit(1)
PY
  fi

  # 3) 公开商品列表。
  local products_url="${base}/api/v1/products"
  local products_body=""
  if http_request GET "$products_url" && [[ "$HTTP_CODE" == "200" ]]; then
    products_body="$HTTP_BODY"
    scan_test_sku_leak "$products_body" "公开商品列表 /products" || true
  elif [[ "$HTTP_CODE" == "404" ]]; then
    warn "公开商品列表路径 404（${products_url}）：请人工确认实际目录路由"
  else
    fail "公开商品列表请求异常（HTTP ${HTTP_CODE}）"
  fi

  # 4) 商品详情（含 SKU 关联）：对列表中的每个 slug 逐个检查（上限 20 个）。
  local slugs
  slugs=$(python3 - "$products_body" <<'PY'
import json, sys
try:
    body=json.loads(sys.argv[1])
except Exception:
    print(""); sys.exit(0)
data=body.get("data", body) if isinstance(body,dict) else body
items=data.get("products") if isinstance(data,dict) else None
if not isinstance(items,list):
    items=data if isinstance(data,list) else []
for p in items[:20]:
    if isinstance(p,dict) and p.get("slug"):
        print(p["slug"])
PY
)
  if [[ -n "$slugs" ]]; then
    while IFS= read -r slug; do
      [[ -z "$slug" ]] && continue
      local detail_url="${base}/api/v1/products/${slug}"
      if http_request GET "$detail_url" && [[ "$HTTP_CODE" == "200" ]]; then
        scan_test_sku_leak "$HTTP_BODY" "商品详情/${slug}（含关联 SKU）" || true
      elif [[ "$HTTP_CODE" == "404" ]]; then
        warn "商品详情 ${slug} 返回 404，跳过关联检查（请人工确认 slug）"
      else
        fail "商品详情 ${slug} 请求异常（HTTP ${HTTP_CODE}）"
      fi
    done <<<"$slugs"
  else
    warn "未从商品列表解析到 slug，跳过详情/关联自动检查"
  fi

  # 5) 公开搜索（尝试常见参数名；400/404 视为该部署无搜索接口，转人工）。
  local search_hit=0
  local search_succeeded=0
  for param in keyword q search; do
    local search_url="${products_url}?${param}=MOCK001"
    if http_request GET "$search_url" && [[ "$HTTP_CODE" == "200" ]]; then
      # 泄露扫描优先于业务信封判定：即使 code!=0/error 非空，只要 HTTP 200
      # 响应体携带测试 SKU，也必须判失败。
      if grep -qiE 'MOCK001|mock001' <<<"$HTTP_BODY"; then
        fail "公开搜索（${param}=MOCK001）返回了测试 SKU"
        search_hit=1
      fi
      if response_is_business_success "$HTTP_BODY"; then
        search_succeeded=1
      else
        warn "公开搜索参数 ${param} 返回 HTTP 200 但响应体是业务错误，未计入自动验证"
      fi
    elif [[ "$HTTP_CODE" == "404" || "$HTTP_CODE" == "400" ]]; then
      : # 接口不支持该参数/路径，或返回业务错误信封；不能当作“无泄露”的成功证据。
    else
      warn "公开搜索参数 ${param} 探测异常 HTTP ${HTTP_CODE}"
    fi
  done
  if [[ $search_hit -eq 0 && $search_succeeded -eq 1 ]]; then
    pass "公开搜索未返回 MOCK001（至少一个搜索请求成功）"
  elif [[ $search_hit -eq 0 ]]; then
    warn "未能自动验证公开搜索：没有成功的搜索响应（HTTP 400/404/网络或业务错误）；" \
         "请按 runbook 人工搜索 MOCK001/mock001/0.01"
  fi

  return 0
}

# 阶段 D：支付渠道最小金额与回调（可选后台检查）。
verify_payment() {
  if [[ -z "$ADMIN_URL" ]]; then
    manual_step "支付渠道 min_amount/回调" \
      "提供 --admin-url/--admin-token 可自动读取支付渠道；或在易支付/后台人工确认：" \
      "启用中的 CNY 易支付渠道 min_amount<=0.01（0 表示不限），" \
      "notify_url/return_url 为生产 HTTPS 地址（不得是 127.0.0.1/localhost/测试域名），" \
      "费率为 0。"
    return 0
  fi

  local normalized_admin_url
  if ! normalized_admin_url=$(admin_api_base "$ADMIN_URL" "${WEB_ADMIN_PATH:-/dj-admin}" 2>/dev/null); then
    fail "--admin-url 非法，或 URL 中包含用户名/密码；请提供后台源站或 ${WEB_ADMIN_PATH:-/dj-admin} 路径，不要内嵌凭据"
    return 1
  fi
  ADMIN_URL="$normalized_admin_url"

  if [[ -z "$ADMIN_TOKEN" ]]; then
    fail "提供了 --admin-url 但缺少 --admin-token（后台 Bearer 令牌）；" \
         "若不希望自动读取支付渠道，请不要传 --admin-url"
    return 1
  fi

  local url="${ADMIN_URL%/}/api/v1/admin/payment-channels"
  if ! http_request GET "$url" -H "Authorization: Bearer ${ADMIN_TOKEN}"; then
    fail "支付渠道列表请求失败（HTTP ${HTTP_CODE}）"
    return 1
  fi
  if [[ "$HTTP_CODE" != "200" ]]; then
    fail "支付渠道列表返回 HTTP ${HTTP_CODE}（检查后台令牌/路径前缀）"
    return 1
  fi

  local channels
  channels=$(python3 - "$HTTP_BODY" <<'PY'
import json, sys
try:
    body=json.loads(sys.argv[1])
except Exception:
    print("[]"); sys.exit(0)
data=body.get("data", body) if isinstance(body,dict) else body
items=data.get("channels") if isinstance(data,dict) else None
if not isinstance(items,list):
    items=data if isinstance(data,list) else []
print(json.dumps(items, ensure_ascii=False))
PY
)

  local active_count
  active_count=$(python3 - "$channels" <<'PY'
import json, sys
chs=json.loads(sys.argv[1])
print(sum(1 for c in chs if c.get("is_active") is True))
PY
)

  if [[ "$active_count" == "0" ]]; then
    fail "没有启用中的支付渠道；0.01 测试单无法支付"
    return 1
  fi

  local pay_report pay_rc=0
  pay_report=$(python3 - "$channels" <<'PY'
import json, sys
from decimal import Decimal
from urllib.parse import urlparse
chs=json.loads(sys.argv[1])
problems=[]
for c in chs:
    if c.get("is_active") is not True:
        continue
    name=c.get("name") or c.get("id")
    try:
        mn=Decimal(str(c.get("min_amount","0")))
    except Exception:
        mn=Decimal("0")
    # 0 表示不限；否则必须 <=0.01 才能让 0.01 测试单进入支付。
    if mn != 0 and mn > Decimal("0.01"):
        problems.append(f"channel {name} min_amount={mn} > 0.01")
    if str(c.get("currency","")).upper() not in ("CNY",""):
        problems.append(f"channel {name} currency={c.get('currency')}（期望 CNY）")
    cfg=c.get("config_json") or {}
    if isinstance(cfg,str):
        try: cfg=json.loads(cfg)
        except Exception: cfg={}
    if isinstance(cfg,dict):
        for key,value in cfg.items():
            lk=key.lower()
            if ("notify" in lk or "return" in lk) and "url" in lk and isinstance(value,str) and value:
                parsed=urlparse(value)
                host=parsed.netloc
                if parsed.scheme != "https" or "127.0.0.1" in host or "localhost" in host:
                    problems.append(f"channel {name} {key} 非生产 HTTPS 地址（host={host}）")
if problems:
    for p in problems:
        print(p)
    sys.exit(1)
print("启用支付渠道 min_amount<=0.01（或 0 不限）、币种 CNY、回调为生产 HTTPS")
PY
) || pay_rc=$?
  if [[ $pay_rc -ne 0 ]]; then
    while IFS= read -r line; do
      [[ -n "$line" ]] && fail "支付渠道校验：$line"
    done <<<"$pay_report"
    return 1
  else
    pass "$pay_report"
  fi

  # 若未配置任何 notify/return 字段，给出人工提示（不同版本字段位置可能不同）。
  if ! grep -qiE 'notify.*url|return.*url' <<<"$channels"; then
    warn "支付渠道响应中未发现 notify/return URL 字段；请人工确认回调地址为生产域名且可被易支付访问"
  fi
  return 0
}

manual_step() {
  local title="$1"; shift
  manual_steps=$((manual_steps + 1))
  {
    echo
    echo "MANUAL CHECK ${manual_steps}: ${title}"
    for line in "$@"; do printf '  %s\n' "$line"; done
  } >&2
}

print_cloudflare_manual_checks() {
  manual_step "Cloudflare WAF 出口白名单（脚本无法从边缘判定）" \
    "在生产 VPS（如实际 NAT 出口 IP）执行，期望业务鉴权错误而非 WAF 拦截：" \
    "  curl -sS -o /dev/null -w 'waf_from_allowed_egress=%{http_code}\\n' -X POST \\" \
    "    'https://${MERCHANT_WORKER_URL#https://}/api/v1/third-party/orders/query' \\" \
    "    -H 'Content-Type: application/json' -H 'X-API-Key: <MOCK_API_KEY>' \\" \
    "    --data '{\"order_no\":[]}'" \
    "  预期：HTTP 4xx（如 422/401）且响应来自 Worker；从非白名单网络执行应被 WAF 拦截（常见 403/5xx/超时）。" \
    "  出口 IP 变更时先更新 WAF 规则，再灰度切流；不要把真实商户密钥写入命令历史或日志。"

  manual_step "Cloudflare Access 管理面（未登录必须被拦）" \
    "未带任何 Access 凭据：" \
    "  curl -sS -i 'https://${WORKER_ADMIN_URL#https://}/__admin/api/config'" \
    "  预期：302 跳转 Access 登录（浏览器）或 401/403（直连/服务令牌缺失）；" \
    "  严禁出现 200 + environment 配置。" \
    "带有效 Service Token（CF-Access-Client-Id/Secret）或浏览器 JWT：" \
    "  curl -sS -H 'CF-Access-Client-Id: <ID>' -H 'CF-Access-Client-Secret: <SECRET>' \\" \
    "    'https://${WORKER_ADMIN_URL#https://}/__admin/api/config' | python3 -m json.tool" \
    "  预期 200 且 environment=production、allowed_scenarios 不含危险场景。" \
    "错误/过期令牌预期 401；已登录但不在 ADMIN_EMAILS/ADMIN_SERVICE_TOKEN_IDS 预期 403。"

  manual_step "Service Token 身份与 Worker 白名单一致性" \
    "在 Cloudflare Access 确认 Service Token 的 Client ID/Common Name；" \
    "Worker 生产环境变量 ADMIN_SERVICE_TOKEN_IDS 必须包含该 common_name（Task 5 规则）。" \
    "可在 Worker 管理写操作后核对 admin_actions.actor（服务令牌 common_name），" \
    "确认没有使用浏览器账号替代机器令牌做自动化清理。"

  manual_step "workers.dev 与预览域名收敛" \
    "在 Wrangler/Cloudflare 控制台确认：" \
    "  wrangler deployments list（或控制台 Workers 配置）" \
    "预期 workers_dev=false、preview_urls=false，仅自定义 HTTPS 域名（如 merchant-mock.<domain>）" \
    "对外；生产 ENVIRONMENT=production，MOCK_API_KEY/HMAC_PEPPER 非空且非 local-test-only-*。"

  manual_step "生产支付回调与 0.01 对账（脚本仅能读取配置）" \
    "在易支付商户后台确认 notify_url/return_url 为生产 HTTPS 地址、CNY、费率 0；" \
    "完成一笔 0.01 测试单后，按订单号核对支付/回调/履约日志，" \
    "确认金额与 MOCK001 订单项快照一致；该 0.01 订单属审计数据，禁止在生产直接 DELETE。"
}

main() {
  parse_args "$@"
  check_python_deps
  load_config "$CONFIG_PATH"
  local resolve_rc=0
  resolve_worker_target || resolve_rc=$?
  if [[ "$resolve_rc" -ne 0 ]]; then
    exit "$resolve_rc"
  fi

  # 配置阶段即使有失败也继续收集网络结果（便于一次性报告），但最终非零。
  validate_config || true

  # 仅在通道启用或显式要求 worker 核验时访问 Worker；默认关闭时不做远程判定。
  if [[ "${MOCK_ENABLED}" == "true" || -n "$MERCHANT_WORKER_URL" ]]; then
    verify_worker || true
  else
    info "mock_merchant_enabled=false 且未指定 worker URL：跳过 Worker 远程核验"
  fi

  verify_shop || true
  verify_payment || true

  print_cloudflare_manual_checks

  echo
  if [[ $failures -gt 0 ]]; then
    echo "VERIFY RESULT: FAIL (${failures} 项失败, ${warnings} 项警告, ${manual_steps} 项人工步骤)" >&2
    exit 1
  fi
  echo "VERIFY RESULT: PASS (${warnings} 项警告, ${manual_steps} 项人工核验步骤需线下完成)"
  exit 0
}

main "$@"

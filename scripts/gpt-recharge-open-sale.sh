#!/usr/bin/env bash
# 订阅充值「受权开售」一键清单脚本。
#
# 只做四件可审计的运营动作，按 runbook §4/§5 的顺序使用：
#   status          只读：熔断 / 开售开关 / 库存 / 目录
#   import-card     把一张内部 CDK 导入指定 SKU 的充值库存（码体只从文件或 stdin 读入，
#                   不回显、不进日志；落库走 card_secrets 的密文 + 指纹口径）
#   recover-breaker 受权解除熔断（审计先落库）
#   open-sale       打开开售开关（审计先落库，成功后判定立即按新值生效）
#   close-sale      关闭开售开关（立即生效）
#
# 设计约束：
#   * 不做任何"跳过闸门"的事：不直写 DB、不改 settings 行、不动 AuthorizationContractReady。
#   * 每条动作都追加一行到 backups/gpt-recharge-actions.log（时间 / 动作 / 原因 / 结果码）。
#   * 码体与令牌一律不出现在 stdout 与日志里，只给掩码。
#
# 用法：
#   scripts/gpt-recharge-open-sale.sh status
#   scripts/gpt-recharge-open-sale.sh import-card --sku PLUS --file /root/cdk.txt --note "真付联调首批"
#   scripts/gpt-recharge-open-sale.sh recover-breaker --reason "部署播种 open=true，按 runbook §5 恢复"
#   scripts/gpt-recharge-open-sale.sh open-sale --reason "真付联调 Plus ¥128"
#   scripts/gpt-recharge-open-sale.sh close-sale --reason "联调结束，恢复停售"
set -Eeuo pipefail

ROOT="${ROOT:-/opt/dujiao-next}"
BASE="${BASE:-http://127.0.0.1:6682}"
CRED="${CRED:-$ROOT/ADMIN_CREDENTIALS.txt}"
LOG="${LOG:-$ROOT/backups/gpt-recharge-actions.log}"
CONFIG="${CONFIG:-$ROOT/config.yml}"

die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
note() { printf '%s\n' "$*"; }

mask_card() {
  python3 - "$1" <<'PY'
import sys
s = sys.argv[1].strip()
if len(s) <= 12:
    print(s[:4] + "…(masked)")
else:
    print(s[:9] + "…" + s[-3:])
PY
}

now() { date -u +%Y-%m-%dT%H:%M:%SZ; }

append_log() { # action reason result
  local action="$1" reason="$2" result="$3"
  printf '%s\t%s\t%s\t%s\n' "$(now)" "$action" "$(printf '%s' "$reason" | tr '\t\n' '  ')" "$result" >>"$LOG"
  chmod 640 "$LOG" 2>/dev/null || true
}

admin_token() {
  [ -r "$CRED" ] || die "凭据文件不可读：$CRED"
  local user pass payload token
  user=$(sed -n 's/^username:[[:space:]]*//p' "$CRED" | head -1)
  pass=$(sed -n 's/^password:[[:space:]]*//p' "$CRED" | head -1)
  [ -n "$user" ] && [ -n "$pass" ] || die "凭据文件缺少 username/password"
  payload=$(python3 -c 'import json,sys;print(json.dumps({"username":sys.argv[1],"password":sys.argv[2]}))' "$user" "$pass")
  token=$(curl -sS -X POST "$BASE/api/v1/admin/login" -H 'Content-Type: application/json' \
    -d "$payload" | python3 -c 'import sys,json;print((json.load(sys.stdin).get("data") or {}).get("token",""))')
  [ -n "$token" ] || die "后台登录失败"
  printf '%s' "$token"
}

api_get() { # path token
  curl -sS -H "Authorization: Bearer $2" "$BASE$1"
}

api_post() { # path token body
  curl -sS -X POST -H "Authorization: Bearer $2" -H 'Content-Type: application/json' \
    -d "$3" "$BASE$1"
}

recharge_product_id() {
  [ -r "$CONFIG" ] || die "配置不可读：$CONFIG"
  local raw
  raw=$(sed -n 's/^[[:space:]]*product_id:[[:space:]]*//p' "$CONFIG" | head -1 | tr -d '"'"'"' \r')
  [[ "$raw" =~ ^[0-9]+$ ]] || die "gpt_recharge.product_id 不是正整数：$raw"
  printf '%s' "$raw"
}


cmd_status() {
  local token pid
  token=$(admin_token)
  pid=$(recharge_product_id)
  note "== 开售开关 =="
  api_get "/api/v1/admin/gpt-recharge/sale-switch" "$token" | python3 -m json.tool --compact
  note "== 熔断 =="
  api_get "/api/v1/admin/gpt-recharge/breaker" "$token" | python3 -m json.tool --compact
  note "== 库存（product_id=$pid）=="
  api_get "/api/v1/admin/gpt-recharge/inventory?product_id=$pid" "$token" | python3 -m json.tool --compact
  note "== 前台目录 =="
  curl -sS "$BASE/api/v1/gpt-recharge/plans" | python3 -m json.tool --compact
}

cmd_import_card() {
  local sku="" file="" note_text=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --sku) sku="${2:-}"; shift 2 ;;
      --file) file="${2:-}"; shift 2 ;;
      --note) note_text="${2:-}"; shift 2 ;;
      *) die "未知参数：$1" ;;
    esac
  done
  [ -n "$sku" ] || die "必须指定 --sku（PLUS/PRO5/PRO20/PRO50）"
  local secret
  if [ -n "$file" ]; then
    [ -r "$file" ] || die "码体文件不可读：$file"
    secret=$(head -1 "$file" | tr -d '\r\n')
  else
    [ -t 0 ] && die "从 stdout 传入码体不安全：请用 --file 或管道"
    secret=$(head -1 | tr -d '\r\n')
  fi
  secret="$(printf '%s' "$secret" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
  [ -n "$secret" ] || die "码体为空"

  local token pid sku_id body resp code
  token=$(admin_token)
  pid=$(recharge_product_id)
  sku_id=$(api_get "/api/v1/admin/products/$pid" "$token" | python3 -c '
import sys, json
doc = json.load(sys.stdin)
data = doc.get("data") or {}
product = data.get("product") or data
want = sys.argv[1].upper()
for sku in product.get("skus") or []:
    if str(sku.get("sku_code", "")).upper() == want:
        print(sku.get("id"))
        break
' "$sku")
  [ -n "$sku_id" ] || die "商品 $pid 下找不到 SKU $sku（先建四档 SKU）"

  body=$(python3 - "$pid" "$sku_id" "$secret" "$note_text" <<'PY'
import json, sys
pid, sku_id, secret, note = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]
print(json.dumps({"product_id": int(pid), "sku_id": int(sku_id), "secrets": [secret],
                  "note": note, "deduplicate": True}))
PY
)
  resp=$(api_post "/api/v1/admin/card-secrets/batch" "$token" "$body")
  code=$(python3 -c 'import sys,json;print((json.load(sys.stdin) or {}).get("status_code"))' <<<"$resp")
  append_log "import-card" "product=$pid sku=$sku note=$note_text" "status_code=$code"
  note "导入结果 status_code=$code，码体掩码 $(mask_card "$secret")"
  [ "$code" = "0" ] || { note "响应：$(python3 -c 'import sys,json;d=json.load(sys.stdin);print(d.get("msg"))' <<<"$resp")"; exit 1; }
  note "复核库存："
  api_get "/api/v1/admin/gpt-recharge/inventory?product_id=$pid" "$token" | python3 -m json.tool --compact
}

cmd_recover_breaker() {
  local reason=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --reason) reason="${2:-}"; shift 2 ;;
      *) die "未知参数：$1" ;;
    esac
  done
  [ -n "$reason" ] || die "必须给出 --reason（进审计与日志）"
  local token resp code
  token=$(admin_token)
  resp=$(api_post "/api/v1/admin/gpt-recharge/breaker/recover" "$token" \
    "$(python3 -c 'import json,sys;print(json.dumps({"reason":sys.argv[1]}))' "$reason")")
  code=$(python3 -c 'import sys,json;print((json.load(sys.stdin) or {}).get("status_code"))' <<<"$resp")
  append_log "recover-breaker" "$reason" "status_code=$code"
  note "解除熔断 status_code=$code"
  [ "$code" = "0" ] || { python3 -c 'import sys,json;print(json.load(sys.stdin).get("msg"))' <<<"$resp"; exit 1; }
  api_get "/api/v1/admin/gpt-recharge/breaker" "$token" | python3 -m json.tool --compact
}

cmd_open_sale() {
  local reason=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --reason) reason="${2:-}"; shift 2 ;;
      *) die "未知参数：$1" ;;
    esac
  done
  [ -n "$reason" ] || die "必须给出 --reason（进审计与日志）"
  local token resp code
  token=$(admin_token)
  resp=$(api_post "/api/v1/admin/gpt-recharge/sale-switch" "$token" \
    "$(python3 -c 'import sys,json;print(json.dumps({"enabled":True,"reason":sys.argv[1]}))' "$reason")")
  code=$(python3 -c 'import sys,json;print((json.load(sys.stdin) or {}).get("status_code"))' <<<"$resp")
  append_log "open-sale" "$reason" "status_code=$code"
  note "开售 status_code=$code"
  [ "$code" = "0" ] || { python3 -c 'import sys,json;print(json.load(sys.stdin).get("msg"))' <<<"$resp"; exit 1; }
  note "开售判定复核（开关开≠放行：契约/熔断/运行条件仍需全过）："
  cmd_status
}

cmd_close_sale() {
  local reason=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --reason) reason="${2:-}"; shift 2 ;;
      *) die "未知参数：$1" ;;
    esac
  done
  [ -n "$reason" ] || reason="手动关闭"
  local token resp code
  token=$(admin_token)
  resp=$(api_post "/api/v1/admin/gpt-recharge/sale-switch" "$token" \
    "$(python3 -c 'import json,sys;print(json.dumps({"enabled":False,"reason":sys.argv[1]}))' "$reason")")
  code=$(python3 -c 'import sys,json;print((json.load(sys.stdin) or {}).get("status_code"))' <<<"$resp")
  append_log "close-sale" "$reason" "status_code=$code"
  note "停售 status_code=$code"
  [ "$code" = "0" ] || exit 1
  curl -sS "$BASE/api/v1/gpt-recharge/plans" | python3 -m json.tool --compact
}

main() {
  local cmd="${1:-}"; shift || true
  case "$cmd" in
    status) cmd_status ;;
    import-card) cmd_import_card "$@" ;;
    recover-breaker) cmd_recover_breaker "$@" ;;
    open-sale) cmd_open_sale "$@" ;;
    close-sale) cmd_close_sale "$@" ;;
    *) die "用法：$(basename "$0") {status|import-card|recover-breaker|open-sale|close-sale} [参数]" ;;
  esac
}

main "$@"
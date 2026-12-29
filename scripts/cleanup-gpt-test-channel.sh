#!/usr/bin/env bash
# cleanup-gpt-test-channel.sh
#
# GPT 充值测试通道（MOCK001 / mock_merchant_enabled）的只读盘点与受控 Worker
# reset 脚本。默认是 dry-run：只通过只读 SQLite（或 Worker 管理面只读查询）
# 列出测试订单、支付、退款、卡密、GPT 任务的终态/未完成前置，绝不写库、绝不
# 删除生产已支付审计数据。
#
# 只有同时满足以下条件，且显式传入 --force-reset-worker 时，才会调用 Worker
# 管理面 POST /__admin/api/reset：
#   1. 提供非空且长度 <=128 的 --backup-id（建议先完成 Worker 数据备份）；
#   2. 提供 Access 凭据：--access-jwt，或成对的 --access-client-id/--secret；
#   3. 提供 --worker-admin-url；
#   4. 本地（或远端）盘点不存在未终态的 MOCK001 订单/支付/任务/占用卡密。
# 任一条件不满足都拒绝发起 reset。脚本不会打印 token、JWT、API key 或卡密明文。
#
# 用法：
#   cleanup-gpt-test-channel.sh --db ./db/dujiao.db [--force-reset-worker \
#       --worker-admin-url https://<worker-admin> \
#       (--access-jwt <jwt> | --access-client-id <id> --access-client-secret <secret>) \
#       --backup-id <backup-id>]
#   cleanup-gpt-test-channel.sh --config config.yml.example   # 自动从 database.dsn 找库
#
# 退出码：
#   0  dry-run 盘点完成，或 reset 成功
#   2  参数/配置/依赖错误
#   3  安全闸拒绝（存在未完成前置、缺备份/凭据、无法确认测试范围等）
#   4  Worker 管理请求失败或 reset 被 Worker 拒绝

set -Eeuo pipefail

DB_PATH=""
CONFIG_PATH=""
ADMIN_URL=""
ACCESS_JWT=""
ACCESS_ID=""
ACCESS_SECRET=""
BACKUP_ID=""
ORIGIN_OVERRIDE=""
FORCE_RESET=0
MOCK_SKU_CODE="MOCK001"
MOCK_PLAN_TYPE="mock001"

usage() {
  sed -n '2,40p' "${BASH_SOURCE[0]}"
}

die_usage() {
  echo "ERROR: $*" >&2
  echo >&2
  usage >&2
  exit 2
}

log()  { printf '[cleanup] %s\n' "$*"; }
warn() { printf '[cleanup][WARN] %s\n' "$*" >&2; }
err()  { printf '[cleanup][ERROR] %s\n' "$*" >&2; }

# ---------------------------------------------------------------------------
# 参数解析（同时支持 --flag value 与 --flag=value）
# ---------------------------------------------------------------------------
while [[ $# -gt 0 ]]; do
  arg="$1"
  case "$arg" in
    --help|-h)
      usage
      exit 0
      ;;
    --db=*)            DB_PATH="${arg#*=}"; shift ;;
    --db)              [[ $# -ge 2 ]] || die_usage "--db 需要一个路径参数"; DB_PATH="$2"; shift 2 ;;
    --config=*)        CONFIG_PATH="${arg#*=}"; shift ;;
    --config)          [[ $# -ge 2 ]] || die_usage "--config 需要一个路径参数"; CONFIG_PATH="$2"; shift 2 ;;
    --worker-admin-url=*) ADMIN_URL="${arg#*=}"; shift ;;
    --worker-admin-url)   [[ $# -ge 2 ]] || die_usage "--worker-admin-url 需要一个 URL"; ADMIN_URL="$2"; shift 2 ;;
    --access-jwt=*)    ACCESS_JWT="${arg#*=}"; shift ;;
    --access-jwt)      [[ $# -ge 2 ]] || die_usage "--access-jwt 需要一个值"; ACCESS_JWT="$2"; shift 2 ;;
    --access-client-id=*) ACCESS_ID="${arg#*=}"; shift ;;
    --access-client-id)   [[ $# -ge 2 ]] || die_usage "--access-client-id 需要一个值"; ACCESS_ID="$2"; shift 2 ;;
    --access-client-secret=*) ACCESS_SECRET="${arg#*=}"; shift ;;
    --access-client-secret)   [[ $# -ge 2 ]] || die_usage "--access-client-secret 需要一个值"; ACCESS_SECRET="$2"; shift 2 ;;
    --backup-id=*)     BACKUP_ID="${arg#*=}"; shift ;;
    --backup-id)       [[ $# -ge 2 ]] || die_usage "--backup-id 需要一个值"; BACKUP_ID="$2"; shift 2 ;;
    --origin=*)        ORIGIN_OVERRIDE="${arg#*=}"; shift ;;
    --origin)          [[ $# -ge 2 ]] || die_usage "--origin 需要一个来源 URL"; ORIGIN_OVERRIDE="$2"; shift 2 ;;
    --force-reset-worker) FORCE_RESET=1; shift ;;
    --) shift; break ;;
    *) die_usage "未知参数：${arg}" ;;
  esac
done

# ---------------------------------------------------------------------------
# 依赖检查：python3 + sqlite3（标准库）。YAML 仅在 --config 自动发现 DSN 时需要。
# 绝不打印任何密钥；这里只报告模块是否可用。
# ---------------------------------------------------------------------------
if ! command -v python3 >/dev/null 2>&1; then
  err "未找到 python3；本脚本依赖 python3 标准库 sqlite3 做只读盘点。"
  exit 2
fi
if ! python3 -c 'import sqlite3' >/dev/null 2>&1; then
  err "当前 python3 缺少 sqlite3 模块，请使用带 sqlite3 扩展的 Python。"
  exit 2
fi

# 从 YAML 配置读取 sqlite DSN（仅当未显式传 --db）。
resolve_db_from_config() {
  local cfg="$1"
  if [[ ! -f "$cfg" ]]; then
    warn "配置文件不存在：$cfg（无法自动发现数据库，可显式传 --db）"
    return 0
  fi
  if ! python3 -c 'import yaml' >/dev/null 2>&1; then
    err "读取 YAML 配置需要 PyYAML。Debian/Ubuntu: sudo apt-get install -y python3-yaml；"
    err "或临时用户安装：python3 -m pip install --user pyyaml（不要提交该环境改动）。"
    exit 2
  fi
  local out
  out=$(python3 - "$cfg" <<'PY'
import sys
try:
    import yaml
except ImportError:
    print("YAML_MISSING")
    sys.exit(0)
path = sys.argv[1]
try:
    with open(path, "r", encoding="utf-8") as f:
        cfg = yaml.safe_load(f) or {}
except Exception:
    print("YAML_PARSE_ERROR")
    sys.exit(0)
db = cfg.get("database") if isinstance(cfg, dict) else None
if not isinstance(db, dict):
    print("")
    sys.exit(0)
driver = str(db.get("driver", "")).strip().lower()
dsn = str(db.get("dsn", "")).strip()
if driver != "sqlite":
    # 生产若使用 MySQL/Postgres，本脚本的只读 SQL 不适用；请改用对应数据库
    # 只读账号导出或人工核对，不要尝试在生产库执行写操作。
    print("UNSUPPORTED_DRIVER:" + driver)
    sys.exit(0)
if not dsn:
    print("")
    sys.exit(0)
for prefix in ("sqlite3://", "sqlite://"):
    if dsn.startswith(prefix):
        dsn = dsn[len(prefix):]
        break
# 去掉常见的 query 参数（file:...?mode=ro），只保留文件路径。
if "?" in dsn:
    dsn = dsn.split("?", 1)[0]
print(dsn)
PY
)
  if [[ "$out" == "YAML_MISSING" ]]; then
    err "读取 YAML 配置需要 PyYAML（见上方安装提示）。"
    exit 2
  elif [[ "$out" == YAML_PARSE_ERROR* ]]; then
    warn "无法解析配置文件 $cfg；请显式传 --db。"
    return 0
  elif [[ "$out" == UNSUPPORTED_DRIVER:* ]]; then
    warn "配置的数据库驱动为 ${out#UNSUPPORTED_DRIVER:}，本脚本仅支持 SQLite 只读盘点；"
    warn "请使用只读数据库账号或人工核对 MOCK001 订单状态。"
    return 0
  elif [[ -n "$out" ]]; then
    # DSN 通常是相对进程工作目录的路径；若不存在，再尝试相对配置文件目录。
    if [[ -f "$out" ]]; then
      printf '%s\n' "$out"
    else
      local cfg_dir
      cfg_dir=$(cd "$(dirname "$cfg")" && pwd)
      if [[ -f "${cfg_dir}/${out}" ]]; then
        printf '%s\n' "${cfg_dir}/${out}"
      else
        warn "配置中的 SQLite 路径不存在（${out}）；如在容器内运行，请确认挂载或改用 --db 指向宿主路径。"
      fi
    fi
  fi
}

if [[ -z "$DB_PATH" && -n "$CONFIG_PATH" ]]; then
  discovered=$(resolve_db_from_config "$CONFIG_PATH")
  DB_PATH="$discovered"
fi

# ---------------------------------------------------------------------------
# SQLite 只读盘点。
# 安全约束：
#   * 使用 file:<abs>?mode=ro 打开，并执行 PRAGMA query_only=ON；
#   * 只 SELECT 订单号/状态/金额/时间等非敏感列，绝不读取卡密密文、邮箱、
#     token、回调载荷等字段；
#   * 表/列缺失时输出 NOT_FOUND 并继续，不崩溃；
#   * 测试订单识别基于 order_items.sku_snapshot_json 中的 sku_code/plan_type，
#     并以整段快照文本兜底（JSON 解析失败也能命中），真实 PLUS/PRO 单不计入。
# 输出约定：
#   明细阻塞行以 "BLOCKER " 开头；汇总使用小写 key=value（避免被上层误判）。
# ---------------------------------------------------------------------------
analyze_sqlite() {
  local db_file="$1"
  python3 - "$db_file" "$MOCK_SKU_CODE" "$MOCK_PLAN_TYPE" <<'PY'
import json
import os
import sqlite3
import sys
from urllib.parse import quote

db_path, sku_code, plan_type = sys.argv[1], sys.argv[2], sys.argv[3]

def emit(text=""):
    print(text)

if not os.path.isfile(db_path):
    emit(f"NOT_FOUND db={db_path}（文件不存在）")
    emit("blocker_count=0")
    emit("scope_unknown=1")
    sys.exit(0)

uri = "file:" + quote(os.path.abspath(db_path)) + "?mode=ro"
try:
    con = sqlite3.connect(uri, uri=True)
    con.execute("PRAGMA query_only=ON")
except Exception as exc:  # noqa: BLE001 - 只读连接失败不应打印任何敏感内容
    emit(f"ERROR cannot_open_sqlite: {type(exc).__name__}")
    emit("blocker_count=0")
    emit("scope_unknown=1")
    sys.exit(0)

cur = con.cursor()

def table_exists(name):
    row = cur.execute(
        "SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", (name,)
    ).fetchone()
    return row is not None

def columns_of(name):
    if not table_exists(name):
        return set()
    return {r[1] for r in cur.execute(f'PRAGMA table_info("{name}")')}

def qident(cols):
    # 列名来自 PRAGMA，仍统一加双引号并转义内部引号。
    return ", ".join('"' + str(c).replace('"', '""') + '"' for c in cols)

def count_sql(sql, params=()):
    try:
        return cur.execute(sql, params).fetchone()[0]
    except Exception:
        return None

blockers = 0
warnings = []

# 终态集合：与 Go 订单/任务状态常量保持一致。
ORDER_TERMINAL = {"completed", "canceled", "refunded", "delivered"}
PAYMENT_TERMINAL = {"success", "failed", "expired"}
TASK_TERMINAL = {"succeeded", "closed"}

emit(f"[sqlite] 只读分析数据库：{db_path}（mode=ro，不执行任何写操作）")

# ---- 1) 识别 MOCK001 测试订单 ----
mock_order_ids = set()
order_no_by_id = {}
scope_unknown = 0
snapshot_col = None

if not table_exists("orders"):
    emit("NOT_FOUND table=orders")
    scope_unknown = 1
    warnings.append("orders 表缺失，无法判定测试订单终态")
else:
    ocols = columns_of("orders")
    id_col = "id" if "id" in ocols else None
    no_col = "order_no" if "order_no" in ocols else None
    status_col = "status" if "status" in ocols else None
    if not id_col:
        emit("NOT_FOUND column=orders.id")
        scope_unknown = 1
    if not status_col:
        emit("NOT_FOUND column=orders.status")
        scope_unknown = 1
        warnings.append("orders.status 缺失，无法确认测试订单终态（fail-closed）")
    elif id_col:
        select_cols = [id_col]
        if no_col:
            select_cols.append(no_col)
        if status_col:
            select_cols.append(status_col)
        order_rows = cur.execute(
            f'SELECT {qident(select_cols)} FROM orders'
        ).fetchall()
        for r in order_rows:
            oid = r[0]
            no = r[1] if no_col and len(r) > 1 else str(oid)
            order_no_by_id[oid] = no
        # order_items 快照识别。
        if not table_exists("order_items"):
            emit("NOT_FOUND table=order_items")
            scope_unknown = 1
            warnings.append("order_items 表缺失，无法确认 MOCK001 测试订单范围（fail-closed）")
        else:
            icols = columns_of("order_items")
            if "order_id" not in icols:
                emit("NOT_FOUND column=order_items.order_id")
                scope_unknown = 1
            snap_candidates = [c for c in icols if "sku_snapshot" in c]
            if not snap_candidates:
                emit("NOT_FOUND column=order_items.sku_snapshot_json")
                scope_unknown = 1
                warnings.append("SKU 快照列缺失，无法确认 MOCK001 范围（fail-closed）")
            else:
                snapshot_col = snap_candidates[0]
                rows = cur.execute(
                    f'SELECT order_id, "{snapshot_col}" FROM order_items'
                ).fetchall()
                needle_code = sku_code.lower()
                needle_plan = plan_type.lower()
                for oid, raw in rows:
                    text = raw if isinstance(raw, str) else ("" if raw is None else str(raw))
                    is_mock = False
                    if text:
                        low = text.lower()
                        if needle_code in low or needle_plan in low:
                            is_mock = True
                        # 结构化精确判断（JSON 合法时）。
                        if not is_mock:
                            try:
                                snap = json.loads(text)
                            except Exception:
                                snap = None
                            if isinstance(snap, dict):
                                code = str(snap.get("sku_code", "")).lower()
                                ptype = str(snap.get("plan_type", "")).lower()
                                if code == needle_code or ptype == needle_plan:
                                    is_mock = True
                    if is_mock and oid is not None:
                        mock_order_ids.add(oid)

# ---- 2) orders 状态分布与阻塞明细 ----
if table_exists("orders") and mock_order_ids and status_col:
    placeholders = ",".join("?" for _ in mock_order_ids)
    status_rows = cur.execute(
        f'SELECT status, COUNT(*) FROM orders WHERE id IN ({placeholders}) GROUP BY status',
        tuple(mock_order_ids),
    ).fetchall()
    dist = {str(s): int(c) for s, c in status_rows}
    total_mock = sum(dist.values())
    emit(f"TABLE orders mock_test={total_mock} status_counts={json.dumps(dist, ensure_ascii=False, sort_keys=True)}")
    for oid in sorted(mock_order_ids):
        row = cur.execute(
            f'SELECT "{status_col}" FROM orders WHERE id=?', (oid,)
        ).fetchone()
        status = str(row[0]) if row else "<missing>"
        if status not in ORDER_TERMINAL:
            blockers += 1
            emit(f"BLOCKER order id={oid} no={order_no_by_id.get(oid, oid)} status={status}")
elif table_exists("orders"):
    emit("TABLE orders mock_test=0（未识别到 MOCK001 订单，或识别列不可用）")

# ---- 3) payments（无终态支付）----
if table_exists("payments"):
    pcols = columns_of("payments")
    if "order_id" not in pcols or "status" not in pcols:
        emit("NOT_FOUND column=payments.order_id/status")
        scope_unknown = 1
        warnings.append("payments.order_id/status 缺失，无法完整核对 Go 支付前置（fail-closed）")
    elif mock_order_ids:
        placeholders = ",".join("?" for _ in mock_order_ids)
        amt_col = "amount" if "amount" in pcols else None
        amt_sql = f', "{amt_col}"' if amt_col else ""
        rows = cur.execute(
            f'SELECT order_id, status{amt_sql} FROM payments '
            f'WHERE order_id IN ({placeholders})',
            tuple(mock_order_ids),
        ).fetchall()
        dist = {}
        for r in rows:
            dist[str(r[1])] = dist.get(str(r[1]), 0) + 1
        emit(f"TABLE payments mock_test={len(rows)} status_counts={json.dumps(dist, ensure_ascii=False, sort_keys=True)}")
        for r in rows:
            oid, status = r[0], r[1]
            amount = r[2] if amt_col and len(r) > 2 else None
            if str(status) not in PAYMENT_TERMINAL:
                blockers += 1
                amt = f" amount={amount}" if amount is not None else ""
                emit(f"BLOCKER payment order_id={oid} no={order_no_by_id.get(oid, oid)} status={status}{amt}")
else:
    emit("NOT_FOUND table=payments")

# ---- 4) refunds（只读列示；退款表无独立状态列，退款中由 gpt 任务体现）----
if table_exists("order_refund_records"):
    rcols = columns_of("order_refund_records")
    if "order_id" not in rcols:
        emit("NOT_FOUND column=order_refund_records.order_id")
    elif mock_order_ids:
        placeholders = ",".join("?" for _ in mock_order_ids)
        amt_col = "amount" if "amount" in rcols else None
        type_col = "type" if "type" in rcols else None
        cols = ["order_id"]
        if amt_col:
            cols.append(amt_col)
        if type_col:
            cols.append(type_col)
        rows = cur.execute(
            f'SELECT {qident(cols)} '
            f'FROM order_refund_records WHERE order_id IN ({placeholders}) '
            f'ORDER BY id',
            tuple(mock_order_ids),
        ).fetchall()
        total_amount = 0.0
        for r in rows:
            oid = r[0]
            amount = r[1] if amt_col and len(r) > 1 else None
            rtype = r[2] if type_col and len(r) > 2 else ""
            try:
                total_amount += float(amount or 0)
            except (TypeError, ValueError):
                pass
            # 退款记录本身是审计/结果数据，不作为“未完成阻塞”；退款进行中看 gpt 任务。
            amt_txt = f" amount={amount}" if amount is not None else ""
            type_txt = f" type={rtype}" if rtype else ""
            emit(f"REFUND order_id={oid} no={order_no_by_id.get(oid, oid)}{type_txt}{amt_txt}")
        emit(f"TABLE order_refund_records count={len(rows)} amount_sum={total_amount:.2f}（退款无独立状态列，仅供审计核对）")
else:
    emit("NOT_FOUND table=order_refund_records")

# ---- 5) card_secrets（预留或隔离中的测试卡；已用/可用为非占用）----
if table_exists("card_secrets"):
    ccols = columns_of("card_secrets")
    if "status" not in ccols:
        emit("NOT_FOUND column=card_secrets.status")
        scope_unknown = 1
        warnings.append("card_secrets.status 缺失，无法确认测试卡是否仍被占用（fail-closed）")
    else:
        mock_sku_ids = set()
        if table_exists("product_skus"):
            scols = columns_of("product_skus")
            if "id" in scols and "sku_code" in scols:
                for sid, code in cur.execute(
                    'SELECT id, sku_code FROM product_skus WHERE lower(sku_code)=?',
                    (sku_code.lower(),),
                ).fetchall():
                    mock_sku_ids.add(sid)
        select_cols = ["id", "status"]
        if "order_id" in ccols:
            select_cols.append("order_id")
        if "sku_id" in ccols:
            select_cols.append("sku_id")
        if "quarantined_at" in ccols:
            select_cols.append("quarantined_at")
        rows = cur.execute(
            f'SELECT {qident(select_cols)} FROM card_secrets'
        ).fetchall()
        occupied = 0
        for r in rows:
            cid, status = r[0], r[1]
            order_id = r[2] if "order_id" in ccols and len(r) > 2 else None
            sku_id = None
            qtime = None
            idx = 2
            if "order_id" in ccols:
                idx += 1
            if "sku_id" in ccols:
                sku_id = r[idx]; idx += 1
            if "quarantined_at" in ccols:
                qtime = r[idx]
            is_test_card = (sku_id in mock_sku_ids) or (order_id in mock_order_ids)
            if not is_test_card:
                continue
            is_quarantined = qtime not in (None, "", "0000-00-00 00:00:00")
            if str(status) == "reserved" or is_quarantined:
                occupied += 1
                blockers += 1
                no = order_no_by_id.get(order_id, order_id if order_id is not None else "-")
                qtxt = " quarantined=yes" if is_quarantined else ""
                emit(f"BLOCKER card id={cid} order_id={order_id if order_id is not None else '-'} no={no} status={status}{qtxt}")
        emit(f"TABLE card_secrets mock_occupied={occupied}（reserved 或 quarantined_at 非空视为占用；used/available 不计阻塞）")
else:
    emit("NOT_FOUND table=card_secrets")

# ---- 6) gpt_recharge_tasks（非终态充值任务，退款中 refund_pending 也在其中）----
if table_exists("gpt_recharge_tasks"):
    tcols = columns_of("gpt_recharge_tasks")
    if "status" not in tcols:
        emit("NOT_FOUND column=gpt_recharge_tasks.status")
        scope_unknown = 1
        warnings.append("gpt_recharge_tasks.status 缺失，无法确认充值/退款任务是否终态（fail-closed）")
    else:
        link_col = None
        if "child_order_id" in tcols:
            link_col = "child_order_id"
        elif "parent_order_id" in tcols:
            link_col = "parent_order_id"
        if not link_col:
            emit("NOT_FOUND column=gpt_recharge_tasks.child_order_id/parent_order_id")
            scope_unknown = 1
            warnings.append("gpt_recharge_tasks 订单关联列缺失，无法关联 MOCK001 任务（fail-closed）")
        elif mock_order_ids:
            placeholders = ",".join("?" for _ in mock_order_ids)
            rows = cur.execute(
                f'SELECT id, {link_col}, status FROM gpt_recharge_tasks '
                f'WHERE {link_col} IN ({placeholders})',
                tuple(mock_order_ids),
            ).fetchall()
            dist = {}
            for r in rows:
                dist[str(r[2])] = dist.get(str(r[2]), 0) + 1
            emit(f"TABLE gpt_recharge_tasks mock_test={len(rows)} status_counts={json.dumps(dist, ensure_ascii=False, sort_keys=True)}")
            for tid, oid, status in rows:
                if str(status) not in TASK_TERMINAL:
                    blockers += 1
                    emit(f"BLOCKER gpt_task id={tid} order_id={oid} no={order_no_by_id.get(oid, oid)} status={status}")
        else:
            emit("TABLE gpt_recharge_tasks mock_test=0（无已识别测试订单）")
else:
    emit("NOT_FOUND table=gpt_recharge_tasks")

if warnings:
    for w in warnings:
        emit(f"SCOPE_WARNING {w}")

emit(f"blocker_count={blockers}")
emit(f"scope_unknown={scope_unknown}")
con.close()
PY
}

# 远端 Worker 订单盘点（仅在无本地 DB 且需要时使用）。
# 只解析安全字段 order_no/status，绝不输出 card_key/email/token。
analyze_worker_orders() {
  local admin_url="$1" jwt="$2" cid="$3" csec="$4"
  local auth_args=()
  if [[ -n "$jwt" ]]; then
    auth_args+=(-H "Cf-Access-Jwt-Assertion: $jwt")
  fi
  if [[ -n "$cid" ]]; then
    auth_args+=(-H "CF-Access-Client-Id: $cid")
    auth_args+=(-H "CF-Access-Client-Secret: $csec")
  fi
  local code body_file
  body_file=$(mktemp)
  # 不使用 -f：4xx 也要读错误信封；curl 网络失败时 code=000。
  set +e
  code=$(curl -sS --max-time 30 -o "$body_file" -w '%{http_code}' \
    -H 'Accept: application/json' \
    "${auth_args[@]+"${auth_args[@]}"}" \
    "${admin_url%/}/__admin/api/orders" 2>/dev/null)
  local curl_rc=$?
  set -e
  if [[ $curl_rc -ne 0 || "$code" == "000" ]]; then
    rm -f "$body_file"
    err "无法连接 Worker 管理面查询订单（curl rc=$curl_rc，HTTP $code）。"
    return 4
  fi
  if [[ "$code" != "200" ]]; then
    rm -f "$body_file"
    err "Worker 订单查询失败：HTTP $code（请检查 Access/Service Token、管理 URL 与网络出口）。"
    return 4
  fi
  python3 - "$body_file" <<'PY'
import json, sys
try:
    data = json.load(open(sys.argv[1], encoding="utf-8"))
except Exception:
    print("ERROR worker_orders_response_invalid")
    print("blocker_count=0")
    print("scope_unknown=1")
    sys.exit(0)
orders = data.get("orders") if isinstance(data, dict) else data
if not isinstance(orders, list):
    print("ERROR worker_orders_shape_unexpected")
    print("blocker_count=0")
    print("scope_unknown=1")
    sys.exit(0)
terminal = {"success", "failed"}
known = terminal | {"pending", "processing", "checking", "pending_verification"}
blockers = 0
scope_unknown = 0
for o in orders:
    if not isinstance(o, dict):
        scope_unknown = 1
        print("SCOPE_WARNING worker order entry is not an object")
        continue
    status = str(o.get("status", "") or "").lower()
    no = o.get("order_no", "")
    if not status or status not in known:
        scope_unknown = 1
        print(f"SCOPE_WARNING worker order has missing/unknown status: order_no={no}")
    if status not in terminal:
        blockers += 1
        print(f"BLOCKER worker_order no={no} status={status}")
print(f"TABLE worker_orders total={len(orders)} nonterminal={blockers}")
print(f"blocker_count={blockers}")
print(f"scope_unknown={scope_unknown}")
PY
  rm -f "$body_file"
}

# 从管理 URL 推导同源 Origin（scheme://host[:port]）。
# 允许管理 URL 携带业务前缀/尾斜杠，但绝不保留 userinfo、query 或 fragment。
derive_origin() {
  local url="$1"
  python3 - "$url" <<'PY'
import sys
from urllib.parse import urlparse

try:
    u = urlparse(sys.argv[1])
    if u.scheme not in ("http", "https") or not u.hostname:
        raise ValueError("invalid origin")
    if u.username is not None or u.password is not None:
        raise ValueError("userinfo is forbidden")
    port = u.port
except Exception:
    sys.exit(2)

host = u.hostname
if port and not (1 <= port <= 65535):
    sys.exit(2)
print(f"{u.scheme}://{host}" + (f":{port}" if port else ""))
PY
}

# 显式 --origin 必须是纯来源：不能带路径、查询、片段或 userinfo。
validate_explicit_origin() {
  local url="$1"
  python3 - "$url" <<'PY'
import sys
from urllib.parse import urlparse

try:
    u = urlparse(sys.argv[1])
    if u.scheme not in ("http", "https") or not u.hostname:
        raise ValueError("invalid origin")
    if u.username is not None or u.password is not None:
        raise ValueError("userinfo is forbidden")
    if u.path not in ("", "/") or u.query or u.fragment:
        raise ValueError("origin must not contain path/query/fragment")
    port = u.port
    if port and not (1 <= port <= 65535):
        raise ValueError("invalid port")
except Exception:
    sys.exit(2)

print(f"{u.scheme}://{u.hostname}" + (f":{port}" if port else ""))
PY
}

# 校验强制 reset 的全部前置参数；失败返回 2。
validate_reset_inputs() {
  local fail_msg=""
  if [[ -z "$BACKUP_ID" ]]; then
    fail_msg="强制 reset 必须提供 --backup-id（先完成 Worker 数据备份并记录备份 ID）。"
  elif [[ ${#BACKUP_ID} -gt 128 ]]; then
    fail_msg="--backup-id 长度不能超过 128。"
  elif [[ -z "$ADMIN_URL" ]]; then
    fail_msg="强制 reset 必须提供 --worker-admin-url。"
  elif [[ -z "$ACCESS_JWT" && ( -z "$ACCESS_ID" || -z "$ACCESS_SECRET" ) ]]; then
    fail_msg="强制 reset 必须提供 Access 凭据：--access-jwt，或成对的 --access-client-id/--access-client-secret。"
  elif [[ -n "$ACCESS_ID" && -z "$ACCESS_SECRET" ]] || [[ -n "$ACCESS_SECRET" && -z "$ACCESS_ID" ]]; then
    fail_msg="Service Token 的 Client ID 与 Secret 必须成对提供。"
  fi
  if [[ -n "$fail_msg" ]]; then
    err "$fail_msg"
    return 2
  fi
  return 0
}

# 发起一次受控 reset。调用前必须已通过参数与阻塞闸。
do_worker_reset() {
  local origin="$1"
  local body_file resp_file code
  body_file=$(mktemp)
  resp_file=$(mktemp)
  # 用 Python 生成 JSON，避免 backup_id 中的引号/反斜杠破坏请求体；
  # 不打印请求体（其中不含密钥，但保持最小输出）。
  python3 - "$BACKUP_ID" >"$body_file" <<'PY'
import json, sys
print(json.dumps({"confirm": True, "force": True, "backup_id": sys.argv[1]}, ensure_ascii=False))
PY

  local auth_args=()
  if [[ -n "$ACCESS_JWT" ]]; then
    auth_args+=(-H "Cf-Access-Jwt-Assertion: $ACCESS_JWT")
  fi
  if [[ -n "$ACCESS_ID" ]]; then
    auth_args+=(-H "CF-Access-Client-Id: $ACCESS_ID")
    auth_args+=(-H "CF-Access-Client-Secret: $ACCESS_SECRET")
  fi

  set +e
  code=$(curl -sS --max-time 30 -o "$resp_file" -w '%{http_code}' \
    -X POST "${ADMIN_URL%/}/__admin/api/reset" \
    -H 'Content-Type: application/json' \
    -H "Origin: $origin" \
    -H 'Sec-Fetch-Site: same-origin' \
    "${auth_args[@]+"${auth_args[@]}"}" \
    --data-binary "@$body_file" 2>"$resp_file.curl_err")
  local curl_rc=$?
  set -e
  rm -f "$body_file"

  if [[ $curl_rc -ne 0 || "$code" == "000" ]]; then
    err "reset 请求未能完成（curl rc=$curl_rc，HTTP $code）；请检查网络、Access 策略与 Worker 地址。"
    rm -f "$resp_file" "$resp_file.curl_err"
    return 4
  fi

  if [[ "$code" != "200" ]]; then
    # 仅提取固定错误码/消息；Worker 错误信封不含密钥，且不回显请求头。
    local detail
    detail=$(python3 - "$resp_file" <<'PY'
import json, sys
try:
    data = json.load(open(sys.argv[1], encoding="utf-8"))
    err = data.get("error") if isinstance(data, dict) else None
    if isinstance(err, dict):
        print(f"code={err.get('code')} message={err.get('message')}")
    else:
        print("HTTP_ERROR")
except Exception:
    print("HTTP_ERROR")
PY
)
    err "Worker reset 被拒绝（HTTP $code）：$detail"
    rm -f "$resp_file" "$resp_file.curl_err"
    return 4
  fi

  python3 - "$resp_file" <<'PY'
import json, sys
try:
    data = json.load(open(sys.argv[1], encoding="utf-8"))
except Exception:
    data = {}
counts = data.get("counts") if isinstance(data, dict) else None
if isinstance(counts, dict):
    safe = {k: counts.get(k) for k in ("orders", "cdk_claims", "idempotency_records", "request_logs")}
    print("[cleanup] Worker reset 成功，清除计数：" + json.dumps(safe, ensure_ascii=False, sort_keys=True))
else:
    print("[cleanup] Worker reset 成功（响应未包含计数）。")
PY
  rm -f "$resp_file" "$resp_file.curl_err"
  return 0
}

# ===========================================================================
# 主流程
# ===========================================================================
# 管理面路径固定在源站根（/__admin/api/*）；若误传带 /api/v1 等业务前缀的
# URL，先剥离 path/query，避免拼出 /api/v1/__admin/...。URL 可能被误嵌凭据，
# 错误信息只给通用提示，不回显完整地址。
if [[ -n "$ORIGIN_OVERRIDE" ]]; then
  if ! ORIGIN_OVERRIDE=$(validate_explicit_origin "$ORIGIN_OVERRIDE" 2>/dev/null); then
    err "无法解析 --origin：仅接受 http(s)://host[:port]，不能包含路径、查询、片段或用户名/密码。"
    exit 2
  fi
fi

if [[ -n "$ADMIN_URL" ]]; then
  if ! ADMIN_ORIGIN=$(derive_origin "$ADMIN_URL" 2>/dev/null); then
    err "无法解析 --worker-admin-url：需要合法 http(s) 源（scheme://host[:port]），且不要在 URL 中内嵌密钥。"
    exit 2
  fi
  ADMIN_URL="$ADMIN_ORIGIN"
fi

BLOCKER_COUNT=0
# 没有完整本地扫描时，范围默认未知；只有 Python 明确输出 scope_unknown=0，
# 或后续拿到完整且可解析的 Worker 远端订单清单，才能解除。
SCOPE_UNKNOWN=1
REMOTE_RAN=0
REMOTE_UNKNOWN=1
REPORT_FILE=""

if [[ -n "$DB_PATH" ]]; then
  REPORT_FILE=$(mktemp)
  analyze_sqlite "$DB_PATH" | tee "$REPORT_FILE"
  BLOCKER_COUNT=$(sed -n 's/^blocker_count=\([0-9][0-9]*\)$/\1/p' "$REPORT_FILE" | tail -1)
  SCOPE_UNKNOWN=$(sed -n 's/^scope_unknown=\([01]\)$/\1/p' "$REPORT_FILE" | tail -1)
  BLOCKER_COUNT=${BLOCKER_COUNT:-0}
  # 任何无法解析完整范围的本地扫描都保持 fail-closed（初始值为 1）。
  SCOPE_UNKNOWN=${SCOPE_UNKNOWN:-1}
  rm -f "$REPORT_FILE"
else
  log "未提供可读取的本地 SQLite（--db/--config）。"
  warn "Go payments/refunds/cards/tasks were NOT verified; pass --db for full Go-side precondition inventory."
  warn "未传 --db 时仅能核对 Worker 订单；生产强制 reset 建议显式传 --db，完成 Go 侧支付/退款/卡密/充值任务盘点。"
fi

# 远端只读盘点：没有本地 DB，或本地库缺少关键表/快照列导致范围未知时，
# 用 Worker 管理面订单查询作为补充/兜底。默认 dry-run 也允许只读查询；
# 但绝不发起 POST。强制 reset 前若存在远端非终态订单，同样阻断。
NEED_REMOTE=0
if [[ -n "$ADMIN_URL" ]] && { [[ -z "$DB_PATH" ]] || [[ "$SCOPE_UNKNOWN" -eq 1 ]]; }; then
  NEED_REMOTE=1
fi
if [[ "$NEED_REMOTE" -eq 1 ]]; then
  if [[ -n "$ACCESS_JWT" || ( -n "$ACCESS_ID" && -n "$ACCESS_SECRET" ) ]]; then
    REMOTE_FILE=$(mktemp)
    if analyze_worker_orders "$ADMIN_URL" "$ACCESS_JWT" "$ACCESS_ID" "$ACCESS_SECRET" 2>&1 | tee "$REMOTE_FILE"; then
      remote_blockers=$(sed -n 's/^blocker_count=\([0-9][0-9]*\)$/\1/p' "$REMOTE_FILE" | tail -1)
      remote_unknown=$(sed -n 's/^scope_unknown=\([01]\)$/\1/p' "$REMOTE_FILE" | tail -1)
      BLOCKER_COUNT=$((BLOCKER_COUNT + ${remote_blockers:-0}))
      REMOTE_RAN=1
      REMOTE_UNKNOWN=${remote_unknown:-1}
    else
      rc=$?
      rm -f "$REMOTE_FILE"
      exit "$rc"
    fi
    rm -f "$REMOTE_FILE"
  else
    warn "未提供 Access 凭据，跳过 Worker 只读订单查询；强制 reset 时仍会要求凭据，且无法用远端盘点兜底未知范围。"
  fi
fi

# 本地与远端任一来源成功确认“无未完成订单、范围明确”，即可认为盘点完成；
# 本地缺表但远端订单清单可解析（scope_unknown=0）时，以远端结论解除范围未知。
EFFECTIVE_UNKNOWN="$SCOPE_UNKNOWN"
if [[ "$REMOTE_RAN" -eq 1 && "$REMOTE_UNKNOWN" -eq 0 ]]; then
  EFFECTIVE_UNKNOWN=0
fi

# 未显式 force：永远 dry-run，不发起任何 reset POST。
if [[ "$FORCE_RESET" -ne 1 ]]; then
  if [[ "$BLOCKER_COUNT" -gt 0 ]]; then
    log "dry-run 完成：发现 ${BLOCKER_COUNT} 个未完成前置。请先处理这些订单/支付/卡密/任务后再执行强制 reset。"
  else
    log "dry-run 完成：未发现未终态的 MOCK001 测试前置（或无法盘点；见上方警告）。"
  fi
  if [[ "$EFFECTIVE_UNKNOWN" -ne 0 ]]; then
    warn "测试范围存在无法确认的情况（本地 scope_unknown=${SCOPE_UNKNOWN}，远端确认=${REMOTE_RAN}）。强制 reset 会被拒绝，请先补齐数据库/SKU 快照或提供可用的 Worker 远端盘点。"
  fi
  log "本次为只读演练，未调用 Worker reset。确认备份与前置终态后，追加 --force-reset-worker 与 --backup-id。"
  exit 0
fi

# 强制 reset 的安全闸：参数齐备 + 无阻塞 + 范围可确认。
validate_reset_inputs
ORIGIN="$ORIGIN_OVERRIDE"
if [[ -z "$ORIGIN" ]]; then
  ORIGIN=$(derive_origin "$ADMIN_URL") || die_usage "无法从 --worker-admin-url 推导 Origin，请用 --origin 显式指定。"
fi

if [[ "$BLOCKER_COUNT" -gt 0 ]]; then
  err "拒绝强制 reset：仍有 ${BLOCKER_COUNT} 个未完成的 MOCK001 前置（见上方 BLOCKER 行）。"
  err "请先让订单/支付/任务进入终态、释放或隔离占用卡密；不要在有在途测试单时清空 Worker。"
  exit 3
fi
if [[ "$EFFECTIVE_UNKNOWN" -ne 0 ]]; then
  # 本地 SQLite 缺表/快照列，且没有成功的 Worker 远端订单清单兜底时，
  # 无法确认是否存在在途测试单；fail-closed，禁止带 force 清空幂等记录。
  err "拒绝强制 reset：无法确认测试订单范围（本地盘点不完整，且 Worker 远端订单查询未成功确认）。"
  err "请补齐只读数据库/快照列，或提供可用的 Worker Access 凭据与管理地址后重试；不要删除 Go 审计数据。"
  exit 3
fi

log "前置检查通过，准备调用 Worker 管理面 reset（confirm=true, force=true）。"
do_worker_reset "$ORIGIN"
log "完成。请按 runbook 继续：保留审计/备份、核对 Worker 配置已重置为默认 manual 场景，并在 7 天清理窗口后停用测试通道。"
exit 0

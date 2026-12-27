#!/usr/bin/env bash
# 生产验收矩阵（T21）结果核对门禁。
#
# 正常路径：
#   1. 硬校验真实 PostgreSQL / Redis 环境变量（缺失直接失败，不回退 SQLite / 内存库）；
#   2. 运行 `go test -count=1 -json -tags acceptance ./internal/app/httpserver/integrationtest/
#      -run '^TestAcceptanceMatrix$'`，原始 JSON 落盘（--json-out，缺省临时文件）；
#   3. 解析该包的 go test JSON 事件，核对父测试与 12 个直属子测试恰好各运行并通过一次，
#      无 fail / skip / 额外子测试 / 解析错误 / 包失败。
#
# 离线判定（CI 自测用）：`--judge <事件文件>` 只做第 3 步解析判定，不跑 go test、不要求
# PG / Redis。解析与判定全部基于 go test -json 事件行，可在无 Go、无数据库的环境运行。
#
# 退出码：0 通过；2 环境 / 参数缺失；1 判定失败（含 go test 非零退出、漏项、重复、
# skip、fail、额外子测试、JSON 截断或解析错误、包结果非 ok）。
set -Eeuo pipefail

readonly PARENT_TEST="TestAcceptanceMatrix"
# go test -json 的 Package 字段是完整导入路径，用结尾片段匹配，兼容 ./ 相对路径形式。
readonly TEST_PACKAGE_REL="internal/app/httpserver/integrationtest"

# 12 个直属子测试名，逐字顺序固定（与 acceptance_matrix_test.go 一致）。
readonly EXPECTED_CHILDREN=(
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

json_out=""
judge_only=""
check_env_only="false"

die() {
  local code="$1"
  shift
  printf 'acceptance matrix: %s\n' "$*" >&2
  exit "$code"
}

usage() {
  sed -n '2,16p' "$0" >&2
  exit 2
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --json-out)
        json_out="${2:-}"
        shift 2
        ;;
      --judge)
        judge_only="${2:-}"
        shift 2
        ;;
      --check-env)
        check_env_only="true"
        shift
        ;;
      -h | --help)
        usage
        ;;
      *)
        die 2 "未知参数：$1"
        ;;
    esac
  done
}

# check_env 硬校验隔离双库夹具；只报 ready / missing，绝不回显连接串（沿用 fixturePresence 纪律）。
check_env() {
  local pg="${GPT_RECHARGE_TEST_PG_DSN:-}"
  local redis="${GPT_RECHARGE_TEST_REDIS_ADDR:-}"
  local missing=()
  [[ -n "$pg" ]] || missing+=("GPT_RECHARGE_TEST_PG_DSN")
  [[ -n "$redis" ]] || missing+=("GPT_RECHARGE_TEST_REDIS_ADDR")
  if [[ ${#missing[@]} -gt 0 ]]; then
    die 2 "验收夹具缺失（${missing[*]}）：必须注入真实 PostgreSQL DSN 与 Redis 地址，禁止回退 SQLite / 内存库"
  fi
  # DSN 必须指向专用隔离库 dujiao_t21，防止误连其它在跑的库。
  case "$pg" in
    *"dujiao_t21"*) ;;
    *) die 2 "PG DSN 必须指向隔离库 dujiao_t21，当前夹具指向其它库（已拒绝）" ;;
  esac
}

# expected_child_list 输出 jq 可用的名字数组字面量。
expected_child_json() {
  local joined=""
  for name in "${EXPECTED_CHILDREN[@]}"; do
    joined+="\"$name\","
  done
  printf '[%s]' "${joined%,}"
}

# judge_file 解析 go test -json 事件文件并按门禁规则判定。
# 输入：事件文件路径。判定失败时 die 1 并打印具体违规项。
judge_file() {
  local file="$1"
  [[ -n "$file" ]] || die 1 "未提供判定事件文件"
  [[ -f "$file" ]] || die 1 "事件文件不存在：$file"
  [[ -s "$file" ]] || die 1 "go test 输出为空：没有任何 TestAcceptanceMatrix 事件"

  local verdict
  verdict="$(judge_events "$file")" || die 1 "$verdict"

  local problems
  problems="$(printf '%s' "$verdict" | jq -r '.problems | join("；")')"
  if [[ "$(printf '%s' "$verdict" | jq -r '.ok')" != "true" || -n "$problems" ]]; then
    die 1 "验收矩阵未通过：${problems:-详见事件文件}"
  fi
  printf 'acceptance matrix: 12/12 直属子测试全部通过，父测试通过，包结果 ok\n'
}

# judge_events 是可注入输入的纯判定子例程：读事件文件，输出 verdict JSON（ok/problems/明细）。
# 非零退出表示 JSON 被截断或解析失败；明细违规由 judge_file 进一步判失败。
judge_events() {
  local file="$1"
  local expected
  expected="$(expected_child_json)"

  # 逐行解析：任何一行不是合法 JSON 即视为输出被截断 / 损坏。
  local line=0
  while IFS= read -r event_line || [[ -n "$event_line" ]]; do
    line=$((line + 1))
    [[ -n "$event_line" ]] || continue
    if ! printf '%s' "$event_line" | jq -e . >/dev/null 2>&1; then
      printf '{"ok":false,"problems":["第 %d 行不是合法 JSON（输出被截断或损坏）"]}' "$line"
      return 1
    fi
  done <"$file"

  jq -c -s \
    --arg parent "$PARENT_TEST" \
    --argjson expected "$expected" \
    --arg pkg "$TEST_PACKAGE_REL" '
    def counted: . == "run" or . == "pass" or . == "fail" or . == "skip";
    def bucket: {run:0, pass:0, fail:0, skip:0};
    {
      parent: bucket,
      children: (reduce $expected[] as $n ({}; .[$n] = bucket)),
      extras: [],
      pkg: null
    } as $acc |
    reduce .[] as $e ($acc;
      if ($e.Test // "") == "" then
        if ($e.Package // "" | rtrimstr("/")) | endswith($pkg) then .pkg = ($e.Action // .pkg) else . end
      else
        $e.Test as $t |
        if $t == $parent then
          if ($e.Action | counted) then .parent[$e.Action] = (.parent[$e.Action] + 1) else . end
        else
          ($t | split("/")) as $parts |
          if ($parts | length) == 2 and $parts[0] == $parent then
            $parts[1] as $child |
            if ($expected | index($child)) != null then
              if ($e.Action | counted) then
                .children[$child][$e.Action] = (.children[$child][$e.Action] + 1)
              else . end
            else
              if (.extras | index($child)) == null then .extras += [$child] else . end
            end
          else . end
        end
      end
    )
    | . as $v |
    ($expected | map(. as $n | $v.children[$n] as $c |
      if ($c.run != 1 or $c.pass != 1 or $c.fail != 0 or $c.skip != 0) then
        "\($n): run=\($c.run) pass=\($c.pass) fail=\($c.fail) skip=\($c.skip)"
      else empty end)) as $childProblems |
    [
      (if ($v.parent.run != 1 or $v.parent.pass != 1 or $v.parent.fail != 0 or $v.parent.skip != 0) then
        "父测试 \( $parent ): run=\($v.parent.run) pass=\($v.parent.pass) fail=\($v.parent.fail) skip=\($v.parent.skip)"
      else empty end),
      (if ($v.pkg // "") != "pass" then "包结果非 ok：" + ($v.pkg // "missing") else empty end),
      ($v.extras | if length > 0 then "额外直属子测试: \(join(", "))" else empty end),
      $childProblems[]
    ] as $problems |
    {ok: ($problems | length == 0), problems: $problems, detail: $v}
  ' "$file"
}

main() {
  parse_args "$@"

  if [[ "$check_env_only" == "true" ]]; then
    check_env
    return 0
  fi

  if [[ -n "$judge_only" ]]; then
    judge_file "$judge_only"
    return 0
  fi

  check_env

  if [[ -z "$json_out" ]]; then
    json_out="$(mktemp -t acceptance-matrix.XXXXXX.json)"
  fi

  # 保留原命令退出码：go test 失败时最终必须非零；JSON 仍落盘供事后核对。
  set +e
  go test -count=1 -json -tags acceptance ./internal/app/httpserver/integrationtest/ \
    -run "^${PARENT_TEST}\$" >"$json_out"
  go_rc=$?
  set -e

  judge_file "$json_out"

  if [[ "$go_rc" -ne 0 ]]; then
    die 1 "go test 退出码 $go_rc（原始 JSON：$json_out）"
  fi
}

main "$@"

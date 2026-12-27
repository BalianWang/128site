# GPT 充值 Task 21 生产验收矩阵执行记录

> 适用范围：`feat/gpt-recharge-session` 分支，Task 21（真实 PostgreSQL + Redis 上的 12 项资金 / 状态不变量验收）。
> 本记录不含任何 token / session 原文、完整邮箱、卡密、上游响应体或 DSN 口令；连接串只记录主机 / 端口 / 库名。

## BASE / HEAD

- BASE：`184b2e62`（fix(gptrecharge): 熔断键禁止通用设置接口直写，T20-I1）
- HEAD（Round 2 代码提交点）：`7f542af9`；本记录文档紧随其后提交
- 分支：`feat/gpt-recharge-session`
- 执行时间：2026-12-27（Asia/Shanghai），本机 darwin/arm64，Go 1.26.5
- Round 2 复审：`Request Changes`（0 Critical / 2 Important / 9 Minor），本轮闭环 I-1、I-2。

## COMMITS（BASE..HEAD）

| 提交 | 内容 |
| --- | --- |
| `caf91a09` | test(gptrecharge): Task 21 生产验收矩阵 12 项（真实 PG + Redis） |
| `1f0d065d` | feat(gptrecharge): Task 21 验收矩阵结果核对门禁与离线自测 |
| `ac81dac9` | ci(gptrecharge): Task 21 门禁脚本纳入 installer 作业（bash -n / shellcheck / 自测） |
| `d33a0d7b` | docs(gptrecharge): Task 21 生产验收矩阵执行记录（12 项证据表 + 门禁自测矩阵） |
| `6424d814` | docs(gptrecharge): 验收矩阵记录耗时对齐 committed-tree 最终运行 |
| `a894cef3` | fix(settings): Mutate 原子 upsert + 行锁，消除并发首写丢计数（I-1） |
| `7f542af9` | test(gptrecharge): #09 去 Open 预热直测并发首写；#12 断言协调器未注入构造期 panic（I-1/I-2） |

## FILES

- `internal/app/httpserver/integrationtest/acceptance_matrix_test.go`（`//go:build acceptance`，package `integrationtest`）
- `internal/modules/settings/infrastructure/gormstore/store.go`（Round 2：Mutate 原子 upsert 修复）
- `internal/modules/settings/infrastructure/gormstore/store_test.go`（Round 2：Mutate 并发累加 / 回滚用例）
- `scripts/verify-acceptance-matrix.sh`（结果核对门禁）
- `scripts/tests/verify-acceptance-matrix_test.sh`（门禁离线自测）
- `.github/workflows/ci.yml`（installer 作业纳入 bash -n / shellcheck / 自测）
- 本记录：`docs/ops/gpt-recharge-acceptance-matrix.md`

## 环境（真实双库，隔离夹具）

- PostgreSQL 16.16：`127.0.0.1:55432`，专用隔离库 `dujiao_t21`（owner `dujiao`），容器 `128plus-staging-postgres-1`（`postgres:16-alpine`）。
- Redis 7.4.12：`127.0.0.1:56379`，容器 `128plus-staging-redis-1`（`redis:7-alpine`，无密码）。
- 未使用 5432/6379（属其它在跑生产栈）；未在既有 `dujiao` 库内造数据。每子测试在 `dujiao_t21` 内占用独立 schema（`flow_<n>`）。
- 环境变量：`GPT_RECHARGE_TEST_PG_DSN`（必须含 `dujiao_t21`，且必须带 `password=`——缺口令时 libpq 会退回无密码认证并以 `password authentication failed` 失败，不是「库不存在」）、`GPT_RECHARGE_TEST_REDIS_ADDR`。任一为空或 DSN 未指向隔离库，父测试直接 `t.Fatalf`，不回退 SQLite / 内存库，不 `t.Skip`。

## TESTS（逐字命令）

门禁主路径（保留原命令退出码，原始 JSON 落盘）：

```bash
# 口令只从环境变量取，不要写进命令历史或本文件（历史坑：旧示例缺 password=，照抄必认证失败）
: "${GPT_RECHARGE_PG_PASSWORD:?请先 export GPT_RECHARGE_PG_PASSWORD=<dujiao 口令>}"
export GPT_RECHARGE_TEST_PG_DSN="host=127.0.0.1 port=55432 user=dujiao password=${GPT_RECHARGE_PG_PASSWORD} dbname=dujiao_t21 sslmode=disable"
export GPT_RECHARGE_TEST_REDIS_ADDR="127.0.0.1:56379"
bash scripts/verify-acceptance-matrix.sh --json-out /tmp/acc_fix.json
```

门禁内部执行的测试命令：

```bash
go test -count=1 -json -tags acceptance ./internal/app/httpserver/integrationtest/ -run '^TestAcceptanceMatrix$'
```

离线自测（不依赖 PG / Go，样本直接喂给判定子命令）：

```bash
bash scripts/tests/verify-acceptance-matrix_test.sh
```

## RED（返工记录）

首轮在真实 PG 上暴露出以下问题：

1. 并发核销 / 归属链路：种子支付的网关单号必须与已落收款行一致；缺 `merchant_id` / `epay_version` 快照会被渠道身份核对拒绝。已按既有 flow 夹具补齐快照字段。
2. 核销回包必须携带与受理快照一致的 `Email`，否则命中 `result_email_mismatch` 转人工。已补受控买家邮箱。
3. 裁决 / 退款链路：种子成功支付的 `GatewayOrderNo` 必须等于收款行 `GatewayOrderNo`，否则实收身份核对拒绝（`refund proof invalid`）。
4. 损坏 JSON 分组：需先落初始化行再改写为损坏值，否则读不到行被当作默认关闭。

### Round 2 复审 Important（I-1 / I-2）与变异自证

**I-1 `settings.Mutate` 非原子 upsert 丢计数（根因已修，不再用预热掩盖）**

- 旧实现：事务内先 `SELECT … FOR UPDATE`，未命中行后分支 `tx.Create`；并发首写撞主键冲突，本次读改写整体丢弃，计数丢失。复审竞态实验（无预热、5 并发 `Trip`、3 波）实测 streak = `5 / 5 / 1`。
- 修复：`internal/modules/settings/infrastructure/gormstore/store.go` `Mutate` 在事务内先 `INSERT … ON CONFLICT (key) DO NOTHING`（`clause.OnConflict{DoNothing: true}`，PG 与 SQLite 均支持）占位，再 `SELECT … FOR UPDATE` 锁行，最后执行 `fn`；`fn` 报错整体回滚。`fn` 与 `found` 语义不变，此路径拿到的是「已确保存在」的行。
- 变异 RED 证据（临时还原旧 `First→Create` 写法，PG 隔离库、20 并发累加同一键、先清键）：用例 `TestMutateConcurrentIncrementNoPreWarm` 转红，rc=1，断言报
  `ERROR: duplicate key value violates unique constraint "settings_pkey" (SQLSTATE 23505)`；还原修复后再跑该用例 PG / SQLite 两条路径均通过。
- 验收 #09 已**去掉 `Open()` 预热**：5 并发 `Trip("40022")` 在无预热首写下直接断言 `streak[40022]==5` 且 `open==true`。

**I-2 「目录门禁未注入」未被真实覆盖（口径：启动期 fail-closed）**

- `NewReconcileService` 构造器对 `Coordinator` 做 `requireNonNil` 硬校验，缺省即构造期 panic；未把 panic 改造成运行时哨兵（避免掩盖装配错误）。
- 推理链：协调器未注入 = 服务在装配阶段就无法构造，进程不可能起来；目录、下单、支付三个入口都由该服务的 `ReadyForSale` 闸门放行，构造不成立则三入口不可能被打开。`ReadyForSale` 里的 nil 协调器分支是防御性死代码，不在运行期承担兜底。
- #12 显式断言：`NewReconcileService` 缺 Coordinator 时 panic（`recover` 捕获），panic 信息包含 `coordinator`，且不含 `127.0.0.1` / `password` / `dsn`。保留「闸门关闭替身 → `ErrSaleDisabled`」的副作用断言，与「未注入」区分。
- panic 信息来源（`application/deps.go`）：`gpt recharge: coordinator is nil`，不含地址 / 凭据 / 连接串。

## GREEN（最终结论）

门禁判定：`12/12 直属子测试全部通过，父测试通过，包结果 ok`，门禁退出码 0。

### 12 项逐项证据表

| # | 场景 | 断言要点 | 实际断言 | 耗时(s) | 证据位置 | 覆盖用户点名项 |
| --- | --- | --- | --- | --- | --- | --- |
| 01 | `callback_concurrency` | 20 并发同笔回调，归属只落一条、成功支付只记一笔、任务推进到 awaiting_auth、不交付、卡仍预留 | 归属收款行=1，成功支付=1，状态 awaiting_auth，交付=0，预留卡 1 张 reserved | 3.53 | `acceptance_matrix_test.go` `01_callback_concurrency`；`/tmp/acc_fix.json` | — |
| 02 | `crash_recovery` | 进程重启后任务状态、归属收款行、预留卡可从持久层恢复；二次句柄不重算、不交付 | 两个全新仓储句柄读到同一 queued 任务与归属收款行，交付=0，预留卡 reserved | 12.39 | `02_crash_recovery`；`/tmp/acc_fix.json` | 迁移幂等校验见下 |
| 03 | `response_lost` | 外呼结果不确定 → 冻结 manual_review，外呼只一次，不交付、不退款、卡仍预留 | manual_review，交付=0，`createCount=1`，无退款请求号，预留卡 reserved | 6.22 | `03_response_lost`；`/tmp/acc_fix.json` | — |
| 04 | `settlement_recovery` | 首次核销落账一条；重复回包被 CAS / 终态拒收，不二次核销、不二次交付 | 交付=1，卡 consumed once；重放被拒（CAS 冲突或终态），交付仍=1 | 4.78 | `04_settlement_recovery`；`/tmp/acc_fix.json` | — |
| 05 | `decision_exclusivity` | 可裁决失败冻结登记裁决；并发认领同一收款行只成功一次；非白名单原因不可裁决 | 认领 1 胜 1 拒；白名单：`upstream_unknown`、`session_expired` 拒绝，`business_rejected`/`card_unusable`/`protocol` 放行 | 1.26 | `05_decision_exclusivity`；`/tmp/acc_fix.json` | T12 退款认领 CAS + 白名单 |
| 06 | `refund_idempotency` | 认领后重复认领被拒；重复确认幂等；退款账本只写一条；任务关闭 | 二次认领 `ErrRefundAlreadyPending`；两次确认均幂等返回；退款账本=1，任务 closed | 1.45 | `06_refund_idempotency`；`/tmp/acc_fix.json` | T12 退款认领 CAS |
| 07 | `inventory_evidence` | 未耗预留卡退款后释放回池一次；隔离卡不回池、保留隔离标记 | 场景 A 卡 released 为 available 且解绑；场景 B 卡仍 reserved 且保留 quarantine 标记 | 1.13 | `07_inventory_evidence`；`/tmp/acc_fix.json` | — |
| 08 | `auto_verification` | 并发两 goroutine 满足六条件只核销一次、交付一条、库存消费一次；未确认 / 待核验 / 关注态不交付 | 1 胜 1 冲突，交付=1，卡 used；3 个变体交付均=0 | 8.02 | `08_auto_verification`；`/tmp/acc_fix.json` | T14 六条件并发核销 |
| 09 | `breaker_recovery` | 无预热并发 5 次 40022 点亮；新实例仍 open；清计数不解闸；40012/5xx 阈值 5；42902 单次只告警；损坏 JSON fail-closed；人工恢复才解闸 | 无预热并发 Trip，`streak[40022]==5` 且 `open==true`；新实例仍 open；其余分组断言见下条明细；各组独立 schema 隔离 | 13.93 | `09_breaker_recovery`；`/tmp/acc_fix.json` | T20 熔断阈值 / fail-closed / 人工恢复；I-1 首写竞态 |
| 10 | `legacy_link_payment` | 总开关关闭下，旧链接收款回调仍归属并推进，不产生新外呼 | 归属=1，任务 awaiting_auth，交付=0 | 3.78 | `10_legacy_link_payment`；`/tmp/acc_fix.json` | — |
| 11 | `overdue_todo` | 付款满 3h 且时间列很新 → 进待办与告警；未满 3h 即便 `updated_at` 很旧也不触发；不迁移 / 冻结任务 | A 列入待办并告警，B 不列入；A 仍 awaiting_auth | 1.92 | `11_overdue_todo`；`/tmp/acc_fix.json` | T15-M4 `paid_at` SQL 窗口 |
| 12 | `runtime_dependencies` | 授权缺失、协调器未注入、闸门关闭、Redis 故障、心跳过期分别拒绝；真实 Redis 心跳新鲜放行；既有归属收款仍可查 | 未注入 panic（启动期 fail-closed，信息不含凭据）；闸门替身 `ErrSaleDisabled`；4 类故障命中对应停售错误；真实 Redis 心跳新鲜放行；既有归属收款行可查 | 5.90 | `12_runtime_dependencies`；`/tmp/acc_fix.json` | I-2 协调器未注入 |

### 用户点名项明细

**T15-M4（#11，SQL 窗口基准为 `orders.paid_at`，不读任务 `updated_at`）**

实际执行查询（`internal/modules/gptrecharge/infrastructure/gormstore/reconcile.go` `ListAwaitingAuthPaidBefore`）：

```sql
SELECT t.id AS task_id, t.parent_order_id AS parent_order_id, t.attempt_no AS attempt_no, o.paid_at AS paid_at
FROM gpt_recharge_tasks AS t
JOIN orders AS o ON o.id = t.parent_order_id AND o.deleted_at IS NULL
WHERE t.deleted_at IS NULL AND t.id > $1
  AND t.status = 'awaiting_auth' AND t.parent_order_id IS NOT NULL
  AND o.paid_at IS NOT NULL AND o.paid_at <= $2
ORDER BY t.id ASC LIMIT $3;
```

- 用例 A：`paid_at` = now - 4h，`updated_at / created_at / next_action_at` 均为 now → 命中待办，产出 `awaiting_auth_overdue` 告警。
- 用例 B：`paid_at` = now - 1h，`updated_at / created_at` = now - 4h → 不命中（窗口只比对 `paid_at`，不读任务时间列）。
- 行数断言：A 命中、B 不命中；任务状态保持 `awaiting_auth`，未被冻结 / 迁移 / 释放。

**T14 六条件并发核销（#08）**：两个 goroutine 同时对同一任务触发核销，仅一个赢得 CAS，交付一条、库存只消费一次；其余三个变体（支付未确认、关注态、待核验）交付均为 0。

**T12 退款认领 CAS 与白名单（#05 / #06）**：并发认领同一收款行仅一次成功，失败方为 `ErrRefundAlreadyPending`，无残留在途请求号；白名单仅放行 `failure_business_rejected` / `failure_card_unusable` / `failure_protocol`，`failure_session_expired`、`upstream_unknown` 拒绝。

**T20 熔断（#09）**：

- 无预热（熔断行此前不存在）并发 5 次 `40022`，经 Mutate 原子 upsert 首写 + 行锁，计数不丢并点亮；新实例（新 `Breaker`，同一 settings 行）仍读到 open；`ClearAllStreaks` 不解闸。
- `40012` 与 `upstream_5xx` 阈值同为 5：4 次不点，第 5 次点亮。
- `42902` 单次只告警（`submit_throttle_42902`），不点熔断。
- 损坏 JSON 行：`Status()` 与 `Open()` 均返回 `ErrSaleBreakerUnavailable`（fail-closed）。
- 授权人工 `Recover` 后解闸，`Open()` 放行新售。

**会话掩码列迁移幂等（#02 / #12）**：在隔离 PG schema 上调用迁移注册表入口 `migrations.AutoMigrate()`，断言 `gpt_recharge_sessions.email_masked` / `account_masked` 列存在；插入一条会话后再跑一次完整迁移，校验不报错、会话行不丢失、掩码值保留。

## 门禁脚本自测矩阵

`scripts/tests/verify-acceptance-matrix_test.sh` 在无 PG / 无 Go 环境下用构造样本驱动离线判定子命令。

| # | 样本类别 | 预期退出码 | 实测退出码 |
| --- | --- | --- | --- |
| 1 | 缺 PG/Redis 夹具（`--check-env`） | 2 | 2 |
| 2 | 夹具齐备（`--check-env`） | 0 | 0 |
| 3 | DSN 未指向 `dujiao_t21` | 2 | 2 |
| 4 | 空输出 | 1 | 1 |
| 5 | 漏一项（缺 `03_response_lost`） | 1 | 1 |
| 6 | 重复一项（`07_inventory_evidence` 两轮 run/pass） | 1 | 1 |
| 7 | 某项 skip（`05_decision_exclusivity`） | 1 | 1 |
| 8 | 截断 JSON（末行未闭合） | 1 | 1 |
| 9 | 完整通过样本 | 0 | 0 |
| 10 | 额外直属子测试（`99_unexpected`） | 1 | 1 |
| 11 | 父测试 fail | 1 | 1 |
| 12 | 包结果非 ok | 1 | 1 |

自测结果：12 passed, 0 failed。

## GATES（本轮全量门禁）

| 门禁 | 命令 | 结果 |
| --- | --- | --- |
| 构建 | `env -u DYLD_LIBRARY_PATH go build ./...` | 通过 |
| vet（全量） | `env -u DYLD_LIBRARY_PATH go vet ./...` | 通过 |
| 格式 | `gofmt -l internal cmd` | 空 |
| 常规单测（无 acceptance tag） | `env -u DYLD_LIBRARY_PATH go test -count=1 ./internal/...` | 通过（RC=0） |
| 架构门禁 | `env -u DYLD_LIBRARY_PATH go test -count=1 ./internal/architecture/...` | 通过 |
| settings Mutate 层用例 | `env -u DYLD_LIBRARY_PATH go test -count=1 ./internal/modules/settings/infrastructure/gormstore/...`（无 env 走 SQLite；注入 PG DSN 走 PG） | 通过（RC=0） |
| 验收矩阵（真实 PG+Redis） | `bash scripts/verify-acceptance-matrix.sh --json-out /tmp/acc_fix.json` | 12/12 通过，RC=0 |
| 门禁离线自测 | `bash scripts/tests/verify-acceptance-matrix_test.sh` | 12 passed, 0 failed |

CI：`installer` 作业已纳入两个门禁脚本的 `bash -n`、`shellcheck -x -S warning` 与自测步骤；`api` 作业的常规 `go test ./...` 不带 acceptance tag，不依赖 PG/Redis。

## DEVIATIONS（与计划的偏差及理由）

1. **协调器未注入（I-2，已按启动期 fail-closed 口径覆盖）**：`NewReconcileService` 构造器对 `Coordinator` 做 `requireNonNil` 硬校验，缺省即 panic，进程不可能在缺协调器状态下起来；未把 panic 改造成运行时哨兵。#12 显式断言构造期 panic 且信息不含凭据；「闸门关闭」是另一个已注入但开关为关的状态，由 `ErrSaleDisabled` 用例独立覆盖。
2. **迁移入口全局句柄**：`migrations.AutoMigrate()` 绑定全局 `gormdb.DB`；验收在隔离 schema 上临时替换该全局句柄、跑完即还原，未改动生产迁移入口签名。
3. **重放拒收口径**：#04 重复回包在 CAS 冲突与终态已推进两种情况下都拒收；测试接受 `ErrSettleConflict` 或 `ErrPollNotReady`，断言口径为“不二次核销 / 不二次交付”。
4. **熔断首写（I-1，根因已修，无需预热）**：Mutate 已改为事务内原子 upsert（`ON CONFLICT DO NOTHING`）+ 行锁，首写不再有主键冲突窗口；#09 去掉 `Open()` 预热，直接在无预热首写下并发 `Trip`，不再依赖调用顺序保证计数。

## OPEN（已知未覆盖 / 观察项，不在本轮修复）

- **前端预存在失败**：`frontend/admin` 有 15 个 `localStorage.clear is not a function` 失败（12 + 3），非本期引入，BASE 已复跑确认；本矩阵不覆盖前端。
- **T15 观察项**：`status=x&overdue=1` 矛盾组合返回空；告警无冷却 / 去重；已冻结 `awaiting_auth` 单仍每轮告警。Task 21 不要求修，如实记录。
- **T16b 旧授权链**：`challenge / preview-grant / confirm-grant / change-account` 已删，路由守门用例 `TestStorefrontRoutesDropLegacyGrantChain` 覆盖；本矩阵不重复验证。
- **PRD R5 与 F03**：正文“超时同键重试”与 F03“未知不重发”冲突，用户未授权改动；当前按 v1.4 §18“未知不重发”实现。
- 本矩阵不包含真实上游外呼、真实签名密钥、生产 Redis 持久化与多实例并发部署；以上属部署 / 联调范畴。
- **Round 2 Minor（M-1..M-9，本轮不修，留待后续任务）**：#04 重放拒收错误口径偏宽；#07 隔离 / 无响应未走失败分类；#05/#06/#10 部分边界不变量（普通备注、旧裁决失效、后到冲正、收据冲突、渠道结果未知、无新增外呼、原单查询 / 退款不受停售影响）未覆盖；#12 目录 / 下单 / 支付零副作用未在矩阵内自证；迁移全局句柄替换的并发安全性；分层防御下单层摘除不变红（M-8）；耗时受负载影响不作为稳定基线。

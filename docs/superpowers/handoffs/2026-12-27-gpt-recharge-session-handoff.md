# 交接：CDK + 买家会话充值链路（21/21 完成）

日期：2026-12-27　分支：`feat/gpt-recharge-session`　Base：`df89d90d`（＝线上 `dujiao-next:df89d90d`）

## 1. 一句话结论

spec v1.4 / plan v1.4 的 **T1–T21 全部 21 项已实现、逐项独立复审通过**（另含计划外清理 T16b），并通过**整支分支跨任务终审**（2 项 Important 已修复并复核闭环）。整支分支共 **49 个提交**、**最终 HEAD `e9e0c8cc`**。所有门禁在最终 HEAD 上全绿，T21 的 12 项生产验收矩阵已在**真实 PostgreSQL 16.16 + Redis 7.4.12** 上跑出 12/12。

未 push、未 merge、未改 `main`（`main` 仍 `df89d90d`）、未动线上 VPS（`dujiao-next:df89d90d` 保持原样）。**生产继续停售**。

## 2. 工作区与分支

| 项 | 值 |
| --- | --- |
| worktree | `/Users/wsd/Data/128plus/128site-gpt-recharge` |
| 分支 | `feat/gpt-recharge-session`（从 `df89d90d` 拉出） |
| 最终 HEAD | `e9e0c8cc` |
| 无关旧 worktree | `/Users/wsd/Data/128plus/.worktrees/gpt-recharge`（`wigo/gpt-recharge`，未触碰） |
| SDD 记账（gitignored） | `.superpowers/sdd/2026-12-26-gpt-recharge-session/progress.md` |

## 3. 21 项状态与提交区间

| 任务 | 内容 | 提交 | 复审结论 |
| --- | --- | --- | --- |
| T1 | 会话聚合（14 字段 / TTL 30m / 七擦除原因 / `CanEraseSession`） | `a6e2423d` | Approved |
| T2 | 会话解析（`Credential` + 5 哨兵 / fail-closed） | `00f8d1e6` | Approved（Ruling T2-1） |
| T3 | 会话持久化（密文 + 带密钥摘要 + 1:1 绑定） | `cabd9370` | Approved |
| T4 | 三个会话端点（提交 / 销毁 / 补交） | `e07cb24f`→`a035a665` | Approved（fix 1 轮） |
| T5 | 会话过期回收（`ExpireSession` CAS + 游标扫描） | `fe171519` | Approved |
| T6 | 下单绑定会话（事务内五条件） | `1b950fb2`→`060053c3` | Approved（Ruling T6-R2） |
| T7 | 付款后按会话可用性进 `queued`/`awaiting_auth` | `73552934` | Approved |
| T8 | 取消即擦除（超时 / 买家销毁 / 退款后） | `f26cdbce`→`7c5f94ef` | Approved（fix 1 轮） |
| T9 | 目录与卡前缀（方案 C：`MatchSKUPlan` 单点映射） | `b1404c5a` | Approved（Ruling T9-R1） |
| T10 | 授权门禁三入口验证 | `b818234f` | Approved |
| T11 | 提交带凭据 + 按订单派生幂等键 | `6ef89c8c` | Approved |
| T12 | 失败分流 / 退款资格 / 库存证据 | `8d9fed03`→`380208d7` | Approved（首轮 SPEC FAIL → 白名单单点函数） |
| T13 | 结局不明冻结（单入口 `freezeUnknownOutcome`） | `f853ec66`→`0516b868` | Approved（Ruling T13-R1） |
| T14 | 查询分级 + 核销六条件 + 兜底擦除 | `a88813f1`→`f994b1dd` | Approved（Ruling T14-R1） |
| T15 | 3 小时待办告警（按不可变 `paid_at`） | `6f391e7a` | Approved（观察项记档） |
| T16 | 买家 `/recharge` 改版（四点授权 + 会话粘贴） | `4ae7bb51` | Approved |
| T17 | 订单页补交 / 销毁 / 进度 | `1132715e`→`98db7def` | Approved（3 Important 修复） |
| T16b | 旧授权链清理（计划外，Ruling T16-R1） | `8e584f4b`→`c629c4b6`→`104e3f7e`→`8c7f98ee`→`57402a33` | Approved |
| T18 | 后台待人工队列 + 脱敏留痕（列表零解密） | `ffef2846`→`7bbec897` | Approved（Ruling T18-R1/R2） |
| T19 | 结构化事件与三个检索口径 | `b6687c27`→`ab4385e0` | Approved |
| T20 | 熔断原子计数 + fail-closed + 人工恢复 | `2db707b5`→`184b2e62` | Approved（1 Important 修复） |
| T21 | 生产验收矩阵 12 项（真实 PG + Redis） | `caf91a09`→`1f0d065d`→`ac81dac9`→`d33a0d7b`→`6424d814`→`a894cef3`→`7f542af9`→`9fd3b388`→`10ec66b1` | Approved（2 Important 修复） |
| 终审 B-1 | 会话绑定口径统一到父单 ID（下单/取消/退款/兜底扫描全改父单） | `cead0274` | 已复核闭环 |
| 终审 B-2 | 建单明确失败即时擦除会话（原因 `manual_review`） | `1a0bb5ac` | 已复核闭环 |
| 终审 E2E | 贯通 integrationtest：会话→下单（绑父单）→收款（`queued`）→提交（凭据外呼 + `consumed` 擦除） | `e9e0c8cc` | 已复核闭环 |

前置文档提交：`c885607b`（spec v1.4 + plan）、`027b24ba`（文件清单收敛）。

## 4. 最终 HEAD 门禁（Organizer 亲跑）

| 门禁 | 命令 | 结果 |
| --- | --- | --- |
| 构建 | `env -u DYLD_LIBRARY_PATH go build ./...` | rc=0 |
| 静态检查 | `go vet ./...` | rc=0 |
| 格式 | `gofmt -l internal cmd` | 输出为空 |
| 单测 | `go test -count=1 ./internal/...` | rc=0，**212 包 ok**，0 FAIL |
| 架构/文件预算 | `go test ./internal/architecture/...` | ok |
| 验收矩阵 | `bash scripts/verify-acceptance-matrix.sh --json-out ...` | **12/12，rc=0**，零 fail/skip/重复/额外子测试（约 66s） |
| 门禁离线自测 | `bash scripts/tests/verify-acceptance-matrix_test.sh` | 12 passed / 0 failed |
| 买家前端 | `pnpm run build`（frontend/user） | rc=0；`pnpm test` **268/268 pass** |
| 管理前端 | `pnpm run build`（frontend/admin） | rc=0；`pnpm test`（vitest）**12 文件 / 145 用例全 PASS** |

> 早前账目里「`frontend/admin` 预存在 15 个 `localStorage.clear is not a function` 失败」在最终 HEAD 上**已不复现**，以本表实测为准。
>
> T21 验收环境（隔离、非生产）：PG 16.16 `127.0.0.1:55432` 库 `dujiao_t21`；Redis 7.4.12 `127.0.0.1:56379`。**未使用** 5432/6379（属其它项目生产栈）。命令与逐项证据见 `docs/ops/gpt-recharge-acceptance-matrix.md`。

## 5. T21：12 项与用户点名项

12 项直属子测试（`TestAcceptanceMatrix`，`//go:build acceptance`）：`01_callback_concurrency`、`02_crash_recovery`、`03_response_lost`、`04_settlement_recovery`、`05_decision_exclusivity`、`06_refund_idempotency`、`07_inventory_evidence`、`08_auto_verification`、`09_breaker_recovery`、`10_legacy_link_payment`、`11_overdue_todo`、`12_runtime_dependencies`（约 65s，逐项耗时见记录文档）。

用户点名的额外必验项，全部在矩阵内真实覆盖：

- **T15-M4（#11）**：`ListAwaitingAuthPaidBefore` 的窗口比较确为 SQL 内 `o.paid_at <= ?`，不读 `updated_at`/`created_at`/`next_action_at`。A 用例（`paid_at` 4h 前、其余时间列很新）触发待办与告警；B 用例（`paid_at` 1h 前、`updated_at` 很旧）不触发。复审做了「改成按 `updated_at` 过滤」的变异，两用例均转红。
- **T14 六条件并发核销（#08）**：两个 goroutine 同时满足六条件 → 只核销一次、交付一条、库存只消费一次；另 3 个变体（支付标志缺失、需人工、异常子状态）均不误交付。
- **T12 退款认领 CAS（#05/#06）**：真实 PG 并发认领同一收据只成功一次、失败方无残留；白名单正确拒 `failure_session_expired` 与 `upstream_unknown`。
- **T20 熔断（#09）**：无预热 5 并发 `Trip("40022")` → `streak==5 && open==true`；新实例（模拟重启）仍 open；计数清零不解闸；40012 / `upstream_5xx` 阈值独立；单次 42902 只告警；损坏 JSON → `ErrSaleBreakerUnavailable`（三入口拒绝）；仅受权 `Recover` 解闸。
- **迁移（#02 附带）**：`gpt_recharge_sessions` 的 `email_masked`/`account_masked` 增量列存在、类型/默认值正确；重复执行迁移幂等且不丢数据。

## 6. Ruling 清单（本轮所有裁定与代价）

| Ruling | 裁定 | 代价 / 备注 |
| --- | --- | --- |
| P1/P2/P3 | preflight 结论：gptrecharge 无模块级文件预算守卫；真实硬门禁只有 httpserver/bootstrap/migrations/gormdb | 模块级 9/20 一类按「风格约束」遵守，非机器强制 |
| T2-1 | 无法解析 / 缺 `exp` 一律 `ErrSessionMalformed`（fail-closed） | 合法但字段不全的会话被拒，买家需重新复制 |
| T6-R2 | `ErrRechargeSessionRequired` 判定移到回放命中之后 | 重放请求返回原结果而非新错误 |
| T9-R1 | 方案 C：`contract.MatchSKUPlan` 唯一映射 + 下单侧元数据一致性校验 | 套餐与卡前缀耦合在一处，改价/改前缀需同改 |
| T13-R1 | 未知结果冻结收敛到 `freezeUnknownOutcome` 单入口 | 部分历史参数（`MarkUnknownWindow`）明确不实现 |
| T14-R1 | 可裁决查询失败落 `failure_<class>`（与提交侧同串），不可裁决保持 `upstream_failed:<token>` | 不改白名单函数；两类失败串并存需运维认识 |
| T15 观察项 | 告警无冷却/去重、已冻结单每轮告警、3h 阈值双份常量、`status=x&overdue=1` 返回空 | 记档不返工；命中量大时会刷日志 |
| T16-R1 | 新增 T16b：清理后端旧授权链（含 `change-account` 换号旁路） | 本期删除 4 端点 + 351+105+170 行实现 |
| T17-R1/R2/R3 | 查询侧会话过期也落 `failure_session_expired`（不进白名单）；拆独立错误码；Claim 未命中就地擦除新会话 | 换设备无法按 ref 销毁、`manual_review` 过期单不授权 destroy（deferred） |
| T18-R1/R2 | 不做返回明文端点；后台列表零解密（`email_masked`/`account_masked` 展示列） | reveal 成为唯一解密读路径，需 `X-Confirm-Reveal: 1` |
| T19 | 事件名以 spec §11 为准（`session_attached` 而非 plan 的 `session_bound`），plan 已回改 | 事件名一次定义后不得再改 |
| T20-R1…R6 | 计数语义（受理成功清三类）、42902 连续 3 次独立阈值、恢复仅 integration + 审计先落库、fail-closed、默认停售口径、`Mutate` 多 `found` 参数 | 42902 阈值 3 为新增裁量；`ClearStreak` 目前无生产调用点 |
| T21-R1/R2 | `Mutate` 改原子 upsert（`ON CONFLICT DO NOTHING` + 行锁）；「目录门禁未注入」取「启动期 fail-closed」口径（构造器 panic 即为覆盖） | 首写丢计数是**真缺陷**，靠验收发现；`requireNonNil` panic 保留 |
| B1-R1 | 会话 `order_id` 绑定口径统一到**父单 ID**（读路径/`orderIDOf`/买家可见单/付款认路全按父单；唯一索引保证 1:1） | 修复前下单绑子单导致主链路付款后落 `awaiting_auth`；取消/退款擦不到旧行 |
| B2 | 建单明确失败即时擦除会话，原因 `manual_review`（`consumed` 只表示已提交上游） | 三路擦除原因：受理 `consumed` / 未知 `manual_review` / 明确失败 `manual_review` |

## 7. 评审轨迹

- 每个任务：BASE → 新实施者 → 报告 → `review-package` 生成 diff → **独立复审员**（不接触实施者上下文）双 verdict（SPEC / QUALITY）→ Critical/Important 进 fix loop → ledger 记账。
- 触发 fix loop 的任务：T4、T8、T12（SPEC FAIL）、T13（双 FAIL）、T14（SPEC FAIL）、T17（3 Important）、T18（1 Important）、T20（1 Important）、T21（2 Important）；其余一次通过。
- 全部任务回执在 `.superpowers/sdd/2026-12-26-gpt-recharge-session/review-*-receipt.md`（gitignored）。
- **整支分支跨任务终审**（`df89d90d..10ec66b1`）：首轮 Request Changes（2 Important + 6 Minor），修复后 round 2 **Approve（可交用户验收）**；回执 `.superpowers/sdd/2026-12-26-gpt-recharge-session/broad-review-df89d90d..10ec66b1-receipt.md`。
- 终审两轮的核心价值：抓出 21 个任务逐个 Approved 却仍存在的**跨任务缝隙**（B-1 绑定口径分裂直接断主链路），并补了一条贯通 integrationtest 用例，避免同类缝隙再次靠分段单测蒙过。

## 8. 已知遗留（不阻断本期验收）

1. **文档漂移**：PRD `128site-gpt-recharge-session-mode-PRD.md` R5 正文仍写「超时同键重试」，与 F03「未知不重发」冲突——用户未授权改，实现按 v1.4 §18。
2. **§8.2 措辞**：查询侧会话过期可自助补交已按 Ruling T17-R1 实现（`failure_session_expired`），spec 该节措辞可能需回改。
3. **会话过期类失败的卡处置**：到点是否主动释放换卡仍未定，当前实现＝保持 hold。
4. **告警冷却/去重、3h 常量单源、`frozen_reason` 非空单是否排除出待办**：未裁定实现（T15 观察项）。
5. **`ClearStreak(signal)` 死代码**、`sessions` 迁移测试替换全局 `gormdb.DB` 的并发安全、`#04` 错误口径偏宽、`#07` 缺 40902/40903 分类等 Minor，均已在 T20/T21 回执记档。
6. **服务层纵深防御**：熔断键护栏目前在 settings 传输层（服务层 `UpdateWithEffects` 未二次拒绝），记 R2-M1。
7. 本期矩阵**不覆盖**：真实上游外呼、真签名密钥、生产 Redis 持久化、多实例部署——这些属于开售前独立确认项。
8. **终审 Minor（不阻断）**：`FailureThrottled` 死常量；`manual_review_entered.reason` 词表跨多套字面量未收敛；熔断「相关计数」vs「全部清零」措辞待统一；缺 gptrecharge 专属架构/预算门禁；`FailureUpstream` 落默认分支未显式分流；`ConfirmRefund` 不再二次擦除（擦除发生在 `BeginRefund` 认领后，属既有行为）。

## 9. 开售条件（生产继续停售）

12/12 验收通过只是**必要条件**。仍需独立确认：上游提供限于本次交易的受托授权、真实履约能力、支付与人工原路退款链路，以及队列 / 限流 / 心跳 / 库存就绪。**任一条件未满足或无法确认，目录、下单、支付均不得开放；测试通过、配置开启、人工解除熔断都不能单独开售。**

运维判读与恢复流程见 `docs/ops/gpt-recharge-breaker-runbook.md`。
## 10. 第四轮：独立终审 B01–B09 修复（`8b0c4128..ba4f2dff`）

评审清单：`/Users/wsd/Data/128plus/docs/128site-gpt-recharge-review-8b0c4128.md`（REQUEST CHANGES，P0×3 / P1×6）。本轮 9 项全部按 `systematic-debugging` 四阶段修复：先在自己的测试里造同构反例并留失败输出 → 指到具体函数与数据流断点 → 单点改动验证 → 失败用例进仓库成为回归。生产仍停售。

| 项 | 根因（断点） | 先红用例 | 修复提交 | 变异（改回原逻辑→转红） |
| --- | --- | --- | --- | --- |
| B01 | `releaseUnusedHoldAfterRefund` 只核对交付/单卡/SKU/隔离即 `FinishRecharge(false)`，不读外发意图与受控失败证据 | `TestB01RefundReleaseRequiresUnconsumedProof`（6 子场景真事务） | `5cad0a25` | 守卫置 false → 4 子用例红（`缺证卡状态=available`、`跨代次证据卡状态=available`…） |
| B02 | `RecordRefundDecision` 事务内重读 `current` 用 `current.Version` 写裁决，不比对传入快照、不判未解决冲突；`FreezeTask` 用 CASE 保留首因 | `TestRecordRefundDecisionRejectsStaleVersion` / `...RejectsBlockedReceipt` / `TestRechargeRefundBlocksAfterReceiptConflict` | `b25458bb` | 去掉版本条件/收据阻断/冻结事件扫描 → 分别转红 |
| B03 | `ClassifyUpstreamFailure` 纯 switch 只看 code（忽略 httpStatus）；`protocolCodes={40904,42200}` 且白名单含 `failure_protocol`；查询侧从自由文本解析首段数字 | `TestSubmitIdempotencyConflictFreezesUnknown` / `TestSubmit5xxBusinessCodeGoesUnknown` / `TestSubmitParameterRejectionStaysProtocol` | `87424a11`+`2bf8f63e` | 去 5xx 守卫、40904 加回 protocol → 转红 |
| B04 | 未打款退回人工时清空 `frozen_reason`，普通未冻结分支无需裁决即可再认领 | `TestRechargeRefundUnpaidRestoreRequiresFreshDecision` / `...HoldsUnrecoverableOutbound` | `1ce4dd0c` | 忽略审计恢复类别、不写冻结原因 → 转红 |
| B05 | 资格只看 `frozen_reason` 字符串白名单；原始 HTTP 状态/业务码未结构化留存 | `TestRecordRefundDecisionUpstreamControlledCodesEligible` / `...RejectedWithoutProof` / `TestRecordRefundDecisionUpstreamControlledEvidence` | `77ad705a`（白名单去重 `0f9fc574`） | `failure_upstream` 无条件合格 → 8 子场景转红 |
| B06 | `Open` 缺行主动写默认关闭态后放行；坏行在变更路径被覆盖成默认；坏 `open`/负计数被接受 | `TestBreakerMissingRowIsUnavailableReadOnly` / `...MalformedOpenRejected` / `...MalformedStreakRejected` / `...MutationCorruptRowDoesNotReset` / `...MissingRowOpenDoesNotOverwriteConcurrentTrip` | `dcd1f220` + `50f37c4a`（种子） | 坏 open 接受 / 缺行兜底 / 坏行回退默认 → 分别转红；种子回退 `open=false` → 迁移用例转红 |
| B07 | `Trip` void + 写失败只告警；`ClearStreak(s)` 丢错；写不确定未落任何事实，`Open` 读旧行即放行 | `TestBreakerTripWriteFailurePropagates` / `TestBreakerWriteUncertainStopsSale` / `...ClearStreakWriteUncertainStopsSale` / `TestSubmitBreakerTripWriteFailureStillLandsEvidence` | `93db3585` + `bf1e04aa` | 旁路 `uncertain`、解除条件改成读旧行、Trip 吞错、ClearAll 吞错 → 均转红 |
| B08 | `post()` 先解 JSON 再判非 2xx，HTML 502/空体 503 的 `HTTPStatus=0`；信号判定业务码优先于 5xx；传输错误裸 error | `TestMerchant5xxFailureCarriesHTTPStatusForBreaker`（4 子例）/ `TestMerchantTransportErrorHasNoHTTPStatus` / `TestBreakerFiveGateway5xxFailuresOpenBreaker` | `ded1362b` | 5xx 优先级回退、坏体丢状态码、传输回退裸错误 → 均转红 |
| B09 | 后端 `refund-decision` 路由与 finance 授权都在，管理前端零调用点 | `frontend/admin/tests/gptRecharge.test.ts`（无权隐藏/证据必填/不自动认领/400 重读） | `e84bb830` | `canRefundDecision` 恒真 → 用例转红 |

**门禁（Organizer 亲跑，HEAD `ba4f2dff`）**：`go build` rc=0；`go vet` rc=0；`gofmt -l internal cmd` 空；`go test -count=1 ./internal/...` rc=0（212 包）；`go test ./internal/architecture/...` rc=0；**验收矩阵 12/12 RC=0**（PG `dujiao_t21` 带口令 + Redis 56379，`/tmp/r4_acc.json`）；`frontend/admin` build ✓ + 151/151；`frontend/user` build ✓ + 268/0。

**T21 矩阵增强（保编号）**：`48a9f3fd`（#09 八子例：# 播种停售→Recover、缺行不回写、坏 open×2、坏 streak×2、第五次写失败、初始化竞争屏障；#12 四子例：真实 gin 路由三入口零副作用、旧链接关闭单迟到款验款账务）、`27d0e459`（#05 真实 `FreezeTask` 四顺序+裁决与交付并发；#06 认领→未打款→二次认领拒绝、重新裁决只成功一次；#07 真实预占卡三组+缺证卡 FIFO 不可用，删除手工写隔离字段的假覆盖）、`62a767d7`（#09 第五次写失败改硬断言 + 解除留痕断言）。

**第四轮口径裁定（含代价）**
- R4-B02-1：用「历史渠道冻结事件 + 收款行冲正/冲突金额」永久阻断该收据的自动裁决退款。代价：冲突一旦登记即不可自动翻案，只能线下处置（解除入口属新增功能，本轮不做）。
- R4-B03-1：未决复用 `FailureUnknown`，不新增 FailureClass。代价：审计层无法仅凭 class 区分「幂等冲突」与「超时」，原始 `status=`/`code=` 只进证据引用。
- R4-B03-2：查询回执无受控状态码，故 poll 侧失败一律按未决转人工。代价：由补查发现的会话过期单不再进入可补交路径（可补交只由提交侧受控码产生）。
- R4-B06-1：迁移种子 `open=true`（新库默认停售，`opened_at=deploy_seed`）。代价：新环境上线前必须受权 `recover` 一次。
- R4-B06-2：存量库 `open=false` 不被迁移翻回。代价：已部署库本版上线后仍按原放行状态；需强制停售用生产停售开关，不新增反向端点。
- R4-B07-1：受理成功后 `ClearAllStreaks` 写失败只告警、不回滚已落库受理事实；durable 停售由 `Open` 闸 + 健康门承担。
- R4-B07-2：写不确定用进程内标记（不新增表/键），解除只允许「后续写入成功」或「受权 Recover 成功」，解除时留痕进既有 settings 行。代价见 §11 N1。
- R4-B01-1：40902/40903 与会话过期不计入「未耗证明」集合。代价：这两类单退款时卡保持预占+隔离，需人工处置。
- R4-B09-1：裁决资格展示复用 `listReceipts` 载荷，未新增只读接口；资格终判在服务端三处复核。

**第四轮独立复审**：干净上下文复审员对 `8b0c4128..ba4f2dff` 逐项判定 **B01–B09 全 CLOSED**、8 组变异全部打到转红后还原、矩阵五格复核无弱化；**无 Critical**；**SPEC PASS / QUALITY PASS（带 Minor）**，可交用户验收，生产仍须停售。回执：`.superpowers/sdd/2026-12-26-gpt-recharge-session/broad-review-8b0c4128..ba4f2dff-receipt.md`。

## 11. 第四轮遗留（开售前必须处理）

1. **N1（Important，复审记）**：熔断「写不确定」是**进程内**标记，重启 / 多实例不共享，`Open` 不读持久 `uncertain_at`；进程崩溃在「标记已置、留痕未落」之间时只剩告警日志。已按 R4-B07-2 接受，并把「重启/扩容/切主后先核对告警台账与 `uncertain_*` 留痕、必要时受权 recover」写成 runbook §2.4 强制核对项；**开放真实收款前必须把该核对写进上线检查单**。若要彻底消除，需要可写且独立的持久停售闸（新表或外部开关），本轮按「避免过度设计」不做。
2. **Minor（复审 N2–N8，不阻断）**：settings 用例 PG 计数未隔离（偶发红，清表即过）、竞态丢卡无风险事件、零证据事件遮蔽原证据、`ClearStreak` 死代码、告警无去重、legacy 三类免证据、application 包文件数触上沿。
3. 上一轮 §8 的既有遗留照旧。

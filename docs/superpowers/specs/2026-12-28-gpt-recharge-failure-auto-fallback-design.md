# 设计：GPT 充值失败指纹策略台账与状态机内自愈闭环

- 日期：2026-12-28
- 状态：**待用户审批**（审批前不写产品代码）
- 前置事实：上游查询接口只有自由文本 `failure_reason`、无受控失败码；上游 API 本期不改。

---

## 1. 背景与问题

### 1.1 生产事实（2026-12-28）

| 任务 | 订单 | 状态 | 冻结原因 | 上游原文 |
|---|---|---|---|---|
| 6 | `DJ20261228084458935585` | `manual_review` | `upstream_failed:unclassified:860376e94c99` | 银行卡被拒付：发卡行拒绝 |
| 7 | `DJ20261228093009483457` | `manual_review` | `upstream_failed:unclassified:860376e94c99` | 同上 |
| 8 | `DJ20261228110140599403` | `manual_review` | `upstream_failed:unclassified:ea0458fb1c0b` | ChatGPT Token 无效或已过期。 |
| 9 | `DJ20261228111948883159` | `succeeded` | — | — |

三笔已收款失败单目前全部「人工审核中」：没有告警（`gpt_recharge_alert` 计数 0），不能走 `refund-decision` / `begin-refund`（白名单不含 `unclassified`），`sale-switch` 仍开售，卡密持续预占，买家只能等人工。

### 1.2 根本原因（代码定位）

- 查询侧 `failed` 只有自由文本；按 B03 不解析文本，统一折算为确定性指纹 `upstream_failed:unclassified:<sha256(lower(trim(text)))[:12]>`（`contract/merchant.go` `UpstreamFailureReasonToken`）。
- `application/poll.go` `dispatchFailed` → `markReviewErase` 只落 `manual_review`，**无任何下游动作、无告警**。
- `domain/refund_eligibility.go` `RefundDecisionEligibility` 只白名单 `failure_business_rejected/failure_card_unusable/failure_protocol`（及同尝试 4xx 的 `40022/40012`），`unclassified` 恒 `reason_not_whitelisted`；`order/application/refund/recharge.go` 的 `advanceRefundAfterEligibility` 与 `validDecision` 还会二次复核，形成双重阻断。
- `application/reconcile.go` `Reconcile` 不扫 `manual_review`；`SubmitService` 建单前不做会话有效性复检。
- 同一失败原文在生产重复出现（两次银行卡拒付、一次 token 失效），说明「按指纹定性一次、对同类失败持续生效」有实际杠杆，而当前每单都要人重新判断。

### 1.3 目标

1. 对**已被人工定性的失败指纹**，系统自动执行预定动作（重授权 / 自动退款 / 停售），把常规失败的人工介入降到 0（仅保留支付宝原路退款这一必要人工）。
2. 未定性的新指纹保持 `hold` 语义：仍转 `manual_review`，但**必须告警**，不再静默。
3. 自动化全程可审计、可撤销、有上限、可一键停用；任何自动化失败都不得破坏已有 `manual_review` 留证与资金事实。

### 1.4 非目标 / 反目标

- **不改上游 API、不解析 `failure_reason` 自由文本**（B03 不变）。
- 不自动重放建单、不自动换卡、不自动处理 `pending_verification` 或结果不明的在途单。
- 不自动执行支付宝打款（易支付 `epay` 无退款 API）；`refund_auto` 只自动完成站内「退款裁决 + 认领退款」，财务仍在支付宝原路退并 `confirm-refund`。
- 不做通用工作流引擎 / 规则 DSL / 管理端页面（首期提供受权 HTTP API 与运维命令）。
- 反目标：出现无法追溯来源的自动状态变更；出现绕过策略表的退款；出现停售开关与策略反复打架。

---

## 2. 方案选择（brainstorming 已选 A）

| 方案 | 说明 | 结论 |
|---|---|---|
| **A. 失败指纹策略台账 + 状态机内自愈闭环** | 人工对指纹一次性定性（`hold`/`reauthorize`/`refund_auto`/`pause_sale`），系统在失败落库后与周期清扫时按台账自动推进；提交前会话复检；补齐告警与闸门 | **采用**。利用现有状态机边（`manual_review→awaiting_auth`、`manual_review→refund_pending` 均已存在），不引入新状态、不改上游契约，风险可收敛、可撤销 |
| B. 全自动兜底（不区分原因统一退款或重试） | 去掉人工定性 | 否决。硬拒付与临时失效混在一起，退款与重试都无法解释，且可能对已充值成功的单重复退款 |
| C. 仅告警 / 半自动 | 补告警、退款白名单放行，仍每单人工点 | 否决。告警解决「看不见」，不解决「每单都要人」 |

---

## 3. 总体设计

```
                   ┌──────────────────────────────┐
                   │ PollService.dispatchFailed    │
                   │  manual_review 落库（已有）     │
                   └──────────────┬───────────────┘
                                  │ 落库成功后（best-effort）
                                  ▼
┌──────────────┐        ┌──────────────────────┐        ┌────────────────────────┐
│ Reconcile    │───────▶│ PolicyApplier         │───────▶│ FailurePolicy 台账      │
│（周期清扫兜底）│        │ 按指纹查策略、执行、告警 │◀───────│（人工定性、可撤销、有上限） │
└──────────────┘        └─────┬──────┬──────┬──┘        └────────────────────────┘
                              │      │      │
              reauthorize ◀───┘      │      └───▶ pause_sale（停售开关）
        manual_review→awaiting_auth   │
        （买家重交会话，现有流程）      ▼
                              refund_auto（策略授权退款）
                       裁决 + 认领退款 → refund_pending（财务支付宝退款 + confirm）

SubmitService（提交前）：会话探活 → 失效则 awaiting_auth；探活不可用则延后排队，不建单、不扣卡
```

### 3.1 核心原则

1. **策略只是「预授权的判断」，不是绕过状态机**：每个动作最终都通过状态机已有边与 CAS 落库，仍然只有唯一一条推进路径。
2. **失败落库优先，自动化其次**：`manual_review` 一旦落库即持久事实；策略执行失败只告警、由周期清扫重试，绝不回滚留证。
3. **默认不动、显式开启**：未知指纹不动作；全局自动策略开关默认关闭（fail-closed）；没有策略行的指纹永不自动退款。
4. **幂等与限流**：所有动作依赖 CAS + 事件去重键；每个指纹有每日自动退款次数上限；任何动作重复执行都是 no-op。
5. **审计可读**：策略动作的事件 `operator` 统一写 `policy:<fingerprint>`（连败止损单独用 `policy:streak:<fingerprint>`，不与退款计数混淆），与 `admin:<id>` 明确区分；策略行记录 `created_by`/`updated_by`。

---

## 4. 详细设计

### 4.1 失败指纹策略台账（新表）

新增 GORM 模型 `domain.FailurePolicy`，表名 `gpt_recharge_failure_policies`，并在 `internal/bootstrap/database/migrations/registry.go` 的 `AutoMigrate` 列表注册 `&gptrechargedomain.FailurePolicy{}`。

| 字段 | 类型 | 说明 |
|---|---|---|
| `id` | uint PK | |
| `fingerprint` | varchar(64) 唯一索引 | 仅 12 位小写 hex |
| `action` | varchar(32) | `hold` / `reauthorize` / `refund_auto` / `pause_sale` |
| `daily_cap_count` | int，默认 5 | 仅 `refund_auto` 使用：该指纹 24h 内自动认领退款次数上限 |
| `note` | varchar(255) | 定性依据（如失败原文引用、工单号），必填 |
| `enabled` | bool，默认 true | `DELETE` 语义为置 false（保留审计行） |
| `created_by` / `updated_by` | varchar(64) | `admin:<id>` |
| `created_at` / `updated_at` | time | |

领域辅助（`domain/failure_policy.go`）：

- `FailureFingerprint(frozenReason string) (string, bool)`：仅接受前缀 `upstream_failed:unclassified:` 且后缀为 12 位 `[0-9a-f]` 的冻结原因，其余返回 false（legacy 冻结原因不进入策略通道）。
- `ValidFailureAction(action)` 与动作常量。

全局自动策略开关：新增 settings key `constants.SettingKeyGptRechargeAutoPolicy = "gpt_recharge_auto_policy"`（JSON `{"enabled":bool}`，读写沿用 `breaker.go` 里 `BreakerSettingsStore` 同款 `GetByKey/Mutate` 模式）；**默认 `enabled=false`**。开关关闭时所有动作不执行，`manual_review` 照常落库。

### 4.2 PolicyApplier（新应用服务，`application/policy.go`）

职责单一：对一个 `manual_review` 任务按指纹查策略并执行。依赖：策略存储、停售开关、退款服务端口（`BeginRefundByPolicy`）、告警 sink、时钟。

**触发点**

1. **即时**：`PollService.markReview` 成功落库后（含 `markReviewErase`），若 `FailureFingerprint(reason)` 命中则异步/同 goroutine best-effort 调用 `PolicyApplier.ApplyForTask(taskID)`；失败只告警（`policy_apply_failed`），不影响查询主流程。
2. **清扫兜底**：`Reconcile.Reconcile` 末尾追加一轮策略清扫——分页扫描 `status=manual_review` 且 `frozen_reason LIKE 'upstream_failed:unclassified:%'` 的任务，逐个 `ApplyForTask`。它兜住「即时钩子漏掉 / 当时未开启 / 后来才补建策略 / 上次执行失败」的场景，也天然支持「新策略自动覆盖存量单」。

**前置校验（每次执行都做，仓储层再复核）**

- 任务 `status=manual_review`、版本一致、冻结原因解析出指纹；
- 全局开关 `enabled=true`；
- 策略行 `enabled=true` 且动作非 `hold`（`hold` 为显式「已看过、不自动处理」的台账记录，执行器 no-op）；
- 任一不满足直接返回 nil（正常跳过，不告警）。

**动作与落点**

| 动作 | 行为 | 代码落点 | 幂等键 / 去重 |
|---|---|---|---|
| `reauthorize` | 任务 `manual_review → awaiting_auth`，清空 `frozen_reason`/`reason`，版本 +1；保留预占卡密；写事件 `policy_reauthorize`（operator `policy:<fp>`，from/to 状态，evidence_ref `policy:reauthorize:<fp>`）。买家回到订单页看到「待重新授权」，按现有会话补交流程重交即可（`AttachToOrder` 已允许未冻结的 `awaiting_auth`），随后 `queued` 重新走提交。 | 新仓储方法 `ResumeManualReviewByPolicy(taskID, expectedVersion, frozenReason, operator, now)`，仿 `ResumeExpiredReview` 的 CAS；`state.go` 已有 `manual_review→awaiting_auth` 边 | CAS 后状态不再是 `manual_review`，重复调用自然 no-op；事件 `dedup_key = policy:reauthorize:<taskID>:<version>`（唯一索引兜底） |
| `refund_auto` | 先定位父订单的归因收款行（`ListReceiptsByOrderID` 中 `Disposition=attributed` 且 `RefundRequestNo` 为空的一条），再调用 `order/application/refund` 新增的 `BeginRefundByPolicy(receiptID, fingerprint)`：在一个事务内复核任务指纹、策略仍有效且为 `refund_auto`、24h 内该指纹策略事件数 < `daily_cap_count`，然后任务 `manual_review → refund_pending`、收款行认领退款（生成 `refund_request_no`，operator `policy:<fp>`，事件 `policy_refund_claimed`）；收款行 `refund_operator_id` 置空（无管理员），操作者只记在事件 `operator`。之后进入现有财务待办：支付宝原路退 + `confirm-refund`。告警 `auto_refund_prepared`（含收款行、订单号、金额、指纹）。 | `refund/recharge.go` 内部把 `BeginRefund` 重构为共享核心 `beginRefund(receiptID, actor)`：`actor` 为 `admin:<id>` 走现有裁决白名单校验；为 `policy:<fp>` 时以策略+上限替代裁决校验，其余锁行、可认领性检查、金额不变量、收款行/父单状态推进全部复用；对外新增 `BeginRefundByPolicy`。找不到或不可认领的归因收款行时不进入事务后续步骤、留在 `manual_review` 并告警 `policy_refund_skipped` | 收款行 `refund_request_no` 唯一与任务 CAS；事件 `policy_refund_claimed` 的 `dedup_key = policy:refund:<taskID>:<attempt>:<version>`；上限计数即按 `event='policy_refund_claimed' AND operator='policy:<fp>' AND at >= now-24h` 统计 |
| `pause_sale` | 关闭开售开关（operator `policy:<fp>`，reason 写明任务与指纹），任务保持 `manual_review`；告警 `policy_pause_sale`。 | `SaleSwitch` 内部抽出 `setBy(operator, enabled, reason)`，现有 `Set(adminID,...)` 改为调用它；新增 `StopByPolicy(operator, reason)`。已关闭时 no-op，不覆盖原 operator | 开关本身幂等 |
| `hold` | 不动作 | — | — |

**失败处理**：动作返回错误时只记录告警 `policy_apply_failed`（含 taskID、指纹、动作、受控错误摘要），不修改任务状态；下轮清扫重试。`refund_auto` 在「找不到可认领的归因收款行 / 收款行已认领或冻结 / 触发每日上限 / 策略在执行瞬间被撤销」时返回受控原因并告警 `policy_refund_skipped`，任务留在 `manual_review` 等人工。

### 4.3 失败指纹连败止损（同一策略台账的轻量延伸）

- 在 `markReview` 落入 `manual_review` 后统计「最近 30 分钟内同指纹的 `manual_review` 任务数」；达到 2 时若开售开关仍开，则 `StopByPolicy("policy:streak:<fp>", ...)` 并告警 `fingerprint_streak_pause`。
- 仅在**新失败落库这一次**触发，不在周期清扫里重复触发，避免管理员手动重新开售后被清扫器立刻再关。
- 管理员通过现有 `POST /gpt-recharge/sale-switch` 手动重开即可，系统不自动重开。

### 4.4 提交前会话复检（`SubmitService`）

- `SubmitOptions` 新增可选依赖 `AccountProbe gptcontract.AccountProbe`（wiring 注入现有 `gptaccountprobe.Client`，与下单前 `accountcheck` 同源；提交前**不走 60s 缓存**，直接 `Probe(ctx, accessToken)`）。
- 位置：`Submit` 中 `guardAvailability` 通过后、`ClaimSubmit` **之前**（`LoadForSubmit` 只读解密，不推进状态）。
  - 仅会话链路（`boundSession != nil` 且拿到 `accessToken`）执行；legacy 授权链路跳过。
  - 探活成功：按现有流程领取、建单（领取后的凭据加载保持不变）。
  - 探活返回认证失败（`HTTPStatus()==401/403`）：不调用上游、不领取；调用现有 `requeueAuthorization(task, "session_probe_invalid", now)` 把 `queued → awaiting_auth`（已有边），告警 `session_probe_invalid`；买家重交会话。
  - 探活不可用（网络错误 / 超时 / 5xx / 其它）：不调用上游、不领取；`deferPreClaim(task, now, "session_probe_unavailable")` 保持 `queued` 延后重试，并告警一次（与现有下单前「探测不可用即拒售」的 fail-closed 语义一致）。
- 错误分类通过 `gptcontract` 中新增的窄接口（`interface{ HTTPStatus() int }`）做 `errors.As`，不向 `application` 泄露基础设施错误类型。

### 4.5 告警补齐（复用现有 `AlertSink.AlertRecharge(kind, taskID, attempt, detail)`）

| kind | 触发 |
|---|---|
| `manual_review_entered` | `PollService.markReview` 成功落库（所有进入人工的单，含未定性新指纹） |
| `session_probe_invalid` / `session_probe_unavailable` | 提交前探活失败（见 §4.4） |
| `policy_applied` | 策略动作成功（detail 含指纹、动作、结果） |
| `policy_apply_failed` / `policy_refund_skipped` | 策略执行失败 / 不满足条件跳过 |
| `auto_refund_prepared` | 自动认领退款完成、待财务执行 |
| `policy_pause_sale` / `fingerprint_streak_pause` | 自动停售 |

（告警外推渠道仍是现有 `alert` 日志口径，本期不新增 IM/邮件通道。）

### 4.6 管理端 API 与权限

沿用现有 `/admin/gpt-recharge/*` 路由组（`transport/http/routes.go` 新增 `RegisterAdminPolicyRoutes`），鉴权由上层中间件 + `internal/authz/bootstrap.go` 路径级策略保证：

| 方法/路径 | 语义 | 角色（与 sale-switch/breaker 对齐） |
|---|---|---|
| `GET /admin/gpt-recharge/failure-policies` | 列出全部策略与全局开关状态 | support / integration / finance |
| `PUT /admin/gpt-recharge/failure-policies/:fingerprint` | 新建/更新（action、daily_cap_count、note）；校验指纹格式与 action | integration |
| `DELETE /admin/gpt-recharge/failure-policies/:fingerprint` | 停用（`enabled=false`），已在途动作不回滚 | integration |
| `GET /admin/gpt-recharge/auto-policy` | 读全局开关 | support / integration / finance |
| `PUT /admin/gpt-recharge/auto-policy` | 开关（`{"enabled":bool}`），写日志 | integration |

`internal/authz/bootstrap.go` 同步为以上 5 条路由补路径种子（object 为 `/admin/gpt-recharge/...`，action 为 HTTP 方法）。不新增前端页面（首期通过受权 API / curl 操作，规格见运维手册更新）。

### 4.7 装配、配置与迁移

- `internal/bootstrap/gptrecharge/wiring.go`：构造 `PolicyService` 并注入 `PollService`、`ReconcileService`；把 `probeClient` 注入 `SubmitOptions.AccountProbe`（`AccountProbeEnabled()` 为 false 时保持 nil，即不做提交前复检，并在启动日志中已有提示）。
- `gptcontract`：新增策略存储端口（`GetFailurePolicy`、`UpsertFailurePolicy`、`DisableFailurePolicy`、`ListFailurePolicies`、`CountRecentPolicyEvents`、`ListManualReviewFingerprintTasks` 等）与 `ManualReviewPolicyApplier` 窄接口，由 `gormstore` 实现；`Store` 接口不膨胀，新接口单独声明。
- 迁移：仅注册新模型，**不写任何策略种子**（指纹策略属于运营决策，由受权 API 在生产显式配置）。
- 前端零改动；现有 `awaiting_auth`、`manual_review`、`refund_pending` 展示与操作不变。

---

## 5. 上线与回滚

**上线（默认关闭 → 受控开启）**

1. 部署代码（全局开关默认 `enabled=false`，除告警外行为不变）。
2. 管理员用 `PUT failure-policies/:fp` 录入策略并核对；
3. `PUT auto-policy {"enabled":true}` 开启；
4. 观察：下一轮 `Reconcile` 会自动处置存量 `manual_review`（含当前任务 6/7/8），日志中可见 `policy_applied` / `auto_refund_prepared` / 策略动作事件；
5. 建议初始策略（**由 owner 确认后录入，不写代码**）：
   - `860376e94c99`（银行卡被拒付：发卡行拒绝）→ `refund_auto`
   - `ea0458fb1c0b`（ChatGPT Token 无效或已过期。）→ `reauthorize`

**回滚**：`PUT auto-policy {"enabled":false}` 立即停止全部自动动作（任务保持当前状态，无数据损坏）；`DELETE` 单条策略立即撤销该指纹自动化；代码回滚不涉及数据迁移回退（新表可保留）。已进入 `refund_pending` / `awaiting_auth` 的任务按现有流程收尾即可。

---

## 6. 测试策略

- **领域单测**：`FailureFingerprint` 合法性（前缀、12 位 hex、大小写、legacy 原因拒绝）；动作枚举校验。
- **仓储单测（SQLite AutoMigrate）**：策略增改停与唯一索引；`ResumeManualReviewByPolicy` 的 CAS（版本/状态/冻结原因不匹配均失败且无副作用）；`ClaimRefundAfterPolicy` 与 `policy_refund_claimed` 去重键；策略事件窗口计数。
- **应用单测**：`PolicyApplier` 表驱动——四动作 + 开关关闭 + 策略停用 + 未知指纹 + 动作失败告警且任务仍 `manual_review`；重复调用幂等；`Reconcile` 清扫只处理匹配前缀的任务。
- **退款服务单测**：`BeginRefundByPolicy` 复用既有锁行与金额不变量；策略撤销 / 超上限 / 收款行已认领 / 找不到归因收款行均不改状态；admin 路径既有用例全绿（回归）。
- **提交预检单测**：mock `AccountProbe` —— 成功继续建单；401/403 → `awaiting_auth` 且未调用 `merchant.Create`、卡密未消耗；网络错误 → 任务保持 `queued` 且未调用 `merchant.Create`；probe 为 nil 时行为与现状一致。
- **回归**：B03（自由文本不参与分类）、不自动重放建单、`pending_verification` 不退款不重充、现有全部 `go test ./...` 与前端用例。
- 所有上游调用均 mock，不打真实上游。

---

## 7. 风险与取舍

| 风险 | 缓解 |
|---|---|
| 误定性某指纹为 `refund_auto` 导致自动认领退款 | 策略需人工带 note 录入；全局开关默认关；有每日次数上限；可随时撤销；退款仍需财务在支付宝实际打款前确认执行 |
| 自动退款次数被短时刷爆 | 每指纹 24h 滚动上限 `daily_cap_count`；超限回落 `manual_review` + 告警 |
| 探活接口抖动导致建单延迟 | 仅影响会话链路且是延后重试（`queued` 不动、不消耗卡）；探活成功的订单正常提交；已有下单前闸门对探活可用性的同等要求 |
| 即时钩子与清扫并发重复执行 | 全部动作 CAS + 去重键；重复执行 no-op |
| 管理员重开售被健康守卫再次关闭 | 连败止损仅在新失败落库时触发一次；管理员手动重开不被周期清扫覆盖 |
| 存量单被策略即时改写 | 这是预期行为（策略对所有匹配的 `manual_review` 生效）；上线时先确认策略再开总开关 |

---

## 8. 待审批的决策点（请确认后进入实现）

1. **`refund_auto` 的自动化边界**：接受自动完成「退款裁决 + 认领退款（`refund_pending` + `refund_request_no`）」，财务只需在支付宝原路退并 `confirm-refund`；每指纹默认每日上限 5 次（可按策略单独设置）。如希望更保守，可改为只自动落退款裁决、`begin-refund` 仍人工点一下。
2. **初始两条策略**：`860376e94c99 → refund_auto`、`ea0458fb1c0b → reauthorize` 是否按此录入（上线后经 API 配置，不进代码种子）。
3. **提交前探活失败口径**：401/403 → 退回 `awaiting_auth` 让买家重交会话；探活不可用 → 延后排队不建单不扣卡。
4. **全局自动策略开关默认关闭**，上线后由管理员开启。
5. **首期不新增管理端页面与告警外推渠道**（策略用受权 API 配置；告警走现有 `gpt_recharge_alert` 日志）。
6. **连败止损阈值**：30 分钟内同指纹 2 单 `manual_review` 自动停售。
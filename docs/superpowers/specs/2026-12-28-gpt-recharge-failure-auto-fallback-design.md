# 设计：GPT 充值失败指纹策略台账与状态机内自愈闭环

- 日期：2026-12-28（v2，按 owner 口径修订：非必要不退款，退款只在买家联系客服后由人工发起）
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

三笔已收款失败单目前全部「人工审核中」：没有告警（`gpt_recharge_alert` 计数 0），不能走 `refund-decision` / `begin-refund`（白名单不含 `unclassified`），`sale-switch` 仍开售，卡密持续预占，买家只能干等且不知道下一步该做什么。

### 1.2 根本原因（代码定位）

- 查询侧 `failed` 只有自由文本；按 B03 不解析文本，统一折算为确定性指纹 `upstream_failed:unclassified:<sha256(lower(trim(text)))[:12]>`（`contract/merchant.go` `UpstreamFailureReasonToken`）。
- `application/poll.go` `dispatchFailed` → `markReviewErase` 只落 `manual_review`，**无任何下游动作、无告警**。
- `domain/refund_eligibility.go` `RefundDecisionEligibility` 只白名单 `failure_business_rejected/failure_card_unusable/failure_protocol`（及同尝试 4xx 的 `40022/40012`），`unclassified` 恒 `reason_not_whitelisted`；`order/application/refund/recharge.go` 的 `advanceRefundAfterEligibility` 与 `validDecision` 还会二次复核，形成双重阻断。
- `application/reconcile.go` `Reconcile` 不扫 `manual_review`；`SubmitService` 建单前不做会话有效性复检。
- 同一失败原文在生产重复出现（两次银行卡拒付、一次 token 失效），说明「按指纹定性一次、对同类失败持续生效」有实际杠杆，而当前每单都要人重新判断且买家无明确指引。

### 1.3 业务口径（owner 已确认）

- **非必要不退款**：系统不设任何自动退款动作；退款只能在**买家主动联系客服后**，由人工发起并走现有财务流程。
- **卡拒付**（`银行卡被拒付：发卡行拒绝`）：订单页提示买家**联系客服**，由客服手动介入，**尽量协助重新充值而非退款**。
- **Session 失效 / 过期**（`ChatGPT Token 无效或已过期。`）：尽量提示买家**获取新的 Session**，在**同一笔已付款订单**上重新走一遍充值流程，而非退款（无需再次付款）。

### 1.4 目标

1. 对已定性的失败指纹，系统按规则自动引导买家到正确出口：
   - 会话失效类 → 自动退回 `awaiting_auth`，买家补交新 Session 即继续充值；
   - 卡拒付类 → 保持 `manual_review`，订单页明确提示「联系客服」，同时向客服告警，客服可手动让买家补交新 Session 重试或转财务退款。
2. 未定性的新指纹保持 `hold` 语义：仍转 `manual_review`，但**必须告警**，且订单页不出现误导性指引。
3. 买家联系客服后，人工退款不再被 `unclassified` 白名单双阻断：对**已定性**指纹（台账有有效策略行），财务可正常走 `refund-decision → begin-refund → 确认到账`；系统不代替人做退款决定。
4. 自动化全程可审计、可撤销、可一键停用；任何自动化失败不得破坏已有 `manual_review` 留证与资金事实。

### 1.5 非目标 / 反目标

- **不改上游 API、不解析 `failure_reason` 自由文本**（B03 不变）。
- **不自动退款、不自动认领退款、不自动重放建单、不自动换卡、不自动处理 `pending_verification` 或结果不明的在途单**。
- 不做通用工作流引擎 / 规则 DSL；策略台账首期只提供受权 HTTP API，不做独立管理页面（只给客服在订单详情加一个「重新授权」按钮）。
- 反目标：出现未经客服确认的退款；出现无法追溯来源的自动状态变更；出现「未定性指纹被静默放行退款」。

---

## 2. 方案选择（brainstorming 已选 A）

| 方案 | 说明 | 结论 |
|---|---|---|
| **A. 失败指纹策略台账 + 状态机内自愈闭环** | 人工对指纹一次性定性（`hold`/`reauthorize`/`contact_support`/`pause_sale`），系统在失败落库后与周期清扫时按台账自动推进；提交前会话复检；补齐告警与买家指引 | **采用**。利用现有状态机边（`manual_review→awaiting_auth` 已存在），不引入新状态、不改上游契约，不自动退款，风险可收敛、可撤销 |
| B. 全自动兜底（不区分原因统一退款或重试） | 去掉人工定性 | 否决。违反「非必要不退款」；硬拒付与临时失效混在一起，退款与重试都无法解释 |
| C. 仅告警 / 半自动 | 补告警、退款白名单放行，仍每单人工判断 | 否决。告警解决「看不见」，不解决「买家不知道下一步」与「重复失败每次重新定性」 |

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
│（周期清扫兜底）│        │ 按指纹查策略、执行、告警 │◀───────│（人工定性、可撤销）        │
└──────────────┘        └─────┬──────────┬─────┘        └────────────────────────┘
                              │          │
              reauthorize ◀───┘          └───▶ contact_support（不改状态）
        manual_review→awaiting_auth         订单页提示联系客服 + 客服告警
        （买家补交新 Session 继续充值）      客服可手动「重新授权」或转财务退款

SubmitService（提交前）：会话探活 → 失效则 awaiting_auth 提示补交；不可用则延后排队，不建单、不扣卡

人工退款（非自动）：买家联系客服 → 财务 refund-decision（已定性指纹解锁资格）→ begin-refund
                   → 支付宝原路退款 → confirm-refund
```

### 3.1 核心原则

1. **策略只是「预授权的判断」，不是绕过状态机**：自动动作只走状态机已有边与 CAS，仍然只有唯一一条推进路径。
2. **不自动退款**：退款唯一入口仍是人工 `refund-decision → begin-refund`；策略台账只回答「这个指纹已定性、可以进入人工处置」，绝不代替财务做退款决定。
3. **失败落库优先，自动化其次**：`manual_review` 一旦落库即持久事实；策略执行失败只告警、由周期清扫重试，绝不回滚留证。
4. **按台账动作、总闸可控**：未知指纹不动作；全局自动策略开关默认开启（`enabled=true`），但策略台账初始为空，没有策略行就没有任何自动动作、不展示特定指引、也不解锁退款资格；总闸可一键关闭作为止血开关。
5. **幂等与审计**：所有动作依赖 CAS + 事件去重键，重复执行 no-op；事件 `operator` 写 `policy:<fingerprint>` 或 `admin:<id>`，与人工操作明确区分；策略行记录 `created_by`/`updated_by`。

---

## 4. 详细设计

### 4.1 失败指纹策略台账（新表）

新增 GORM 模型 `domain.FailurePolicy`，表名 `gpt_recharge_failure_policies`，并在 `internal/bootstrap/database/migrations/registry.go` 的 `AutoMigrate` 列表注册 `&gptrechargedomain.FailurePolicy{}`。

| 字段 | 类型 | 说明 |
|---|---|---|
| `id` | uint PK | |
| `fingerprint` | varchar(64) 唯一索引 | 仅 12 位小写 hex |
| `action` | varchar(32) | `hold` / `reauthorize` / `contact_support` / `pause_sale` |
| `note` | varchar(255) | 定性依据（失败原文引用、处理口径），必填 |
| `enabled` | bool，默认 true | `DELETE` 语义为置 false（保留审计行） |
| `created_by` / `updated_by` | varchar(64) | `admin:<id>` |
| `created_at` / `updated_at` | time | |

领域辅助（`domain/failure_policy.go`）：

- `FailureFingerprint(frozenReason string) (string, bool)`：仅接受前缀 `upstream_failed:unclassified:` 且后缀为 12 位 `[0-9a-f]` 的冻结原因，其余返回 false（legacy 冻结原因不进入策略通道）。
- `ValidFailureAction(action)` 与动作常量。

全局自动策略开关：新增 settings key `constants.SettingKeyGptRechargeAutoPolicy = "gpt_recharge_auto_policy"`（JSON `{"enabled":bool}`，读写沿用 `breaker.go` 里 `BreakerSettingsStore` 同款 `GetByKey/Mutate` 模式）；**默认 `enabled=true`**（设置缺失或读取失败时按 fail-safe 取默认开启）。开关关闭时所有自动动作不执行，`manual_review` 照常落库、告警照常发。由于策略台账初始为空，默认开启不会在无策略时产生任何自动动作。

> 说明：策略行的存在与否同时决定两件事——自动引导动作是否执行；以及该指纹的 `manual_review` 单是否允许人工 `refund-decision`（见 §4.5）。`hold` 也视为「已定性」，因此人工可对 `hold` 指纹走退款流程；只有从未录入过的指纹继续被白名单拦截（仍保持 `manual_review` + 告警）。

### 4.2 PolicyApplier（新应用服务，`application/policy.go`）

职责单一：对一个 `manual_review` 任务按指纹查策略并执行。依赖：策略存储、停售开关、告警 sink、时钟。

**触发点**

1. **即时**：`PollService.markReview` 成功落库后（含 `markReviewErase`），若 `FailureFingerprint(reason)` 命中则 best-effort 调用 `PolicyApplier.ApplyForTask(taskID)`；失败只告警（`policy_apply_failed`），不影响查询主流程。
2. **清扫兜底**：`Reconcile.Reconcile` 末尾追加一轮策略清扫——分页扫描 `status=manual_review` 且 `frozen_reason LIKE 'upstream_failed:unclassified:%'` 的任务，逐个 `ApplyForTask`。它兜住「即时钩子漏掉 / 当时未开启 / 后来才补建策略 / 上次执行失败」的场景，也天然支持「新策略自动覆盖存量单」。

**前置校验（每次执行都做，仓储层再复核）**

- 任务 `status=manual_review`、版本一致、冻结原因解析出指纹；
- 全局开关 `enabled=true`；
- 策略行 `enabled=true`；
- 任一不满足直接返回 nil（正常跳过，不告警）。

**动作与落点**

| 动作 | 行为 | 代码落点 | 幂等键 / 去重 |
|---|---|---|---|
| `reauthorize` | 任务 `manual_review → awaiting_auth`，清空 `frozen_reason`/`reason`，版本 +1；保留预占卡密；写事件 `policy_reauthorize`（operator `policy:<fp>`，evidence_ref `policy:reauthorize:<fp>`）。买家回到订单页看到待重新授权，按现有会话补交流程重交新 Session 即 `queued` 重新提交（同一笔已付款订单，不再付款）。告警 `policy_applied`。 | 新仓储方法 `ResumeManualReviewByPolicy(taskID, expectedVersion, frozenReason, operator, now)`（仿 `ResumeExpiredReview` 的 CAS，operator 可为 `policy:<fp>` 或 `admin:<id>`，事件名按 actor 区分）；`state.go` 已有 `manual_review→awaiting_auth` 边 | CAS 后状态不再是 `manual_review`，重复调用自然 no-op；事件 `dedup_key = policy:reauthorize:<taskID>:<version>` |
| `contact_support` | **不改任务状态**（保持 `manual_review`）；写事件 `policy_contact_support`（operator `policy:<fp>`）；告警 `contact_support_requested`（提示客服跟进，detail 含指纹与任务号）；买家订单页据有效策略显示「请联系客服协助重新充值」指引（见 §4.6）。客服介入后可按 §4.4 手动重新授权，或转财务按 §4.5 退款。 | 事件写入复用现有事件表；买家提示由读侧按有效策略推导，不额外落列 | 事件 `dedup_key = policy:contact_support:<taskID>:<version>` |
| `pause_sale` | 关闭开售开关（operator `policy:<fp>`，reason 写明任务与指纹），任务保持 `manual_review`；告警 `policy_pause_sale`。**初始不启用**，保留给「该指纹在问题修复前应整体停售」的场景。 | `SaleSwitch` 内部抽出 `setBy(operator, enabled, reason)`，现有 `Set(adminID,...)` 改为调用它；新增 `StopByPolicy(operator, reason)`。已关闭时 no-op，不覆盖原 operator | 开关本身幂等 |
| `hold` | 不动作（显式记录「已定性、暂不自动处理」），任务留在 `manual_review` 等人工 | — | — |

**失败处理**：动作返回错误时只记录告警 `policy_apply_failed`（含 taskID、指纹、动作、受控错误摘要），不修改任务状态；下轮清扫重试。

**无障碍说明**：`contact_support` 不改状态，因此 `manual_review_entered` + `contact_support_requested` 两条告警均可被客服看到；即使策略是在失败之后才补录的，清扫器补写事件后买家提示自然生效。

### 4.3 失败指纹连败止损（轻量安全闸）

- 在 `markReview` 落入 `manual_review` 后统计「最近 30 分钟内同指纹的 `manual_review` 任务数」；达到 2 时若开售开关仍开，则 `StopByPolicy("policy:streak:<fp>", ...)` 并告警 `fingerprint_streak_pause`。避免同一上游故障持续吃单。
- 仅在新失败落库这一次触发，不在周期清扫里重复触发，避免管理员手动重新开售后被清扫器立刻再关。
- 管理员通过现有 `POST /gpt-recharge/sale-switch` 手动重开即可，系统不自动重开。

### 4.4 人工操作：客服「重新授权」

新增 `POST /admin/gpt-recharge/orders/:id/reauthorize`（support / integration 可用）：

- 仅允许 `manual_review` 任务；把任务转 `awaiting_auth`（与 `reauthorize` 同一 CAS 仓储方法，operator `admin:<id>`，事件 `admin_reauthorize`，备注可带客服工单说明）。
- 语义：客服与买家沟通后，让买家在订单页补交新的 Session 继续充值；保留预占卡密，不退款。
- 管理端 `GptRecharge.vue` 订单详情在 `manual_review` 状态下增加「重新授权（让买家补交 Session）」按钮，二次确认；API 在 `frontend/admin/src/api/gptRecharge.ts` 增加 `reauthorizeOrder`。

### 4.5 人工退款（系统不自动退款，只解锁人工资格）

- `domain/refund_eligibility.go` 扩展：`upstream_failed:unclassified:<fp>` 在**存在有效策略行**（`enabled=true`，任意 action）时视为可退款定性，不再返回 `reason_not_whitelisted`；无策略行仍拒绝。判定通过一个窄端口查询策略表，应用层 `RecordRefundDecision` 与仓储层 `RecordRefundDecision` 同事务复核（沿用现有纵深防御）。
- `order/application/refund/recharge.go` 的 `validDecision` 同步扩展：`unclassified` 裁决需策略行仍有效（与冻结原因、版本、代次、收款行绑定校验全部保留）。
- 其余流程完全复用现有财务链路：财务在买家联系客服后人工发起 `refund-decision` → `begin-refund`（锁收款行、生成 `refund_request_no`、任务 `refund_pending`）→ 支付宝原路退 → `confirm-refund`。不新增系统退款 actor、不新增自动认领代码。
- 文档：更新 `docs/ops/gpt-recharge-manual-review.md` 与 `gpt-recharge-manual-refund.md`，写明「未定性指纹先由集成管理员录入策略定性；买家联系客服后才可发起退款」。

### 4.6 买家侧指引（最小改动）

- 服务端订单摘要（`application/access.go` 的买家视图）新增受控字段 `buyer_hint`（枚举，未知值不展示），取值：
  - `contact_support`：任务 `manual_review` 且指纹有有效 `contact_support` 策略；
  - 其它情况为空（现有 `stage` 已覆盖 `awaiting_auth` 的补交流程）。
  - 不暴露指纹、不暴露上游自由文本。
- 前端 `RechargeOrder.vue`：当 `buyer_hint === 'contact_support'` 时，出口文案改用 i18n 新键 `gptRecharge.exit.manual_review.next_contact_support`（如「该订单的充值通道暂时受限，请凭订单号联系客服，我们会优先为您协助重新充值；如需退款也可向客服提出。」）；现有 QQ / 小红书 / 邮箱 / 在线客服入口卡片已在该出口区域渲染，直接复用。
- 三语 i18n（zh-CN / zh-TW / en-US）同步补齐；`awaiting_auth` 阶段文案核对并明确「提交新的 Session 即可继续充值，无需再次付款」。

### 4.7 提交前会话复检（`SubmitService`）

- `SubmitOptions` 新增可选依赖 `AccountProbe gptcontract.AccountProbe`（wiring 注入现有 `gptaccountprobe.Client`；提交前**不走 60s 缓存**，直接 `Probe(ctx, accessToken)`）。
- 位置：`Submit` 中 `guardAvailability` 通过后、`ClaimSubmit` **之前**（`LoadForSubmit` 只读解密，不推进状态）。
  - 仅会话链路（`boundSession != nil` 且拿到 `accessToken`）执行；legacy 授权链路跳过。
  - 探活成功：按现有流程领取、建单（领取后的凭据加载保持不变）。
  - 探活返回认证失败（`HTTPStatus()==401/403`）：不调用上游、不领取；调用现有 `requeueAuthorization(task, "session_probe_invalid", now)` 把 `queued → awaiting_auth`（已有边），告警 `session_probe_invalid`；买家重交新 Session。
  - 探活不可用（网络错误 / 超时 / 5xx / 其它）：不调用上游、不领取；`deferPreClaim(task, now, "session_probe_unavailable")` 保持 `queued` 延后重试，并告警一次（与现有下单前「探测不可用即拒售」的 fail-closed 语义一致）。
- 错误分类通过 `gptcontract` 中新增的窄接口（`interface{ HTTPStatus() int }`）做 `errors.As`，不向 `application` 泄露基础设施错误类型。

### 4.8 告警补齐（复用现有 `AlertSink.AlertRecharge(kind, taskID, attempt, detail)`）

| kind | 触发 |
|---|---|
| `manual_review_entered` | `PollService.markReview` 成功落库（所有进入人工的单，含未定性新指纹） |
| `session_probe_invalid` / `session_probe_unavailable` | 提交前探活失败（见 §4.7） |
| `policy_applied` | `reauthorize` / `pause_sale` 执行成功 |
| `contact_support_requested` | `contact_support` 策略命中，需要客服跟进 |
| `policy_apply_failed` | 策略执行失败（下轮清扫重试） |
| `policy_pause_sale` / `fingerprint_streak_pause` | 自动停售 |

（告警外推渠道仍是现有 `alert` 日志口径，本期不新增 IM/邮件通道。）

### 4.9 管理端 API 与权限

沿用现有 `/admin/gpt-recharge/*` 路由组（`transport/http/routes.go` 新增 `RegisterAdminPolicyRoutes`），鉴权由上层中间件 + `internal/authz/bootstrap.go` 路径级策略保证：

| 方法/路径 | 语义 | 角色（与现有矩阵对齐） |
|---|---|---|
| `GET /admin/gpt-recharge/failure-policies` | 列出全部策略与全局开关状态 | support / integration / finance |
| `PUT /admin/gpt-recharge/failure-policies/:fingerprint` | 新建/更新（action、note）；校验指纹格式与 action、note 非空 | integration |
| `DELETE /admin/gpt-recharge/failure-policies/:fingerprint` | 停用（`enabled=false`） | integration |
| `GET /admin/gpt-recharge/auto-policy` | 读全局开关 | support / integration / finance |
| `PUT /admin/gpt-recharge/auto-policy` | 开关（`{"enabled":bool}`），写日志 | integration |
| `POST /admin/gpt-recharge/orders/:id/reauthorize` | 客服手动把 `manual_review` 转 `awaiting_auth`（§4.4） | support / integration |

`internal/authz/bootstrap.go` 同步为以上路由补路径种子（object 为 `/admin/gpt-recharge/...`，action 为 HTTP 方法）。策略台账首期不做管理页面；管理端只加订单详情的「重新授权」按钮。

### 4.10 装配、配置与迁移

- `internal/bootstrap/gptrecharge/wiring.go`：构造 `PolicyApplier` 并注入 `PollService`、`ReconcileService`；把 `probeClient` 注入 `SubmitOptions.AccountProbe`（`AccountProbeEnabled()` 为 false 时保持 nil，即不做提交前复检）。
- `gptcontract`：新增策略存储端口（`GetFailurePolicy`、`UpsertFailurePolicy`、`DisableFailurePolicy`、`ListFailurePolicies`、`ActiveFailurePolicy(fingerprint)`、`ListManualReviewFingerprintTasks`、`MarkPolicyContactSupport` 等）与窄接口，由 `gormstore` 实现；不膨胀既有 `Store` 接口。
- 迁移：仅注册新模型，**不写任何策略种子**（指纹策略属于运营决策，由受权 API 在生产显式配置）。
- 前端改动：`RechargeOrder.vue` + 三语 i18n + 订单摘要类型；管理端 `GptRecharge.vue` 按钮 + `gptRecharge.ts` API。

---

## 5. 上线与回滚

**上线（总闸默认开启，策略表为空即零自动动作）**

1. 部署代码：总闸默认 `enabled=true`，但策略台账为空且**不写种子**，除告警外行为不变；
2. 集成管理员用 `PUT failure-policies/:fp` 录入策略并核对，录入即生效；
3. 观察：下一轮 `Reconcile` 按已录入策略处置存量 `manual_review`，日志中可见 `policy_applied` / `contact_support_requested` / 策略动作事件；如需紧急止血可 `PUT auto-policy {"enabled":false}`；
5. 建议初始策略（**由 owner 确认后录入，不写代码**）：
   - `ea0458fb1c0b`（ChatGPT Token 无效或已过期。）→ `reauthorize`：任务 8 自动转 `awaiting_auth`，买家回页面补交新 Session 继续充值；
   - `860376e94c99`（银行卡被拒付：发卡行拒绝）→ `contact_support`：任务 6/7 保持人工审核，买家看到联系客服指引，客服告警；客服可手动「重新授权」让买家换 Session 重试，或转财务退款（该指纹已定性、退款资格已解锁）。

**回滚**：`PUT auto-policy {"enabled":false}` 立即停止全部自动动作（任务保持当前状态，无数据损坏）；`DELETE` 单条策略立即撤销该指纹自动化；注意撤销策略同时会重新锁上该指纹的人工退款资格（此时未退款的单需先恢复策略或按既有异常流程处理）。代码回滚不涉及数据迁移回退（新表可保留）。

---

## 6. 测试策略

- **领域单测**：`FailureFingerprint` 合法性（前缀、12 位 hex、大小写、legacy 原因拒绝）；动作枚举校验；`RefundDecisionEligibility` 对 `unclassified` 的判定在「有/无有效策略」两种输入下的差异。
- **仓储单测（SQLite AutoMigrate）**：策略增改停与唯一索引；`ResumeManualReviewByPolicy` 的 CAS（版本/状态/冻结原因不匹配均失败且无副作用）；`policy_contact_support` 去重键；`RecordRefundDecision` 同事务复核策略有效性的正反用例。
- **应用单测**：`PolicyApplier` 表驱动——各动作 + 开关关闭 + 策略停用 + 未知指纹 + 动作失败告警且任务仍 `manual_review`；重复调用幂等；`Reconcile` 清扫只处理匹配前缀的任务；`contact_support` 不改状态。
- **退款回归**：`BeginRefund` / `validDecision` 既有用例全绿；已定性指纹的 `unclassified` 单可走通 `refund-decision → begin-refund`；无策略指纹仍被拒。
- **提交预检单测**：mock `AccountProbe` —— 成功继续建单；401/403 → `awaiting_auth` 且未调用 `merchant.Create`、卡密未消耗；网络错误 → 任务保持 `queued` 且未调用 `merchant.Create`；probe 为 nil 时行为与现状一致。
- **前端测试**：`RechargeOrder` 在 `buyer_hint=contact_support` 时展示新文案；三语 i18n key 完整性。
- **回归**：B03（自由文本不参与分类）、不自动重放建单、`pending_verification` 不退款不重充、现有全部 `go test ./...` 与前端用例。
- 所有上游调用均 mock，不打真实上游。

---

## 7. 风险与取舍

| 风险 | 缓解 |
|---|---|
| 策略存在被当成「可退款通行证」，导致未联系客服的单被退 | 退款仍必须由 finance 管理员手动点 `refund-decision` + `begin-refund`；策略只是解除 `unclassified` 的双阻断；事件记录 `admin:<id>` 可审计；不提供自动退款代码路径 |
| 策略被误录入/误删 | 台账初始为空（不写种子），只有显式录入的策略才生效；总闸可一键关闭止血；PUT/DELETE 仅 integration 角色；写操作带 note 与操作人；删除后该指纹退款资格立刻收回，未退款单可凭恢复策略重新走流程 |
| 卡拒付单买家一直等 | `contact_support` 在订单页给出明确指引 + `contact_support_requested` 告警给客服；客服可手动重新授权协助重试，或转退款 |
| 买家反复提交失效 Session | 提交前探活拦在 `merchant.Create` 之前，无效会话直接退回 `awaiting_auth`，不消耗卡密与上游失败次数 |
| 即时钩子与清扫并发重复执行 | 全部动作 CAS + 去重键；重复执行 no-op |
| 管理员重开售被健康守卫再次关闭 | 连败止损仅在新失败落库时触发一次；管理员手动重开不被周期清扫覆盖 |

---

## 8. 待审批的决策点（请确认后进入实现）

1. **两条初始指纹策略**：`ea0458fb1c0b → reauthorize`（自动退回待授权，提示买家补交新 Session 继续充值，同一笔已付款订单、无需再次付款）；`860376e94c99 → contact_support`（保持人工审核，订单页提示联系客服，客服可手动重新授权或转财务退款）。是否按此录入（上线后经 API 配置，不进代码种子）？
2. **退款口径落地**：系统无任何自动退款；对「已录入策略（含 `hold`）的指纹」，财务可对 `manual_review` 单手动走 `refund-decision → begin-refund`；未定性指纹继续被拦截（`manual_review` + 告警）。是否同意？
3. **提交前探活口径**：401/403 → 自动退回 `awaiting_auth`；探活不可用（网络/5xx）→ 延后排队，不建单、不扣卡。
4. **客服手动能力**：新增订单详情「重新授权」按钮/接口（support / integration），允许客服在买家联系后将任意 `manual_review` 单退回 `awaiting_auth` 让买家补交新 Session；策略台账首期不做管理页面（受权 API 配置）。
5. **全局自动开关默认开启**（策略台账初始为空，不写种子；可一键关闭止血）；连败止损阈值：30 分钟内同指纹 2 单 `manual_review` 自动停售（管理员可手动重开）。
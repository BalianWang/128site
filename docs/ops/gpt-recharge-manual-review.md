# GPT 充值 · 冻结单人工复核与告警响应手册

> 适用范围：128PLUS 充值链路中「钱已收但结果不明 / 上游拒绝 / 证据冲突」的**冻结单**与**待核流水**，以及线上告警的处置口径。
> 一句话原则：**冻结只增不减，只能由人显式裁决；系统永不自愈放行，也永不自动退款。**

## 1. 你会看到什么信号

| 信号 | 出现位置 | 含义 |
|---|---|---|
| `gpt_recharge_alert`（`kind` / `task_id` / `attempt` / `detail`） | 应用日志 `app.log` | 履约侧告警兜底出口，**目前只落本地日志，没有外部推送**（缺口 I-05） |
| `gpt_recharge_alert` `kind=awaiting_auth_overdue` | 日志 | 单卡在「等上游授权」状态超时（`reconcile.go:424`） |
| 任务 `frozen_reason` 非空（状态可能是 `manual_review`，也可能是 `pending_payment`） | 后台任务详情 / `gpt_recharge_tasks` | 结果不明或冲突，已冻结；买家侧一律显示「人工复核中」（`access.go:300`） |
| `frozen_reason=recheck_inconclusive` | 后台任务详情 | 关单前查证连续失败打上的**临时**标记：任务仍是 `pending_payment`，**不按 `status=manual_review` 过滤能查到**，要按 `frozen_reason` 查；权威实收到达并认领履约时该标记会在同一 CAS 内自动清除并留 `recheck_flag_cleared` 事件 |
| 收款行 `disposition=pending_evidence` | `POST /api/v1/payments/callback` 命中证据缺失 | 收到钱但无法归属到明确订单，进入待核 |
| `recharge_expiry_recheck_failed` | 日志 | 过期单关单前查上游失败（本轮已改为 fail-closed，见 I-01 修复） |
| `gpt_recharge_sale_switch_unavailable` / `..._write_failed` | 日志 | 开售开关读写异常，售前闸可能误判 |

## 2. 冻结单处置（15 分钟响应，24 小时结案）

1. **定位**：`GET /api/v1/admin/gpt-recharge/orders/:id` 看 `status`、`frozen_reason`、`attempt` 历史；`GET /api/v1/admin/gpt-recharge/receipts` 找对应收款行是否 `attributed`。
2. **先查上游，再做判断**：`POST /api/v1/admin/gpt-recharge/orders/:id/query`（只读补查，不改单）。三条结论：
   - 上游明确**成功** → 走上游成功路径（卡已核销则有交付记录），把结论登记到 review；
   - 上游明确**失败**（业务拒绝/参数错）→ 可退款，走 `refund-decision` + 退款手册；
   - 上游**仍不明** → **不得放行**，保持冻结，24 小时后再查一次，累计 3 次不明升级给 integration。
3. **登记复核**：`POST /api/v1/admin/gpt-recharge/orders/:id/review`，body 至少含 `reason`（必填，写结论与依据），建议填 `evidence_ref`（脱敏的查单回执/时间戳）。
   > 注意：`review` **只登记结论**（`poll.go:678-679` `RecordReview` → `RecordAdminReview`），不释放冻结、不授予再次履约权；买家侧看到「人工复核中」是 `frozen_reason` 非空的直接结果（`access.go:295-315（buyerStage 见 :304）`），不是 `review` 造成的。真正的放行/退款要另走对应动作。
4. **买家沟通**：用订单号 + 一句人话结论回复（「已核实上游未到账，正在原路退款，24 小时内到账」）。买家侧看不到 `frozen_reason`，不要指望页面自解释。

## 3. 待核流水（pending_evidence）

1. `GET /admin/gpt-recharge/receipts` 过滤 `disposition=pending_evidence`。
2. 用 `channel_trade_no` 在易支付后台核对：金额、支付时间、备注/附加参数里带的订单号。
3. 能归属 → 按既有「孤儿补归属」路径认领到订单（后台已有入口，别手工写库）。
4. 归属不了且确认是本站收款 → 按重复/异常款处理：`reversal` 或退款手册，登记 `evidence_ref`。
5. 判定为外部误打款 → 登记结论后原路退回，不进订单台账。

## 4. 告警响应等级

| 等级 | 触发 | 响应 |
|---|---|---|
| P1 | 熔断被点亮 / `sale_switch` 读写异常 / 连续 `gpt_recharge_alert` ≥3 条同 kind | 15 分钟内确认，必要时停售（`POST /admin/gpt-recharge/sale-switch`），按 `gpt-recharge-breaker-runbook.md` 处置 |
| P2 | 单笔冻结 / 单笔待核证据 | 当班内处理，24 小时结案 |
| P3 | `awaiting_auth_overdue` 单条、过期单查单失败 | 次一工作日处理，累计同类 ≥5 条升 P2 |

**因为告警没有外呼出口（I-05），当前必须有人定时看日志**：
`ssh … && docker logs dujiao-next-app-1 --since 1h 2>&1 | grep -E 'gpt_recharge_alert|recharge_expiry_recheck_failed|sale_switch'`
建议每日 10:00 / 18:00 各扫一次，扫完在 §6 流水里记一行「无异常 / 已处置」。

## 5. 禁止事项

1. 禁止直接改 `gpt_recharge_tasks.status` / `frozen_reason` 解冻——必须走 review / refund 动作留痕。
2. 禁止把冻结单「重放提交」给上游（结果不明时重放会造成双充）。
3. 禁止把卡密、买家联系方式、上游原文贴进 review 备注或本手册（`evidence_ref` 只写脱敏引用）。
4. 禁止在未做上游查单的情况下判定「失败」并退款——失败判定必须来自上游明确拒绝或渠道无此单。

## 6. 处置流水（仓库外）

VPS `/opt/dujiao-next/backups/manual-review-log.md`：

| 时间(UTC) | task_id / receipt_id | 信号 | 查单结论 | 动作(review/refund/reversal) | 经办 | 结案 |
|---|---|---|---|---|---|---|

## 7. 与其它手册的关系

- 退款金额与渠道操作：`gpt-recharge-manual-refund.md`
- 熔断点亮与恢复：`gpt-recharge-breaker-runbook.md`
- 开售前置检查：`gpt-recharge-open-sale-checklist.md`
- 本轮审计缺口总表：`backups/REVIEW-e2e-recharge-chain.md`（I-05 告警外呼、I-06 反向对账、I-07 本手册）
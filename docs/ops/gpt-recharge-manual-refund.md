# GPT 充值 · 人工原路退款与冲正手册

> 适用范围：128PLUS 充值链路（`/recharge` → 易支付 → 上游代充）的**已收款**退款处置。
> 前提事实：**易支付（epay）没有退款 API**，收款行的 `channel_trade_no` 只能用于「在渠道后台核验」，实际退款动作必须由财务在支付宝商家账户里**原路退回买家**，然后在后台登记凭证。所有留痕都以本手册的字段为准。

## 1. 系统里有哪些落点（先认清，别自己拼）

| 用途 | 端点 | 角色 |
|---|---|---|
| 列出收款行 | `GET /api/v1/admin/gpt-recharge/receipts` | support / integration / finance |
| 认领退款（生成 `refund_request_no`） | `POST /api/v1/admin/gpt-recharge/receipts/:id/begin-refund` | finance |
| 登记退款到账（凭证必填） | `POST /api/v1/admin/gpt-recharge/receipts/:id/confirm-refund` | finance |
| 登记渠道外冲正（买家被渠道反向扣回等） | `POST /api/v1/admin/gpt-recharge/receipts/:id/reversal` | finance |
| 未决退款确证未退 → 解冻 | `POST /api/v1/admin/gpt-recharge/receipts/:id/resolve-unpaid-refund` | finance |
| 可退款裁决（把「失败冻结」标成允许退） | `POST /api/v1/admin/gpt-recharge/orders/:id/refund-decision` | finance |

凭证字段（`gptcontract.RefundProof`，`internal/modules/gptrecharge/contract/refund.go:45-60`）：
`refund_request_no`（必须与认领时逐字一致）、`original_trade_no`（**原渠道 trade_no，禁止填网关单号或商户 UUID**）、`amount`（定点两位、正数）、`currency`（大写 `CNY`）、`channel_refund_no`（渠道有就填）、`evidence_ref`（脱敏后的回执引用）、`verified_at`（UTC ISO8601，财务在渠道后台核验的时间）、`channel_terminated` + `termination_ref`（渠道侧无法退款、已确认终止时置真并给终止凭据）、`operator_id`（由服务端按登录管理员自动填，无需手填也不可伪造）。

## 2. 什么情况下该退、退多少

1. **该退**：收款行 `disposition=attributed`（钱确实到了这单）且订单最终**没有交付**（上游失败 / 冻结后判定不充 / 重复支付多收的那笔）。
2. **不该退**：钱已收且已交付（卡已核销、上游成功）。此时买家诉求走「售后/换卡」，不是退款。
3. **金额口径**：
   - 只退**实收金额**（`receipt.amount`），不掺手续费、不按 SKU 标价退。
   - **不支持部分退款**：系统没有部分退建模；金额必须等于该收款行实收全额。
   - 一笔收款行**只能有一个** `refund_request_no`（唯一索引 `uk_gpt_receipts_refund_request` 兜底）。
4. **重复支付**：同一订单若有两笔 attributed 收款行，**各自单独走一次退款**，不要合并成一笔大额。

## 3. 操作步骤（按顺序，每步都要留痕）

1. **取证**：`GET /admin/gpt-recharge/receipts` 找到目标行，记下 `receipt.id`、`order_id`、`channel_trade_no`（= 易支付 `trade_no`）、`amount`、`currency`、买家联系方式（用 `POST /admin/gpt-recharge/orders/:id/contact` 揭示，会二次确认并留审计）。
2. **渠道核验**：登录易支付商户后台，用 `channel_trade_no` 查到该笔交易，确认「已支付 + 金额一致 + 无既有退款」。
3. **认领**：`POST .../receipts/:id/begin-refund`。系统生成 `refund_request_no`，此单进入「退款中」，**此时不要重复点**（重复会因唯一索引/状态机被拒，但仍会造成两套台账）。
4. **实际退款**：财务在**支付宝商家账户**对买家原路退回（转账/退款），保存回执截图。
5. **登记到账**：`POST .../receipts/:id/confirm-refund`，填齐第 1 节全部字段。`evidence_ref` 写「渠道后台单号 + 回执文件名」，**不要**把买家手机号/邮箱全文写进去（脱敏成 `13***@163.com`）。
6. **告知买家**：用站点既有客服渠道回复，附订单号与退款单号。
7. **入账本手册的流水表**（见 §6）。

## 4. 异常分支

- **退错了（金额/对象错）**：不删记录（系统不允许删收款行）。按「渠道外冲正」`reversal` 登记，再重新认领正确金额；两笔都要留 `evidence_ref`。
- **渠道把款反向扣回 / 买家拒收退回**：`reversal` 登记，`channel_refund_no` 填渠道流水。
- **认领后确认退不出去（余额/账户异常）**：`resolve-unpaid-refund` 确证「渠道未退」，把该行从冻结里解出来，再换路径处理；不得靠改 DB 状态绕过。
- **同一订单反复出现 attributed 收款行**：先按 §2.4 判断是否重复支付；同时报 integration 查上游回调是否有重放（这属于缺陷，不是正常退款项）。

## 5. SLA 与审批

- **认领 → 登记到账：24 小时内**完成；超 24 小时在 §6 流水里写明卡点，并升级给 owner。
- **双人原则（建议，系统未强制）**：认领人与确认人尽量不同人；`RefundProof.operator_id` 由系统按登录管理员自动填，谁操作谁负责。
- **金额 ≥ 1128 元（PRO20 及以上）** 的退款，必须有第二位管理员在流水里签注「已复核」。

## 6. 退款流水（每次退款新增一行，仓库外存放）

写在 VPS `/opt/dujiao-next/backups/refund-log.md`（**不写买家隐私**，只写脱敏引用）：

| 时间(UTC) | receipt_id | order_no | 金额 | refund_request_no | 渠道退款号 | 经办 | 复核 | 结果 |
|---|---|---|---|---|---|---|---|---|

## 7. 禁止事项

1. 禁止直接改 `payment_*` / `gpt_recharge_receipts` / `orders` 表状态来「模拟退款」。
2. 禁止把 `channel_trade_no`、买家联系方式、卡密写进公开记录或仓库。
3. 禁止在渠道后台做「退款」以外的正向操作（如改单金额）。
4. 禁止对**已交付**的单执行退款而不走售后判定。

## 8. 每周对账（10 分钟）

1. `GET /admin/gpt-recharge/receipts` 导出近 7 天 `disposition=attributed` 行。
2. 与支付宝商家账户账单逐笔核对：笔数、金额、退款状态。
3. 差异（本地有、渠道无 / 渠道有、本地无）登记到 §6 流水，并开缺陷跟进——「渠道有、本地无」属于反向对账缺口（见 `backups/REVIEW-e2e-recharge-chain.md` I-06）。
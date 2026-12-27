# GPT 充值熔断运维手册（Task 20）

> 适用范围：`feat/gpt-recharge-session` 分支熔断（原子计数 + fail-closed + 人工恢复）。
> 熔断只控制**新售**：目录、下单、支付三个入口。已发生交易的验款、在途查询、对账、退款、售后一律不受熔断闸影响。

## 1. 熔断在什么位置、由什么持久化

- 状态行持久在 `settings` 表，键：`gpt_recharge_submit_breaker`。行由部署迁移一次性种下（`ON CONFLICT DO NOTHING`，冲突不覆盖既有行）；**新库 / 新部署播种为 `open=true`（默认停售）**，`opened_at` 记 `deploy_seed` 标记以区别故障 Trip 点亮的熔断。运行时 Open 只读，缺行 / 损坏 / 非法计数一律按不可用停售，不会在首次使用时回写默认态。
- **存量库不因本次迁移改值**：迁移只在行不存在时插入；已是 `open=false` 的行不会被翻成停售，已点亮的熔断与恢复留痕也不被重置。
- 状态 JSON（只记类别与计数，**不含** token/session 原文、完整邮箱、卡密、上游自由文本；`uncertain_*` 仅审计留痕）：

```json
{
  "open": false,
  "streak": { "40022": 0, "40012": 0, "upstream_5xx": 0, "throttle_42902": 0 },
  "opened_at": "2026-12-27T01:00:00Z",
  "recovered_at": "2026-12-27T03:00:00Z",
  "recovered_by": "admin:7",
  "recover_reason": "上游已恢复，复核通过",
  "uncertain_at": "2026-12-27T02:40:00Z",
  "uncertain_reason": "trip_write",
  "uncertain_cleared_at": "2026-12-27T03:00:00Z"
}
```

- 该键**不在**通用设置注册表内：通用后台设置 API 不能直写熔断行，不能通过改配置直接放行。
- 所有计数与置位都在 settings 事务（`SELECT ... FOR UPDATE` 行锁；SQLite 由单写连接串行化）内读改写，不存在「读出 +1 再写回」。进程内存不持有跨请求熔断事实，重启后由 settings 重建。

## 2. 停售原因判读

### 2.1 信号与阈值

| 信号 | 触发条件 | 阈值 | 计数口径 |
|---|---|---|---|
| `40022` | 建单上游返回码 40022 | 连续 5 次点亮熔断 | 与其他两类独立计数 |
| `40012` | 建单上游返回码 40012 | 连续 5 次点亮熔断 | 与其他两类独立计数 |
| `upstream_5xx` | 建单上游 HTTP 5xx（500–599） | 连续 5 次点亮熔断 | 只记类别与计数，不记响应体 |
| `throttle_42902` | 建单上游返回码 42902（持续限流） | 连续 3 次点亮熔断 | 独立计数，**不**进三类阈值判定 |

- 计数是「连续次数」，不设时间窗口。某一类失败**不清**其他两类的计数。
- 只有一次新建单被受理成功（`submit_accepted` 口径）才清零全部计数；查询成功、对账成功、复审成功、退款成功等一律不写熔断状态。
- `42902` 单次只发告警，不计三类阈值；连续 3 次才点亮熔断。
- 5xx 信号优先于正文业务码：网关 5xx 响应体里携带的业务码不降级为单笔拒绝；HTML 502、空体 503、截断 JSON 等非 JSON 响应，只要状态码落在 500–599 即计 `upstream_5xx`。每笔失败只归一类、只计一次。
- 未收到 HTTP 响应（连接失败 / 超时 / 拨号错误）记传输故障，HTTP 状态码保持 0、不伪造，不计入任何熔断信号。

### 2.2 告警与结构化事件

- 事件 `breaker_tripped`：字段 `signal`、`streak`；点亮熔断时产生（T19 留空的事件在 T20 补产生点）。
- 告警出口复用既有 `Alerts.AlertRecharge`，kind 口径：
  - `breaker_tripped`：熔断点亮；
  - `breaker_unavailable`：熔断状态读取 / 解析 / 写入失败（含写入结果不确定，fail-closed）；
  - `breaker_write_uncertain_resolved`：一次成功写入 / 受权 Recover 解除了写不确定，不确定事实已并入持久行留痕；
  - `submit_throttle_42902`：单次 42902 限流告警。
- 对外 / 对内可见文案与事件字段只出现类别名、序号、计数，不出现上游自由文本。

### 2.3 两种拒绝口径

- `ErrSaleBreakerOpen`（熔断已点亮）：上游/限流连续失败已达阈值，等待人工核实恢复。
- `ErrSaleBreakerUnavailable`（状态不可用）：settings 读取错误、JSON 损坏、字段类型非法，**或最近一次熔断写入结果不确定**（写是否落地未证实）。**损坏态 / 不确定态一律按已熔断拒绝**，不得当作「未熔断」放行，也不得把「旧行还能读」当成恢复依据。

排查时先看后台只读状态（见 §5.1）与告警 kind，再核对最近 `submit_definite_failure` / `submit_unknown` 事件的 `code` / `signal` 字段。

- 受理成功路径的计数清零（`ClearAllStreaks`）若写失败，只记 `breaker_unavailable` 告警，不回滚已落库的受理事实；该路径的 durable 停售判定仍由 Open 闸与健康门承担，不靠单次清零写成功与否放行。

### 2.4 写入结果不确定（fail-closed 停售）

**触发**：`Trip` / `ClearStreak` / `ClearAllStreaks` / `Recover` 的 settings 写入返回错误（事务回滚、连接中断、坏行导致 fn 报错等）时，本次写是否落地未被证实。进程内随即记下明确的「写不确定」事实（类别 + 时间），在该事实解除前：

- `Open()` / `Status()` / 健康门 `ReadyForSale` 一律返回 `ErrSaleBreakerUnavailable`，新售被拒；
- 已收款的失败证据与人工待办照常落地，不因停售而丢失；
- 旧持久行即使可读、`open=false`，也**不**构成放行或恢复依据。

**解除条件（仅以下两种，读旧行不算）**：

1. 后续一次熔断写入成功（`Trip` / `ClearStreak` / `ClearAllStreaks` 的 Mutate 提交成功），状态重新确定；或
2. 受权 `Recover` 写入成功（含恢复留痕）。

解除时不确定事实（`uncertain_at` / `uncertain_reason` / `uncertain_cleared_at`）并入持久行留痕，并补发 `breaker_write_uncertain_resolved` 告警。

**运维动作**：

1. 收到 `breaker_unavailable`（写入失败 / 写不确定）告警后，先核查 settings 仓储连通性与行完整性（后台只读状态能否读出合法 JSON）；
2. 期间不要靠重启、再读一次配置行、或业务回调自行恢复销售；
3. 仓储恢复后，若不确定由计数类写入引起，下一次成功建单计数 / 清零写入会自动解除；若由 `Recover` 写失败或状态持续不确定引起，按 §4 受权恢复流程处理；
4. 排查该不确定窗口内的在途单：按 §3 待办筛选口径核对，不新增外发。

**重启口径**：进程内写不确定标记重启即失，新实例从持久行重建判读；兜住手段是写失败当时已落 durable 的 `breaker_unavailable` 告警 / 日志与持久行 `uncertain_*` 留痕。收到过该告警的环境，重启后必须先按本节核查仓储健康，再由受权 `Recover` 放行，不得默认恢复销售。

**多实例与重启的强制核对（复审 N1）**：进程内标记不跨实例、不跨重启共享。任何一次部署重启、扩容或切主之后，只要告警台账里存在未配对的 `breaker_unavailable`（没有对应的 `breaker_write_uncertain_resolved`），或持久行 `uncertain_at` 非空而 `uncertain_cleared_at` 为空，就必须按 §4 走受权 `Recover`（或等一次成功写入使状态重新确定），**不得以「新实例读到 open=false」为放行依据**。开放真实收款前，运维必须把这条核对写进上线检查单。

## 2.4 账号核验关闭 = 停售（不是"跳过核验"）

- **硬约束**：上游只接受 Free（无有效订阅）账号充值。所以"读不到订阅状态"与"核验被关掉"是同一件事：都不能放行。
- 配置项 `gpt_recharge.account_probe_enabled`：
  - 缺配置 / 空值 / 看不懂的值 → **启用核验**（默认值即"拦"，不会退化成放行）；
  - 显式 `false` / `0` / `off` → 装配**拒售闸门**（`accountcheck.DisabledGate`），所有充值单一律被拒，等价位「核验不可用」。
- 值班判读：启动日志出现 `gpt_recharge_account_probe_disabled`（**error 级**）即表示充值单会全部被拒，且是**配置造成的**，不是故障。恢复方式：把该键改回 `true`（或删掉）后重启服务；不要用"关掉核验"来临时开通销售。
- 买家侧表现：下单返回 **HTTP 503** + body `status_code=503` + 文案「暂时无法核验账号订阅状态，请稍后重试。」；充值页账号卡显示「暂时无法读取账号信息」，顶部中性警示条提示「下单会被拒绝」。
- **诊断行判读（`gpt_recharge_account_probe`）**：`stage=subscriptions` 出现 `"ok":true` + `"http_status":404` + `"absent":true` 是**正常结论**（该账号没有订阅记录，典型就是 Free 账号），不是故障；只有 `"ok":false` 且带 `error`（`account_probe_http_4xx/5xx/decode/timeout/network`）才是真的读不到。判定表见 `backups/SPEC-account-check.md` §0.1。
- 与熔断的关系：熔断是数据驱动（上游连续失败自动点亮），核验关闭是配置驱动（人工动作）。两者都只拦**新售**，已发生交易的验款、在途查询、对账、退款、售后一律照常。

## 3. 停售后的旧链接收款与对账（必须照常处理）

熔断**不能撤销已发出的支付链接**，也不阻断已收款事实：

- 熔断后仍有买家完成付款的，收款照常走既有验款记账路径（`ApplyRechargeReceipt` / 归属路径），按既定结果矩阵进入 `queued` 或 `awaiting_auth`；不得因为「已停售」而丢账、拒收，或让订单卡在 `pending_payment`。
- 在途订单的主动补查、对账、退款（`BeginRefund` / 落账 / 冲正 / 解冻）继续可用，不走熔断闸。
- 人工跟进在途订单：核对上游状态与收款归属，履约失败仍按既有证据裁决，不在熔断未解除期间新增外发。

### 待办筛选口径

在后台 / 日志中按以下事件与字段筛选，不要凭印象翻单：

- `manual_review_entered`：按 `reason` 字段分布逐类看；`reason` 为受控冻结码，不含上游原文。
- `submit_unknown`：结果不明（超时、无响应、5xx、未识别码），冻结人工，不重发、不退款、不回池。
- `submit_definite_failure`：明确失败，按既有三证据规则（明确失败 + 未消耗证明 + 订单结束）才释放卡。
- 熔断期间这些在途单保持原状态与原卡预占，不因熔断而变更库存或退款。

## 4. 受权开售（显式开售开关）

开售开关是**唯一**的运营侧开售授权：默认关闭，关闭态下目录为空、下单与发起支付均被拒绝。它与上游能力（授权契约）、熔断、运行条件相互独立，**全部满足才放行**——开关不是「一键绕过」，也无法替代其余闸门。

### 4.1 在判定顺序中的位置

`ReadyForSale`（目录 / 下单 / 发起支付三入口共用）按固定顺序判定，任一不满足即停售，后层不放宽前层：

| 序号 | 闸门 | 不满足时 | 说明 |
|---|---|---|---|
| 1 | `gpt_recharge.enabled` 总开关 | `recharge sale disabled` | 部署配置，关闭时装配仍保留存量售后能力 |
| 2 | **显式开售开关**（settings 行） | `recharge sale switch off` | 默认关闭；缺行 / 坏数据 / 读取失败同样停售 |
| 3 | 授权契约能力（`merchant_contract_version` 非空） | `recharge sale blocked: authorization contract unavailable` | 供应商侧事实：契约未声明即视为未提供 |
| 4 | 熔断（`open` / 状态不可用 / 写入不确定） | `recharge breaker open` / `recharge breaker unavailable` | 见 §2 |
| 5 | 运行条件：提交开关、队列、共享限流、共享心跳 | `recharge sale disabled` / `recharge worker not ready` / `recharge worker heartbeat stale` | 队列与 Redis 就绪 |

开关关闭时不触达下游目录 / 订单 / 支付服务，也不消耗 Redis 判定；停售不影响回调验款、原单核查、退款与售后。

### 4.2 端点与权限

| 方法 | 路径 | 允许角色 | 说明 |
|---|---|---|---|
| GET | `/admin/gpt-recharge/sale-switch` | `support` / `integration` / `finance` | 只读：`enabled` / `operator` / `reason` / `updated_at` |
| POST | `/admin/gpt-recharge/sale-switch` | `integration`（仅此角色） | 开启或关闭；`enabled` 必填，`reason` trim 后非空且 ≤ 200 字 |

- 审计先于写入：写审计 `Action = gpt_recharge.sale_switch`、`Object = gpt_recharge/sale_switch`，Detail 记 `enabled` 与 `reason`；**审计失败或无审计出口一律 fail-closed，开关不变更**。
- 写入成功由应用层落结构化日志 `gpt_recharge_sale_switch_changed`，字段固定为 `enabled` / `operator`（`admin:<id>`）/ `reason` / `at`（RFC3339）；开启与关闭各留一条。
- settings 键 `gpt_recharge_sale_switch` 属专用键：通用 `PUT /admin/settings` 直写会被拒绝并提示走本端点。

### 4.3 开启前置条件（复核清单）

开启前必须逐项确认，缺一不可：

1. `gpt_recharge.enabled=true`、`gpt_recharge.submit_allowed=true`；
2. `gpt_recharge.merchant_contract_version` 已填且与供应商给出的契约版本一致；上游 base URL / API key 就位；
3. 熔断状态可读且未点亮（`GET /admin/gpt-recharge/breaker` 返回 `open=false`）；若因新库播种为 `open=true`，先按 §5 受权恢复一次；
4. Worker 在跑：队列启用、限流可达、心跳新鲜（3 个周期内）；
5. 目录四档套餐与卡密库存已就绪（无库存时目录仍可读但下单会被库存规则拒绝）；
6. 退款路径可用：易支付无退款 API，退款只能由网关后台人工原路退，需确认当班可执行。

### 4.4 关闭（立即生效）

- 同一端点 `{"enabled": false, "reason": "..."}`；判定每次读库、不做进程内缓存，**下一次判定即停售**，无需重启或等待。
- 关闭只拦新收款：已付款订单的验款、建单、查询、补交、退款与售后继续按原规则推进。

### 4.5 fail-closed 口径（不得放宽）

- 行缺失 = 关闭；
- `enabled` 字段缺失或类型非法、行不是对象 = 坏数据 → 停售并告警 `sale_switch_unavailable`；
- 读取错误 = 停售并告警；
- **不得**用「新实例读到某行」「重启后状态看起来正常」作为放行依据；开关与熔断写入不确定态的核对口径一致（见 §2.4）。

### 4.6 明确禁止的开售方式

- 不允许直接改数据库 settings 行绕过端点（无审计、无原因，视为事故）；
- 不允许把开售开关当作熔断恢复、授权缺失或运行条件未就绪的替代；
- 不允许在契约版本未声明的情况下开售（等同于「收款后无法充值」）；
- 不允许用通用设置接口写开关键。

## 5. 受权恢复（唯一解闸入口）

- **新环境上线前置**：新库播种即为停售态，上线前必须由 `integration` 角色执行一次 `POST /admin/gpt-recharge/breaker/recover` 并填写留档原因；未恢复前，即使授权、队列、限流、心跳等其余开售条件全部就绪，熔断闸仍拒绝新售。存量库的停售 / 放行状态由迁移保留，不随部署自动改变。

### 5.1 端点与权限

| 方法 | 路径 | 允许角色 | 说明 |
|---|---|---|---|
| GET | `/admin/gpt-recharge/breaker` | `support` / `integration` / `finance` | 只读状态：`open` / `streak` / `opened_at` / `recovered_at` / `recovered_by` / `recover_reason`；不含凭据、邮箱、卡密 |
| POST | `/admin/gpt-recharge/breaker/recover` | `integration`（仅此角色） | 人工解除熔断 |

- POST body：`{"reason":"..."}`；`reason` 经 trim 后必须非空，≤ 200 字（按字符计数）。
- 审计先于恢复落库：写审计 `Action = gpt_recharge.breaker_recover`、`Object = gpt_recharge/breaker`，Detail 记 `reason`，记录经办 adminID 与时间；**审计失败则 fail-closed，恢复不执行**。
- 恢复在同一 `Mutate` 内原子完成：`open=false`、全部计数清零、追加 `recovered_at` / `recovered_by` / `recover_reason`，返回恢复后只读视图。

### 5.2 恢复前置条件（复核清单）

解除熔断前必须逐项确认，缺一不可：

1. 上游故障确实消除：近期新建单上游返回正常，无连续 40022 / 40012 / 5xx / 42902；
2. 受托授权能力就绪：上游提供限于本次交易的受托授权，授权契约判定为 ready；
3. 实际履约链路可走通：队列、限流、心跳、库存就绪，在途单有明确处置去向；
4. 既有销售条件仍独立满足：`gpt_recharge.enabled`、**开售开关（见 §4）**、授权、队列、限流、心跳任一不满足，即使恢复熔断也不会开售。

### 5.3 三入口复核清单

恢复操作完成后，逐项确认三个新售入口的真实行为（由 T21 验收矩阵在真实 PG + Redis 环境留证）：

- **目录**：未开售时返回空 plans，不触达目录服务；
- **下单**：熔断未解除 / 状态不可用时拒绝创建订单，不预占卡、不创建支付记录、不签发链接；
- **支付**：熔断未解除时支付入口 409 拒绝，不触达支付服务。

## 6. 明文红线

- 熔断状态、日志、结构化事件、后台响应、告警 detail 里**不得**出现 token / session 原文、完整邮箱、卡密、上游自由文本。
- `upstream_5xx` 只记类别与计数，不记录响应体。
- `recover_reason` 为人工填写，也不得粘贴凭据原文。

## 7. 明确禁止的放行方式（无自动自愈）

以下任何一种都**不构成**解除熔断的依据，也不允许被系统自动执行：

- 不允许「测试通过」自动放行；
- 不允许重启服务自动解除（熔断状态跨重启保持；写不确定标记进程内重启即失，见 §2.4）；
- 不允许业务成功回调、历史订单成功、对账成功、退款成功自动解闸；
- 不允许把「旧行还能读 / 读出来 open=false」当作写不确定态的恢复依据；
- 无自动半开、无定时自愈、无时间窗口到期自动恢复；
- 不允许绕过受权恢复直接改 settings 配置放行；
- 不允许在授权能力、队列、限流、心跳未确认就绪时，仅凭解除熔断即开售。

## 8. T21 证据位置（占位）

> Task 21 生产验收矩阵（真实 PostgreSQL + Redis，12 项）落地后回填本节证据位置。

- 场景 09（熔断恢复）：并发 5 次 `40022` 熔断；重启、历史成功、计数清零均不解闸；验证其他两类阈值、限流分流、配置读写故障、授权人工恢复。证据位置：`<待 T21 回填：验收报告路径 + 日志段 + 提交 sha>`。
- 场景 10（旧链接到账）：停售后旧链接付款仍验款记账并跟进，不新增外发；原单查询、退款不受熔断影响。证据位置：`<待 T21 回填>`。
- 场景 12（运行依赖）：授权缺失、目录门禁未注入、Redis 故障、Worker 心跳过期逐一验证空目录 / 下单 / 支付无副作用。证据位置：`<待 T21 回填>`。

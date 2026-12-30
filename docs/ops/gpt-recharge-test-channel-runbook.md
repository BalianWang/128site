# GPT 充值测试通道（MOCK001 / 商户 Mock Worker）运维手册

适用范围：生产或预发布环境中，通过内部测试 SKU `MOCK001`（¥0.01）与独立的商户 Mock
Worker 做端到端充值验收。**该通道默认关闭**；任何开启、重置、清理、回滚动作都必须按本手册的
顺序执行，并保留审计与备份。

> 安全红线：
> - 不修改真实四档价格（Plus/PRO5/PRO20/PRO50）、真实 SKU、真实商户号、库存、支付回调与真实履约语义。
> - 不删除生产已支付订单、支付、退款、卡密、GPT 任务等审计数据；`cleanup` 脚本只做只读盘点，
>   Worker 数据重置也必须显式 `--force-reset-worker` + `--backup-id` + Access 凭据。
> - 任何脚本都不打印 API Key、JWT、Access Secret、卡密明文或邮箱；本手册只使用占位符。
> - 不把 `.dev.vars`、`*.sqlite`、`.wrangler/`、`node_modules/` 提交到仓库。

---

## 0. 外部生产闸门（Stage 0）与场景白名单裁决

### 0.1 上线前必须全部成立

在触碰生产配置、域名、WAF、Access、Worker 部署之前，需要确认：

1. 已取得业务、支付/财务、安全与运维的书面放行；明确测试通道的负责人、窗口、数据保留期与回滚责任人。
2. 生产**不**对普通买家暴露 `MOCK001`：公开套餐目录、商品详情、搜索、库存聚合、价格接口均不得出现该 SKU；
   白名单外账号下单必须被拒绝（`test_sku_allowed_account_ids` 为空或下单账号不在列表时 fail-closed）。
3. 真实易支付渠道的最小金额允许 ¥0.01（或配置为 `0` 不限）、币种为 `CNY`、回调地址为生产 HTTPS，
   且费率为 0；真实商户密钥与 Mock 密钥**完全独立**，不得复用。
4. 已准备 Worker 数据备份方案、Access/Service Token 方案、WAF 出口白名单方案，以及 7 天清理与停用窗口。
5. 已完成一次预发布全流程演练（含幂等、重复支付、回调重试、退款/任务终态、重置演练）。

### 0.2 生产允许的 Mock 场景以源码为准（Task 4 裁决）

设计文档（只读历史稿）§8.1/§8.5 的场景数量与清单是早期口径，例如早期曾按
“生产仅 14 个安全场景”描述；**生产可放行的场景集合以
`tools/merchant-mock/src/scenarios.ts` 中的 `PRODUCTION_ALLOWED_IDS` 为准**，危险场景集合以
`DANGEROUS_IDS` 为准，二者都由 Worker 启动/管理面强制校验，脚本
`scripts/verify-gpt-test-channel-config.sh` 会解析同一份 TS 源码。下文数字仅为写作时点快照，
与源码不一致时一律以源码为准（实现时为 19 个允许、12 个危险，见下）。
JCS（JSON Canonicalization Scheme）等已经评审确认的设计项不随本次场景数量勘误而修改。
场景选择、字段及幂等/队列顺序的其他设计稿漂移，见第 6.4 节“设计稿顺序漂移的权威来源”。

当前源码（实现时核对）：

- 生产允许场景 **19** 个：
  `success`、`pending_then_success`、`manual`、`pending_then_failed`、
  `pending_verification_then_success`、`verification_needs_attention`、
  `verification_unpaid_attention`、`success_unpaid`、`verification_unknown_state`、
  `query_wrong_attribution`、`query_wrong_order_no`、`query_missing_in_batch`、
  `query_duplicate_in_batch`、`query_result_conflict`、`create_session_expired`、
  `create_business_rejected`、`create_card_not_found`、`create_card_used`、
  `create_idempotency_conflict`。
- 危险场景 **12** 个（生产配置/队列中出现即视为校验失败）：
  `create_rate_limited`、`create_server_error`、`create_maintenance`、
  `create_card_unavailable`、`create_protocol_invalid`、
  `create_timeout_before_commit`、`create_timeout_after_commit`、
  `create_merchant_disabled`、`query_rate_limited`、`query_server_error`、
  `query_bad_json`、`query_timeout`。

> 说明：早期文档曾写“11 个危险场景”，与当前源码的 12 项不一致。**以源码常量为唯一事实来源**；
> 后续若增删场景，应同步更新设计文档与本手册，而不是反过来让脚本硬编码旧数字。

### 0.3 外部生产闸门执行记录（上线前必须填写）

本仓库的实现与自动化测试**不会、也不能**代替真实生产外部闸门。首次生产/预发布启用前，
由负责人在下表逐项留痕；任一“不通过/未执行”都不得开启 `mock_merchant_enabled` 或导入测试 CDK。
脚本只覆盖其中可由应用侧探测的部分，WAF、Access、Service Token、支付渠道与真实订单对账
必须人工确认（见第 3.3、4、8 节）。

| 闸门项 | 判定证据（命令/工单/截图编号） | 负责人/日期 | 结论 |
| --- | --- | --- | --- |
| 业务/支付/安全/运维书面放行、窗口与回滚责任人 | 工单/审批链接：________ | ________ | 待填写 |
| 公开目录/搜索/详情无 `MOCK001`，白名单外拒绝 | `verify-gpt-test-channel-config.sh` 输出 + 手工搜索记录 | ________ | 待填写 |
| 真实易支付 `min_amount≤0.01`、CNY、HTTPS 回调、零费率 | 后台配置截图与一笔真实回调对账 | ________ | 待填写 |
| Mock/真实密钥独立、双密钥轮换方案 | 密钥管理记录（不得粘贴明文） | ________ | 待填写 |
| Worker `ENVIRONMENT=production`、非占位密钥、场景白名单 | `GET /__admin/api/config` 与 `scenarios.ts` 比对 | ________ | 待填写 |
| WAF 出口白名单（允许/拒绝两个方向） | 第 3.3 节人工 curl 结果 | ________ | 待填写 |
| Access 策略 + Service Token `common_name` 绑定 | 第 3.3 节人工 curl/控制台记录 | ________ | 待填写 |
| 备份、7 天保留、清理与 drain/回滚演练 | 备份 ID、演练工单、`cleanup` dry-run 输出 | ________ | 待填写 |
| 预发布全流程（幂等/40904/限流/批量/待核验/退款） | 契约测试与真实 Worker 验收记录 | ________ | 待填写 |

> 实现阶段在隔离 worktree 完成了本地 Worker 契约测试、Shell 自测与 Go/前端构建；
> 这些结果不等于上表的生产外部闸门结论。若尚未取得放行，上线动作应停在“仅代码合并/部署准备”，
> 不得在生产写入 MOCK001 或开启 Mock 外呼。

---

## 1. 生产准备（不写数据库迁移）

测试通道复用现有充值商品与表结构，**不需要也不允许新增迁移或改表**。

1. 后台编辑**已存在的 GPT 充值商品**（`gpt_recharge.product_id` 指向的商品），在其 SKU 列表中新增：
   - 编码 `MOCK001`、名称建议为“内部测试套餐（勿对外销售）”、价格 `0.01`、币种 `CNY`；
   - 上架/启用状态按测试窗口控制；**二次确认**“该 SKU 仅用于内部验收，不进入公开目录与真实库存/履约”。
   - 若后台存在“销售范围/可见性/会员等级/白名单”等开关，限制为内部测试账号或显式隐藏；不要改动其他四档。
2. 导入**少量** `MOCK001-` 前缀的测试 CDK（例如个位数到十几个），用于验收“卡密占用/释放/幂等”路径。
   生产验收优先通过 Worker 管理队列或指定场景控制行为，避免依赖大量假卡。CDK 导入走既有后台/导入链路，
   不直接 `INSERT` 或 `UPDATE` 生产库。
3. 配置专用 Free 测试账号白名单（`test_sku_allowed_account_ids`），只填验收账号的数字 ID；
   账号必须是可识别的内部测试账号，不使用真实用户。
4. 设置全局日限额 `test_sku_daily_order_limit` 为一个明确的小正整数（例如 `10`）；
   `0` 或负数表示拒绝全部测试单（fail-closed），不是“不限量”。该限额是下单事务外的预检，
   并发请求可能在同一窗口内短暂超出；这是当前明确接受的配额折中，不要将其视为强一致硬上限。
5. 确认真实易支付渠道：`min_amount` 为 `0` 或 `<= 0.01`、`currency=CNY`、费率 `0`，
   `notify_url`/`return_url` 为生产 HTTPS 地址且可被易支付访问。支付渠道的修改通过既有后台完成。
6. 记录验收用例与预期订单号/支付单号的登记位置（建议工单或验收矩阵），便于事后清理与对账。

---

## 2. 配置、密钥与应用重启

### 2.1 `gpt_recharge` 关键配置

在生产配置（如 `config.yml`，权限 `0600`，不提交仓库）中确认以下键；默认值来自
`config.yml.example`：

| 键 | 生产取值/含义 |
| --- | --- |
| `enabled` | 充值总开关；测试通道开启期间为 `true`，停用阶段可关闭。 |
| `product_id` | 第 1 步编辑的现有充值商品 ID。 |
| `epay_channel_id` / `epay_version` | 固定易支付渠道与 `v1` 协议，不自动探测/降级。 |
| `merchant_base_url` / `merchant_api_key` / `merchant_contract_version` | 真实易支付网关；密钥与 Mock 独立。 |
| `mock_merchant_enabled` | Mock 总开关；默认 `false`，开启时才会发起 Mock 外呼。 |
| `mock_merchant_base_url` | 生产必须为 `https://<mock-worker-domain>/api/v1`（**商户 API 前缀 `/api/v1` 不能省略**：Go 客户端在该 base 后拼接 `/third-party/orders/*`，Worker 路由为 `/api/v1/third-party/orders/*`）；不得指向回环地址或与真实商户同 host。健康检查 `/__health` 与管理面 `/__admin/*` 在源站根路径，核验脚本会自动剥离该前缀；若前置网关改写前缀，以实际可达路径为准并在变更记录中说明。 |
| `mock_merchant_api_key` | 与 Worker 的 `MOCK_API_KEY` 一致；**必须与真实 `merchant_api_key` 不同**。 |
| `mock_merchant_contract_version` | 非空且与 Worker 契约一致（例如 `mock-contract-v1`）；为空时通道不就绪。 |
| `test_sku_code` | 固定 `MOCK001`；改成其他值会使测试判定不可用。 |
| `test_sku_allowed_account_ids` | 专用测试账号 ID 白名单；为空即拒绝全部测试单。 |
| `test_sku_daily_order_limit` | 正整数小限额；`0`/负数拒绝全部。 |
| `account_probe_*` | 账号核验上游配置；核验关闭或不可用时按 fail-closed 处理，不是跳过。 |

> 应用还要求 `app.secret_key`、`jwt.secret`、`user_jwt.secret` 为足够随机的生产值。
> 示例配置里的占位弱密钥仅用于本地/CI 结构检查；CI 会注入随机环境变量。**不要为了让
> `check-config` 通过而弱化示例密钥。** 本地手动验证时同样注入：
>
> ```bash
> export APP_SECRET_KEY="$(openssl rand -hex 32)"
> export JWT_SECRET="$(openssl rand -hex 32)"
> export USER_JWT_SECRET="$(openssl rand -hex 32)"
> go run ./cmd/server check-config -c config.yml
> ```

### 2.2 双密钥轮换

`mock_merchant_api_key` 与 Worker 侧 `MOCK_API_KEY` 是同一把共享密钥的两端。轮换时采用“双值过渡”：

1. 先在 Worker 增加新密钥（或使用平台支持的双密钥/滚动配置），确认新密钥可被服务端读取；
2. 再把应用 `mock_merchant_api_key` 切换为新值并重启；
3. 观察一个完整下单/查询周期无 `401`/签名或鉴权失败后，再移除旧密钥。

真实商户密钥、`aes_secret`、`contact_index_secret`、`recovery_code_secret`、
`card_secret_key`、`card_secret_fingerprint_key`、`csrf_secret` 等也必须各自独立；
不得与 Mock 密钥复用，也不得在聊天/工单/日志中粘贴。

### 2.3 配置变更后重建应用容器

`docker compose` 不会因为挂载的配置文件内容变化而自动重建进程。修改 `config.yml` 或注入的
环境变量后，必须执行：

```bash
docker compose up -d --force-recreate app
```

重启后确认健康检查、配置加载日志中没有“测试通道未就绪/契约版本缺失/白名单为空”等
fail-closed 告警，再进行下单验收。

---

## 3. Worker 部署、Access 与网络边界

### 3.1 部署形态与环境变量

Mock Worker 位于 `tools/merchant-mock`，是独立的 Cloudflare Worker（不被 Go 镜像打包，
`.dockerignore` 已排除 `tools/`）。生产要求：

- `ENVIRONMENT=production`（不是 `local`；`local` 仅在回环主机名且本地开发时放行管理面）。
- `MOCK_API_KEY`、`HMAC_PEPPER` 等密钥非空，且不得使用 `local-test-only-*` 前缀占位值。
- 自定义 HTTPS 域名（如 `https://mock-merchant.<example-domain>`）；关闭 `workers_dev`
  与 `preview_urls`，仅通过自定义域名对外。
- `ADMIN_EMAILS` 配置允许的管理员邮箱；如使用 Service Token，配置
  `ADMIN_SERVICE_TOKEN_IDS`（值为 Access Service Token 的 `common_name`）。
- Access 策略覆盖 `/__admin/*`（建议同时覆盖 `/__health` 之外的所有管理路径）；
  业务回调/下单路径 `/api/v1/third-party/orders/*` 不挂管理员 Access，但仍受
  `X-API-Key`、幂等键与 Worker 业务校验保护。

### 3.2 WAF 出口白名单

仅允许生产应用服务器的**实际出口 IP/网段**访问 Worker 的业务域名；拒绝其他来源。
注意容器/NAT/弹性 IP 可能与预期不同，以应用实际出口为准。

### 3.3 人工边界核验（脚本不会自动判定）

`verify-gpt-test-channel-config.sh` 只能从应用侧探测 HTTP 响应与读取配置，**无法验证
Cloudflare 边缘的 WAF 规则、Access 策略、Service Token 绑定或证书/域名状态**。以下步骤必须
由运维在边缘控制台或用真实来源人工执行并留痕。

1. **从允许的生产出口**（在应用主机上）验证业务路径可达且返回业务鉴权错误而非 WAF 拦截：

   ```bash
   curl -sS -o /dev/null -w 'waf_from_allowed_egress=%{http_code}\n' \
     -X POST 'https://<mock-worker-domain>/api/v1/third-party/orders/direct' \
     -H 'Content-Type: application/json' --data '{}'
   ```

   预期：HTTP `400`/`401` 等业务响应（空体或缺少密钥/字段），而不是 Cloudflare WAF
   的 `403` 拦截页或连接超时。**不要**在命令里附带真实密钥做正向建单；正向验收走应用下单。

2. **从非允许来源**（如本地网络/未授权云主机）验证 WAF 拒绝：预期 `403` 或连接被阻断。

3. **Access 浏览器策略**：未携带 Access JWT/Cookie 直接访问
   `https://<mock-worker-domain>/__admin/api/config`，应被 Access 重定向到登录或返回
   `401/403`；授权邮箱登录后可访问。跨源写请求（伪造 `Origin` 且 `Sec-Fetch-Site: cross-site`）
   应被 Worker 拒绝（`403`/`400`，错误信息为固定文案）。

4. **Service Token**：使用正确的 `CF-Access-Client-Id` / `CF-Access-Client-Secret`
   访问管理 API，应返回 `200`；错误或过期的 Token 应返回 `401/403`。Worker 侧还要求
   Access 签发的 JWT 中 `common_name` 命中 `ADMIN_SERVICE_TOKEN_IDS`；仅在边缘配置了
   Service Token 但 Worker 未配置允许列表时，会得到 `40301`。

   ```bash
   curl -sS 'https://<mock-worker-domain>/__admin/api/config' \
     -H "CF-Access-Client-Id: <SERVICE_TOKEN_CLIENT_ID>" \
     -H "CF-Access-Client-Secret: <SERVICE_TOKEN_CLIENT_SECRET>"
   ```

   上述命令中的密钥不要写入 shell 历史或工单；建议通过 `read -s` 或密钥管理注入。

5. **Worker 生产配置与密钥占位**：确认 `ENVIRONMENT=production`、
   `MOCK_API_KEY`/`HMAC_PEPPER` 已设置且非 `local-test-only-*`；`/__health` 返回
   `{"status":"ok"}` 仅表示进程健康，不代表 Access/WAF 已正确。

6. **回调地址**：在易支付后台确认 `notify_url`/`return_url` 是生产 HTTPS 地址，
   且为应用实际可接收的路由；完成一笔 `0.01` 测试单后，按订单号核对支付回调、
   订单状态与 GPT 任务状态。该支付/订单属于审计数据，**禁止直接 DELETE**。

---

## 4. 配置核验脚本（只读）

`scripts/verify-gpt-test-channel-config.sh` 会检查：

- YAML 解析优先使用 PyYAML；本机没有 PyYAML 时，脚本内置的纯标准库解析器仍可处理本项目
  配置用到的缩进映射、块/行内序列、行内映射、引号、注释与 `|`/`>` 块标量。遇到不支持的
  YAML 语法会以退出码 `2` 明确提示安装 `python3-yaml`（可用 `GPT_VERIFY_YAML_BACKEND=stdlib`
  强制走内置解析器做兼容验证）；
- **始终校验已提供的真实商户字段**：`merchant_base_url` 必须为 HTTPS、非回环且不能与
  Mock 地址同 host；`account_probe_base_url` 已提供时执行同样的协议/回环校验；
  真实密钥已提供时不打印其值。`mock_merchant_enabled=false` 时，空的真实地址/密钥不会被
  当作启用态必填项，但只要提供了非法 URL、用户信息或与 Mock 同 host 的地址仍会失败；
- 仅在 `mock_merchant_enabled=true` 时校验固定测试 SKU、账号白名单、日限额、
  Mock 地址/密钥/契约版本、Mock 与真实密钥独立性及生产占位密钥；
- Worker `__health`、`/__admin/api/config` 的 `environment`、`allowed_scenarios`，
  并对照 `scenarios.ts` 判定危险场景是否被误放行；
- 公开套餐、商品列表/详情、搜索中不得出现 `MOCK001`/`0.01`，`plan=mock001`
  不得混入真实档位且其价格必须为 `0.01`。搜索接口没有任何成功响应（HTTP 400/404、
  网络错误或业务错误信封）时，只输出人工核验警告，不会误报“搜索已验证无泄露”；
- 支付渠道按 `page_size=100` + `pagination.total_page` 分页取全量，仅校验**启用中**渠道；
  每个启用渠道必须满足：
  - `fee_rate`、`fixed_fee` 均为 `0`（按 `Decimal` 比较；字段缺失、为空或无法解析都按
    fail-closed 判失败，而不是当作 `0`）；
  - `min_amount` 为 `0`（不限制）或不大于 `0.01`；
  - 目标币种读取 **`config_json.target_currency`**；真实 `PaymentChannel` 结构没有顶层
    `currency` 字段。该字段非空时必须为 `CNY`；未显式配置时不阻断，但输出人工确认警告，
    脚本不会把“未配置”等同于“已验证为 CNY”；
  - 回调地址读取 `config_json.notify_url`、`return_url`（适配器另使用 `success_url`），
    必须是生产 HTTPS 地址，且主机不能是 `localhost`/`127.0.0.1`/`::1`/`0.0.0.0`。
    报告只输出渠道名、字段名与主机名，不输出完整 URL 或商户密钥；
  分页元数据非法、某页不是合法 JSON/数组、或无法确认是否取完时直接失败。
- 后台地址支持源站根或精确的 SPA 挂载路径；Go 配置 `web.admin_path` 的真实默认值是
  **`/admin`**（`internal/config/config.go` 与 `config/config.yml.example` 一致），
  脚本未显式配置时也按 `/admin` 剥离；脚本随后请求
  `/api/v1/admin/payment-channels`；
- 生产环境必须提供 Access JWT 或 Service Token；并输出 WAF/Access/Service Token/回调的
  **人工**核验清单。

退出码：`0` 通过（可能仍有人工步骤与警告）；`1` 存在自动检查失败；`2` 参数/依赖/配置错误；
`3` 通道启用（或显式指定 Worker 地址/期望环境）但无法解析 Worker 地址。

> 当 `mock_merchant_enabled=false`、未提供任何 Worker URL 且未显式传
> `--expected-worker-env` 时，脚本跳过 Worker 远程核验（不按退出码 `3` 失败），
> 但仍执行公开套餐/商品/搜索、支付渠道等检查。这用于停用后的公开面回归；若要在
> 停用状态下仍核验 Worker 管理面，请显式传入 `--merchant-worker-url`/
> `--worker-admin-url`（生产期望下仍需 Access 凭据）。

生产示例（**首选环境变量或 `0600` 密钥文件**，不要把真实值写进命令行、shell history 或仓库）：

```bash
# 密钥文件必须仅当前用户可读写（0600）；脚本会拒绝 group/other 可读的文件。
install -m 600 /dev/stdin /run/secrets/cf-client-id <<'EOF'
<SERVICE_TOKEN_CLIENT_ID>
EOF
install -m 600 /dev/stdin /run/secrets/cf-client-secret <<'EOF'
<SERVICE_TOKEN_CLIENT_SECRET>
EOF

CF_ACCESS_CLIENT_ID_FILE=/run/secrets/cf-client-id \
CF_ACCESS_CLIENT_SECRET_FILE=/run/secrets/cf-client-secret \
bash scripts/verify-gpt-test-channel-config.sh \
  --config /path/to/config.yml \
  --shop-url 'https://<shop-domain>' \
  --merchant-worker-url 'https://<mock-worker-domain>' \
  --worker-admin-url 'https://<mock-worker-domain>' \
  --expected-worker-env production \
  --admin-url 'https://<shop-domain>/admin' \
  --admin-token '<ADMIN_BEARER_TOKEN>'
```

> 本版后台 Bearer Token 仅支持 `--admin-token` 直接传值，因此应仅用于本地临时排障或
> 受控的临时环境；生产执行时优先通过环境/密钥管理与最小权限账号降低暴露面，并在结束后
> 清理 shell history（`history -d` 或禁用历史）与进程列表痕迹（`ps`/`/proc` 可能短暂暴露
> 命令行参数）。Access 凭据已支持上述 `0600` 文件与环境变量输入，不要用命令行值承载它们。

### 4.1 Access 凭据输入方式与优先级

`verify-gpt-test-channel-config.sh` 与清理脚本支持同一套输入渠道（变量名按脚本用途区分）：

| 凭据 | 环境变量（值） | 环境变量指向的 0600 文件 | 命令行文件参数 | 命令行直接值 |
| --- | --- | --- | --- | --- |
| Cloudflare Client ID | `CF_ACCESS_CLIENT_ID` | `CF_ACCESS_CLIENT_ID_FILE` | `--access-client-id-file` | `--access-client-id` |
| Cloudflare Client Secret | `CF_ACCESS_CLIENT_SECRET` | `CF_ACCESS_CLIENT_SECRET_FILE` | `--access-client-secret-file` | `--access-client-secret` |
| Access JWT（仅清理脚本额外使用） | `GPT_VERIFY_ACCESS_JWT`（核验）/ `GPT_CLEANUP_ACCESS_JWT`（清理） | 对应 `*_FILE` | `--access-jwt-file` | `--access-jwt` |

优先级（每层内直接值优先于文件）：**命令行直接值 → 命令行 `--*-file` → 环境变量值 →
环境变量 `*_FILE`**。文件权限必须为 `0600`（`mode & 077 == 0`），否则脚本以参数错误
（退出码 `2`）拒绝；读取时仅去除尾部换行。任何错误与正常输出都不会打印文件内容、JWT 或
Secret（只可能出现文件路径、权限位、主机名等非敏感信息）。

`--admin-url` 可传后台源站根，或 SPA 挂载路径；脚本读取 YAML 的 `web.admin_path`
（未配置时默认 `/admin`），仅在 URL path 精确等于该值（允许尾斜杠）时剥离，然后拼接
`/api/v1/admin/payment-channels`。若后台实际挂载在其他路径（例如 `/custom-admin`），
请同步修改 `web.admin_path` 后再传 `https://<shop-domain>/custom-admin`。URL 中禁止包含
`user:password@host` 形式的用户信息；脚本只输出不含凭据的主机名或通用错误。

若只做本地回环联调，可用 `--expected-worker-env local`；此时 `127.0.0.1`/`localhost`
的 Worker 本地管理面允许无 Access 凭据（仅 `ENVIRONMENT=local` 且回环主机名时成立）。

脚本不打印密钥/token；CI 的 `installer` job 会对本脚本及其自测做 `bash -n`、
`shellcheck -S warning` 并执行 `scripts/tests/verify-gpt-test-channel-config_test.sh`。
`api` job 会执行
`go test ./... -count=1 -coverpkg=./... -coverprofile=coverage.out`
（`-coverpkg=./...` 必须保留：集成/e2e 经依赖调用覆盖到的 `internal/modules` 实现只有跨包
插桩才会计入 profile），再由 `scripts/check-go-diff-coverage.py` 对 `internal/modules`
下新增/改动的可执行生产 Go 行做 90% 差异覆盖率门禁（`*_test.go`、`internal/bootstrap/**`
组合根与生成代码不计入；覆盖率路径会把 `github.com/<module>/...` 归一化为仓库相对路径）。
审计修复完成后在功能基线 `017f72e4` 对应的改动集上复跑，Go 差异覆盖率为
**1091/1095 = 99.63%**（含 SKU 大小写/空白归一与管理筛选归一修复）；后续改动后最终数值以 CI 中
`scripts/check-go-diff-coverage.py` 的实测输出为准。

前端与 Worker 的覆盖率范围需要区分，并非所有 Vue/TS 文件都有覆盖率阈值：

- **Worker（`tools/merchant-mock`）**：`pnpm test:coverage` 执行 Vitest，
  `lines` 阈值为 **90%**。
- **用户端（`frontend/user`）**：Node 内置测试运行器对纯逻辑文件
  `src/api/gptRecharge.ts`、`src/constants/plans.ts` 分别强制
  lines/branches/functions **90%**；Vitest DOM 套件只承担组件/DOM 行为回归，
  其覆盖率阈值为 **0**，不把 DOM 未覆盖的 Node 纯逻辑分支误判为失败。
- **管理端（`frontend/admin`）**：Vitest 仅把 `src/utils/fulfillment.ts`
  纳入覆盖率统计，并按文件强制 lines/branches/functions/statements **90%**；
  Vue 组件（如 `ProductEditModal.vue`）由真实 DOM/组件行为测试覆盖，但不设组件覆盖率阈值。
- **Go**：`internal/modules/**` 下新增/改动的非测试生产可执行行阈值为 **90%**，
  `internal/bootstrap/**` 组合根、生成代码和 `*_test.go` 不纳入分母。

CI 的 `worker` job 执行 Worker 覆盖率命令；用户端、管理端各自的 `pnpm test:coverage`
步骤保留，前端 DOM/组件测试仍作为行为回归门禁。

---

## 5. 契约测试（Go 回环客户端 + 真实 Worker）

Go 侧的 `newLoopbackClient` 是**仅测试用**的 HTTP 客户端：只允许
`http://127.0.0.1:<port>` 与 `http://localhost:<port>`，其余超时、禁止跳转、
`X-API-Key`/幂等头/统一错误信封行为与生产 `NewClient` 完全一致。生产 `NewClient`
仍强制 HTTPS，不允许回环。

在本地启动 Worker 后运行契约测试（CI 的 `mock-contract` job 做同样的事）：

```bash
# 终端 A：写入仅本地测试用的 .dev.vars（已被 .gitignore 忽略）
cat > tools/merchant-mock/.dev.vars <<'EOF'
ENVIRONMENT=local
MOCK_API_KEY=test-mock-key
HMAC_PEPPER=test-pepper
EOF

pnpm --dir tools/merchant-mock install --frozen-lockfile
pnpm --dir tools/merchant-mock exec wrangler dev --ip 127.0.0.1 --port 8787

# 终端 B
MOCK_MERCHANT_URL='http://127.0.0.1:8787' \
MOCK_MERCHANT_API_KEY='test-mock-key' \
MOCK_CONTRACT_REQUIRED=1 \
  go test ./internal/modules/gptrecharge/infrastructure/merchant \
    -run TestMockContract -count=1 -v
```

默认未设置 `MOCK_CONTRACT_REQUIRED=1` 且没有 Worker 时测试为 **SKIP**；设置为 `1`
但环境缺失或请求失败时 `t.Fatal`。覆盖：创建 `201`、幂等重放 `200`、请求体变化
`40904`、业务拒绝不占用幂等且同 key 新 token 可补交、商户禁用 `40301`、限流
`42902` 与 `Retry-After`、批量查询重复/缺失订单号的保留与跳过、
`pending_verification` 的 `checking` 中间态。

> 协议说明：当前商户 API 的 Go 客户端复用的是 `X-API-Key` + `Idempotency-Key`
> 方案，**没有独立的请求 HMAC 签名**；Worker 内部的 HMAC 用于 CDK/邮箱/账号指纹等。
> 若后续商户平台要求请求签名，应在生产客户端与 Worker 契约中同步实现，不能把内部
> 指纹 HMAC 误当成外呼签名。

---

## 6. 测试中产生的数据与清理

### 6.1 只读盘点（默认 dry-run）

`scripts/cleanup-gpt-test-channel.sh` 默认只做只读分析，不写数据库、不调用 reset。
它通过 SQLite URI `mode=ro` + `PRAGMA query_only=ON` 读取：

- `orders` / `order_items`：用 `sku_snapshot_json` 中的 `sku_code=MOCK001` 或
  `plan_type=mock001`（并以快照全文兜底）识别测试单，**真实 PLUS/PRO 单不计入**；
- `payments`：非终态（`success/failed/expired` 之外）的支付；
- `order_refund_records`：退款记录（该表无独立状态列，退款进行中由 GPT 任务
  `refund_pending` 体现），仅列示金额/类型，不删除；
- `card_secrets`：`reserved` 或 `quarantined_at` 非空的占用/隔离卡；
- `gpt_recharge_tasks`：非终态（`succeeded/closed` 之外）任务。

终态订单集合为 `completed/canceled/refunded/delivered`。关键表或阻塞判定列缺失时输出
`NOT_FOUND`、`SCOPE_WARNING` 并将 `scope_unknown=1`，包括但不限于
`orders.status`、`order_items.order_id`/SKU 快照列、`payments.order_id/status`、
`gpt_recharge_tasks.status` 与订单关联列。退款记录是审计/结果数据，
其表或 `order_id` 缺失仍会列示告警，但不会被当作“退款中”阻塞状态；退款进行中由
`gpt_recharge_tasks` 体现。阻塞明细行以 `BLOCKER ` 开头，汇总使用小写 `blocker_count=`。

**卡密盘点独立硬闸（`card_scope_incomplete=1`）**：当传入 `--db` 且实际扫描卡密时，若
`card_secrets` 表不存在、缺少 `status` 列，或 `order_id` 与 `sku_id` 两个关联列同时缺失，
脚本除输出 `scope_unknown=1` 外，还会输出 `card_scope_incomplete=1`。这是比普通“列缺失告警”
更强的阻塞：Worker 远端订单分页只能证明 Worker 侧订单状态，无法替代 Go 业务库的卡密占用/
隔离盘点，因此 `--force-reset-worker` 会在调用 reset 前以退出码 `3` 拒绝（即使远端订单已全部
终态或自然分页穷尽），且不会发送 POST。仅当**完全未传 `--db` 的纯远端模式**才保留
“Go 侧支付/退款/卡密/任务未核验”的显式警告语义（该模式不产生 `card_scope_incomplete`，
但仍受 Worker 远端分页 fail-closed 约束）。

```bash
bash scripts/cleanup-gpt-test-channel.sh \
  --db /path/to/dujiao.db
# 或从配置自动发现 SQLite DSN（需要 PyYAML）：
bash scripts/cleanup-gpt-test-channel.sh --config /path/to/config.yml
```

退出码：`0` 盘点完成（即使存在阻塞）；`2` 参数/依赖/配置错误；`3` 安全闸失败；
`4` Worker 管理请求失败。dry-run 不会发起任何 POST。

### 6.2 强制 Worker reset（仅在前置全部终态后）

Worker 管理面 `POST /__admin/api/reset` 会清空 Worker 的订单、CDK 占用、幂等记录、
请求日志并把场景配置恢复为默认 `manual`；Worker 接口本身支持请求体 `keep_audit=true`
保留 `admin_actions`（同时仅保留本次 reset 审计行）。**当前 `cleanup-gpt-test-channel.sh`
不暴露 `keep_audit` 参数，固定按默认策略发送，即重置时清空历史 `admin_actions`**；若需要
在脚本执行的强制 reset 中保留审计，应在操作前通过 Worker 导出/备份 `admin_actions`，或改用
管理控制台勾选“保留历史 admin_actions”。**该操作不触碰 Go 业务库中的已支付审计数据。**

强制 reset 必须同时具备：

1. `--force-reset-worker` 显式开关；
2. 非空且长度 ≤128 的 `--backup-id`（建议先完成 Worker 数据备份/导出并登记）；
3. Access 凭据优先使用环境变量或 `0600` 密钥文件（详见第 4.1 节）：
   `GPT_CLEANUP_ACCESS_JWT`/`GPT_CLEANUP_ACCESS_JWT_FILE`、
   `CF_ACCESS_CLIENT_ID`/`CF_ACCESS_CLIENT_ID_FILE`、
   `CF_ACCESS_CLIENT_SECRET`/`CF_ACCESS_CLIENT_SECRET_FILE`；
   命令行 `--access-jwt`、`--access-jwt-file`、`--access-client-id`/`--access-client-id-file`、
   `--access-client-secret`/`--access-client-secret-file` 仅用于受控临时排障。优先级为
   CLI 直接值 → CLI 文件 → 环境变量值 → 环境变量文件；文件权限不是 `0600` 时以退出码 `2`
   拒绝，错误信息只含路径/权限，不打印文件内容；
4. `--worker-admin-url`；URL 只允许 `http(s)://host[:port]` 与可选业务前缀，禁止内嵌
   userinfo；`--origin` 若显式提供，必须是不带路径/查询/片段的纯来源；
5. Worker 订单盘点没有未终态订单，且 Worker 响应结构完整、状态可识别。脚本以固定
   `limit=100` 与上一页 `next_cursor` 循环拉取**全部分页**：只有所有页都成功、JSON/形状/
   游标类型合法、`has_more=false` 且 `next_cursor=null` 的自然穷尽，才会把远端订单范围标记为
   已确认（`scope_unknown=0`）。**第一页成功不会把 `scope_unknown` 置为 `0`**；任意一页出现
   网络/HTTP 非 200、JSON 解析失败、`orders` 非数组、`has_more` 非布尔、游标缺失/类型错误、
   重复游标（疑似分页循环）或超过安全页数上限，都会置 `scope_unknown=1` 并停止翻页；
   `--force-reset-worker` 在发请求前以退出码 `3` 拒绝（网络/参数错误分别为 `4`/`2`）。
   传入 `--db` 时，还应确认本地 Go 订单、支付、卡密、充值任务等阻塞项均已终态，且关键表/列
   没有导致 `scope_unknown=1` 或 `card_scope_incomplete=1`；脚本在发请求前拦截，退出码 `3`，
   且不会调用 reset。

脚本会自动携带同源 `Origin`（由管理 URL 推导，可用 `--origin` 覆盖）与
`Sec-Fetch-Site: same-origin` 头；请求体固定为
`{"confirm":true,"force":true,"backup_id":"<id>"}`。Service Token 场景下这些浏览器
写校验头仍按要求发送（边缘 Access 会校验 Service Token，Worker 内的浏览器 Origin
检查对 Service Token 放行，但发送同源头不会有副作用）。

```bash
# 推荐：0600 文件 + 环境变量；不要把 JWT/Secret 写进命令行历史。
install -m 600 /dev/stdin /run/secrets/cf-id <<'EOF'
<SERVICE_TOKEN_CLIENT_ID>
EOF
install -m 600 /dev/stdin /run/secrets/cf-secret <<'EOF'
<SERVICE_TOKEN_CLIENT_SECRET>
EOF

CF_ACCESS_CLIENT_ID_FILE=/run/secrets/cf-id \
CF_ACCESS_CLIENT_SECRET_FILE=/run/secrets/cf-secret \
bash scripts/cleanup-gpt-test-channel.sh \
  --db /path/to/dujiao.db \
  --force-reset-worker \
  --worker-admin-url 'https://<mock-worker-domain>' \
  --backup-id '<backup-YYYYMMDD-HHMM>'
```

需要浏览器 JWT 时改用 `GPT_CLEANUP_ACCESS_JWT_FILE`（或 `--access-jwt-file`）；
Service Token 与 JWT 二选一即可，二者同时提供时按脚本凭据优先级使用。

未提供 `--db` 时，脚本会明确输出：

> `Go payments/refunds/cards/tasks were NOT verified; pass --db for full Go-side precondition inventory.`

此时远端 `GET /__admin/api/orders` 只能核对 **Worker 订单**。Worker reset 不删除 Go
支付/退款/卡密/充值任务审计数据，因此控制器接受“Worker 订单范围完整且无阻塞”的
Worker-only reset；但生产强制 reset 仍强烈建议显式传入 `--db`，完成 Go 侧前置盘点并保留
本地报告。

若 `--db` 缺少 `payments.status`、`gpt_recharge_tasks.status`/关联列、订单快照列等，脚本会
标记 `scope_unknown=1`；在**卡密盘点结构完整**的前提下，若 Worker 远端分页也自然穷尽且无
阻塞，才可能由远端结果兜底。但 `card_secrets` 表缺失、缺 `status`，或 `order_id` 与 `sku_id`
同时缺失属于**独立硬闸 `card_scope_incomplete=1`**：Worker 订单分页无法证明 Go 侧卡密是否
仍被占用/隔离，即使远端清单完整也不得 POST reset，必须先补齐只读库结构或由 DBA/业务方确认
卡密状态。

没有本地数据库、本地扫描不完整，或远端响应无法证明范围时，只要提供了 Worker 管理 URL
与 Access 凭据，脚本会尝试远端只读盘点：远端存在可识别的非终态订单时拒绝 reset；远端
返回合法的 `{"orders": [...]}` 且无阻塞时，才可解除 Worker 订单侧的范围未知。以下情况均按
失败闭合处理，退出码 `3` 且**不发送 reset POST**：

- 远端 JSON 无法解析；
- `orders` 不是数组（例如 `{"orders":{}}`），或 `has_more` 不是布尔值；
- 订单缺少 `status` 或状态不在 Worker 已知状态集合内；
- 游标响应不符合契约：`has_more=true` 时 `next_cursor` 缺失/为空/类型错误，或末页仍返回
  游标；请求参数 `limit` 必须为 `100`，游标通过 `cursor` 传递；
- 出现重复游标（分页循环）、超过安全页数上限（默认 1000 页）；
- 远端查询网络失败、HTTP 非 200，或未提供 Access 凭据导致无法完成远端盘点。

Worker reset 接口的已知业务错误码（最终以 Worker 实现/错误码表为准）还包括：

- `40910`：存在活跃冲突（例如仍有未终态订单或其他进行中的管理写操作），脚本按阻塞处理，
  不得通过重复 force 参数绕过；
- `40001`（HTTP 400）：缺少或非法 `backup_id`；应先补备份并提供长度 ≤128 的有效 ID。

若本地与远端都无法确认范围（例如远端查询失败、返回结构异常，或未提供 Access 凭据），
强制 reset 同样被拒绝（参数/网络错误分别为退出码 `2`/`4`，范围或阻塞安全闸为 `3`）。

> 若脚本因“无法确认测试范围”（如缺少 `order_items.sku_snapshot_json` 列）而拒绝
> 强制 reset，应先补齐只读数据库/快照列，或提供可用的 Worker 远端订单盘点；不要通过
> 删除 Go 数据库记录来“消除”阻塞，也不要绕过备份/Access 校验直接调用 reset。
> 注意：默认 `dry-run` 即使发现阻塞或范围未知也以 `0` 退出（仅输出报告与告警）；
> 这些安全闸只在显式 `--force-reset-worker` 时改变退出码与是否发起 POST。

### 6.3 7 天清理窗口

验收结束后，测试数据按最少保留原则处理：

1. 保留期建议 **7 个自然日**（用于对账、申诉、复盘与审计）；到期后只清理可安全删除的
   Worker 临时状态（经备份与显式 reset 流程），Go 侧订单/支付/退款/卡密/任务等审计数据
   按生产数据保留策略处理，**不做物理删除**。
2. 清理前再次运行 `cleanup` 盘点，确认没有在途单；需要重置 Worker 时执行第 6.2 节。
3. 记录清理时间、备份 ID、操作人、reset 响应中的 `counts`，以及保留/删除范围。
4. `cleanup` 与 `verify` 均在私有临时目录中处理响应/分页/报告，正常结束、参数错误、网络失败或
   提前 `return` 都会经退出陷阱删除临时文件；密钥与完整支付渠道响应不长期落盘。

### 6.4 管理审计、访问日志与 Worker 契约补充口径

以下为本次安全/契约修复的验收口径。**字段名、保留条数与错误码以 Worker 最终实现/最终审计
报告为准；若本节与最终代码不一致，以 `tools/merchant-mock/src` 的实现和错误码表为准。**

- **已认证管理写操作审计**：成功的管理写操作与被业务规则拒绝的写操作都应写入
  `admin_actions`；拒绝记录的 `result=rejected`，`after_json` 只保留结构化错误摘要
  （例如 `code`、`validation_key` 等白名单字段），不得写入请求中的密钥、JWT、Cookie、
  CDK 明文或完整敏感载荷。拒绝历史按有界策略保留（当前实现为全部 `rejected` 记录合计最多保留最近
  **100** 条，成功写操作审计不受裁剪影响），避免无限增长；需要更长合规留存时，应在 reset/清理前导出备份。
- **操作人身份**：`admin_actions.actor` 使用设计规定的已认证身份——Access 场景为
  Access 邮箱或 Service Token ID；系统自动执行的动作使用固定系统身份（如
  `merchant-mock-worker`）。不要用浏览器账号替代机器令牌记录自动化清理。
- **管理审计覆盖边界（已接受取舍）**：`admin_actions` 记录已认证并进入管理命令处理的
  成功写操作与业务拒绝；未认证 `401`、CSRF/Origin `403`、请求体过大 `413`、错误方法或
  未知路由等未进入管理命令处理的拒绝，不写 `admin_actions`，由 Worker 结构化访问日志、
  Access 日志和 `request_id` 关联。场景守卫拒绝属于已进入命令处理的审计事件，其固定系统
  actor 为 `merchant-mock-worker`。若合规要求把边缘/传输层拒绝也落业务审计，应另建无
  可信 Actor 或 Actor 哈希的安全事件表，不能伪造邮箱或 Service Token ID。
- **结构化访问日志**：Worker 访问日志不记录明文邮箱、JWT、Cookie、API Key 或 CDK；
  调用方身份以 **HMAC 摘要哈希（`actor_hash`）** 关联，并记录 `request_id` 等请求追踪字段。
  排障时用 `request_id` 关联边缘 Access 日志与 Worker 日志，而不是在应用日志里还原密钥。
- **错误信封与非规范管理路径**：`/__admin/*`（包括未注册的子路径）同样必须经过 Access 鉴权与
  管理错误信封处理；未知路由返回 `404`/错误码 `40404`，方法不允许返回 `405`/`40500`，
  不应回退成普通前端 HTML 或泄露堆栈。
- **Access JWT 有效期**：Access JWT 必须包含有限数值型 `exp`；缺失、非数值或已过期的令牌
  按未认证处理。Service Token 则按边缘注入的 Client ID/Secret 与 `ADMIN_SERVICE_TOKEN_IDS`
  绑定校验。
- **状态版本与查询语义**：只有管理端实际改变 `step_index` 等推进状态的写操作才递增
  `state_version`；商户侧订单/查询类只读请求不得因查询而推进状态版本。
- **CDK 释放乐观锁与历史孤儿 claim（已接受取舍）**：携带 `expected_version` 或
  `If-Match`、且 CDK claim 已关联到存在订单时，释放操作校验订单版本，版本冲突返回
  `40901`。历史孤儿 claim（缺少 `order_no` 或对应订单不存在）不参与订单版本校验；
  该兼容降级不跳过认证、活跃 CDK 唯一索引、幂等与审计约束，但并发释放同一历史孤儿
  claim 时不会产生订单状态版本冲突。
- **本地库结构缺失与远端分页兜底边界**：`cleanup --db` 仅把 `card_secrets` 表或关键
  关联列缺失作为独立硬闸（`card_scope_incomplete=1`）；其他本地 Go 表/列缺失时，若
  Worker 订单分页能自然穷尽、无 blocker 且卡密结构完整，可由远端结果解除 Worker 订单侧的
  `scope_unknown`。该兜底不能验证 Go 侧支付、退款、卡密或任务表；Worker reset 只清理
  Worker 数据，不删除 Go 业务库审计、订单、支付、退款和卡密数据。
- **控制台分页**：管理控制台的分页游标属于单次页面会话内的游标栈，不跨浏览器刷新持久化；
  刷新后从首页重新开始，避免把已失效或跨会话的 cursor 当成本次请求的有效分页状态。
- **邮箱校验**：管理端邮箱按 `trim` 后的长度与格式校验，长度上限 **255** 字符；前后空白不
  应改变身份匹配结果。
- **设计稿顺序漂移的权威来源**：只读主检出中的设计规格 §8.1/§8.5 若在场景选择、字段、
  幂等/队列/CDK 处理顺序上与实现不一致，以实施计划
  `docs/superpowers/plans/2026-12-29-merchant-mock-production.md` 的 Task 2、Task 4、Task 7
  等步骤、实施勘误以及 `tools/merchant-mock/src` 的实际代码为准（典型顺序为参数校验与
  幂等命中处理先于场景队列消费，测试候选的只读预检/事务内回放与 CDK 占用按 Task 7 口径
  执行）。设计文档位于只读主检出，当前修复 worktree 不直接修改；待维护者按实现计划统一同步。

---

## 7. 停用、排空与回滚顺序

### 7.1 先排空，再关闭测试通道

1. 停止新建测试单：把 `test_sku_daily_order_limit` 临时设为 `0`（或清空
   `test_sku_allowed_account_ids`），使新单 fail-closed；已发起的订单继续走完支付、
   回调、履约/退款，不做强制取消。
2. 观察 `gpt_recharge_tasks`、支付与退款进入终态；用 `cleanup` 脚本确认无
   `BLOCKER`。如必须重置 Worker，按第 6.2 节备份后执行。
3. 关闭 Mock 总开关 `mock_merchant_enabled=false`，并把 `test_sku_code` 相关配置
   （白名单/限额）保持为拒绝状态；重建应用：

   ```bash
   docker compose up -d --force-recreate app
   ```

4. 再次运行 `verify-gpt-test-channel-config.sh`（此时可不带 Worker 远程参数，或按
   实际预期传 `--expected-worker-env`），确认公开面无 `MOCK001`/`0.01`、Mock 外呼已关闭。
5. 在后台把 `MOCK001` SKU 停用/下架（保留记录与审计）；回收/作废剩余测试 CDK；
   按需关闭 Worker 自定义域名、WAF 规则、Access 策略与 Service Token。
6. 完成 7 天保留与对账后，再决定是否下线 Worker 资源、删除 Worker 临时数据。

### 7.2 回滚顺序（严格遵守）

**禁止先回滚 Go 应用/镜像再关测试 SKU**：旧版本可能不识别 `MOCK001` 与测试白名单/
限额逻辑，存在把 `¥0.01` 测试档暴露到公开购买面或错误进入真实履约/支付的风险。

正确顺序：

1. **先关流量**：`test_sku_daily_order_limit=0` 或清空白名单，`mock_merchant_enabled=false`，
   重建应用并验证公开目录/下单已拒绝。
2. **再关商品与卡密**：停用/下架 `MOCK001`，作废剩余测试 CDK；确认公开接口与支付渠道
   不再产生测试单。
3. **排空在途**：等待支付/回调/履约/退款/任务终态；必要时按备份+强制 reset 流程清理
   Worker 临时状态（不删 Go 审计数据）。
4. **最后回滚应用/Worker**：在测试通道已确认关闭、SKU 已停用后，才回滚 Go 镜像/配置；
   Worker 如需回滚，也应在无新增 Mock 外呼后进行。
5. 回滚后重新执行公开目录、价格、支付渠道与真实四档回归（参考
   `gpt-recharge-open-sale-checklist.md` 与验收矩阵），确认真实商品、价格、库存、
   回调和履约语义未被改动。

### 7.3 紧急止血

若发现 `MOCK001` 泄露、`0.01` 被真实用户下单、Mock 外呼异常或密钥疑似泄露：

1. 立即把限额置 `0`/清空白名单并关闭 `mock_merchant_enabled`，重建应用；
2. 后台停用 `MOCK001`，必要时在易支付侧暂停该渠道或拦截异常回调（按既有支付应急流程）；
3. 轮换 `mock_merchant_api_key`、`MOCK_API_KEY` 及可能受影响的加密/HMAC 密钥；
4. 保留订单、支付、回调与日志证据，不要直接删库；按 `gpt-recharge-manual-refund.md`
   等既有手册处理退款/补偿；
5. 事后复盘并补充验收用例。

---

## 8. 验收清单（建议逐项留痕）

- [ ] 公开套餐/商品详情/搜索均无 `MOCK001`、无 `0.01`；`plan=mock001` 仅在白名单与
      开关满足时返回测试档，且不混入真实档位。
- [ ] 白名单外账号、日限额为 `0`、密钥缺失/相同、契约版本缺失、非 HTTPS/回环 Mock 地址
      均被拒绝（脚本退出非 0，且错误信息不包含密钥）。
- [ ] 一笔 `0.01` 测试单走完创建、支付、回调、履约/查询；幂等重放返回同一订单号，
      篡改请求体返回 `40904`；业务拒绝不占用幂等键与 CDK。
- [ ] 限流/商户禁用/批量查询/待核验等场景的状态码、`Retry-After`、订单状态与任务状态符合契约。
- [ ] 真实 PLUS/PRO 单的价格、SKU、库存、支付与履约不受影响；真实易支付回调地址与费率正确。
- [ ] Worker 生产环境、Access/WAF/Service Token、自定义域名与日志/备份满足安全要求；
      人工核验命令与结果已记录。
- [ ] `cleanup` dry-run 输出与实际终态一致；强制 reset 仅在备份、凭据、同源头、无阻塞时执行，
      且响应计数与审计可查。
- [ ] 停用、排空、7 天保留、清理与回滚顺序已执行；未删除生产支付/退款审计数据。

---

## 9. 附：排查速查

| 现象 | 优先检查 |
| --- | --- |
| 应用日志提示测试通道未就绪 | `mock_merchant_enabled`、`test_sku_code`、白名单、日限额、Mock 密钥/契约版本、`account_probe_*`。 |
| 下单返回商户鉴权失败 `401` | 两端密钥是否一致、是否完成双密钥轮换、Worker `ENVIRONMENT` 与 `MOCK_API_KEY`。 |
| 管理 API `40101` | Access JWT 缺失/过期/签发方或受众不匹配；Service Token 需边缘注入 JWT 且 `common_name` 在 `ADMIN_SERVICE_TOKEN_IDS`。 |
| 管理 API `40301` | 浏览器邮箱不在 `ADMIN_EMAILS`，或 Service Token 的 `common_name` 不在 `ADMIN_SERVICE_TOKEN_IDS`。 |
| 写 reset 返回 `40910`（管理冲突） | 仍有非终态 Worker 订单或活跃 CDK；强制清理需要 `force=true` 与有效 `backup_id`，缺失备份 ID 返回 `40001`。Go 侧阻塞由 `cleanup` 脚本先行拦截。 |
| 公开目录仍出现 `MOCK001` | SKU 是否误上架/可见性未隐藏、缓存/CDN 未刷新、`product_id` 指向错误商品；先关开关与限额再排查缓存。 |
| `check-config` 本地失败 | 示例弱密钥导致；注入随机 `APP_SECRET_KEY/JWT_SECRET/USER_JWT_SECRET`，不要改示例。 |
| 脚本提示缺少 PyYAML | 脚本已内置纯标准库 YAML 子集解析器，一般无需安装；仅在遇到不支持的 YAML 语法时按提示安装 `python3-yaml`（临时环境，勿提交）或改用 `GPT_VERIFY_YAML_BACKEND=stdlib` 可解析的子集。CI 由 `python3-yaml` 提供。 |

Go 订单/任务状态口径：

- 订单终态：`completed`、`canceled`、`refunded`、`delivered`；`partially_refunded`、
  `fulfilling`、`paid`、`pending_payment`、`partially_delivered` 等仍视为未完成。
- GPT 任务终态：`succeeded`、`closed`；`refund_pending`、`manual_review`、`verification`、
  `processing` 等均为未完成。
- 支付终态：`success`、`failed`、`expired`。
- 卡密占用：`status=reserved` 或 `quarantined_at` 非空（隔离不释放占用）；`used`、
  `available` 为非占用。退款表 `order_refund_records` 没有独立状态列，退款进行中以
  GPT 任务 `refund_pending` 为准。

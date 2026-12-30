# 生产实例隐藏测试 SKU + Merchant Mock Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 按 v4 设计在生产实例上提供仅 `MOCK001` 可见/可用的 0.01 元测试充值链路，真实四档保持不变，Mock Merchant 由 Cloudflare Worker + SQLite DO 承载。

**Architecture:** 在现有模块化单体中增加窄 `RechargeTestChannel` 策略端口与 `RoutingMerchant` 包装器；测试 SKU 复用生产充值商品/订单/支付表，通过卡前缀、保留 UUID 前缀和订单快照区分真实/Mock 通道；商品公开读链路先裁剪可见 SKU 再聚合；Mock Worker 独立在 `tools/merchant-mock/`，不进入 Go 构建。测试单不写真实熔断/商户槽，经营报表与分销佣金默认排除。

**Tech Stack:** Go 1.26.5（仓库现有）、Vue 3 + TypeScript + pnpm 10.34.3 + Node 24.11.1 + Vitest、Cloudflare Workers + Wrangler 4.x + SQLite Durable Object + `@cloudflare/vitest-pool-workers` 兼容 Vitest 3.x。

**Spec:** `/Users/wsd/Data/128plus/docs/128site-merchant-mock-design.md`

## Global Constraints

- 不修改真实四档 `PLUS/PRO5/PRO20/PRO50` 的价格、SKU、商户、库存、回调、履约语义。
- 不在生产执行 429/5xx/连接超时/畸形响应/断开连接等危险场景；Worker `ENVIRONMENT=production` 硬拒绝危险场景，普通业务 4xx 场景允许做安全验收。
- 不把真实客户 session、accessToken、CDK 发给 Mock；Mock 仅接收专用 Free 测试账号 session 与假 CDK，原始 token/Cookie/API Key 永不落库/日志。
- Go 日志只使用 `internal/logger.Infow/Warnw/Errorw` 结构化字段，禁止打印 token、邮箱、CDK、API Key、上游自由文本。
- 新/改核心 Go 文件语句覆盖率 ≥ 90%；Worker 新代码行覆盖率 ≥ 90%（`coverage.thresholds.lines` 强制失败）；前端新增纯逻辑测试覆盖全部分支。
- 不引入新 Go 依赖、独立数据库/Redis、URL 签名令牌系统、多维限流桶或定时清理 Worker。
- 所有测试先失败后实现；每个 Task 独立提交，提交信息遵循仓库 conventional commits。
- **阶段 0 前置闸门**：开工/上线前必须完成 Task 0 的真实上游拒绝占键探测并记录；结论与 Mock 策略不一致时冻结补交验收并先修订设计，不直接上线。
- 生产配置示例默认关闭测试通道；`config.yml.example` 必须通过构建后的 `check-config`（`go run ./cmd/server check-config -c config.yml.example`）。
- 当前工作区已有未提交的前端 UI 调整；Task 12/13 不得覆盖或混入这些改动，提交只暂存本任务自身 hunk/文件。

## File Structure

```text
tools/merchant-mock/                         # 新建，独立 pnpm/Wrangler 子项目
  package.json, pnpm-lock.yaml, tsconfig.json, wrangler.jsonc, vitest.config.ts, .dev.vars.example, .gitignore, README.md
  src/{worker,merchant-do,contract,scenarios,admin-auth,admin-api,admin-html,redact}.ts
  test/{contract,scenarios,admin}.test.ts + test/env.d.ts
internal/modules/gptrecharge/contract/{testchannel,checkout,merchant,ports,account}.go
internal/modules/gptrecharge/application/testchannel/service.go
internal/modules/gptrecharge/application/accountcheck/{service,sessiongate,disabled}.go
internal/modules/gptrecharge/infrastructure/merchant/{client,loopback}.go
internal/modules/gptrecharge/infrastructure/routingmerchant/router.go
internal/modules/gptrecharge/application/{submit,poll,reconcile,breaker}.go
internal/modules/gptrecharge/transport/http/orders.go
internal/modules/gptrecharge/transport/http/orders_contract_test.go + internal/bootstrap/gptrecharge/recharge_cards_test.go
internal/app/container/container.go + internal/bootstrap/{order,gptrecharge}/wiring.go
internal/modules/order/application/{order_service.go,order_service_query.go,reseller_pricing.go}
internal/modules/order/{contract/types.go,infrastructure/gormstore/order_store.go,transport/http/admin_handler.go}
internal/modules/catalog/product/transport/http/{public_view.go,public_stock.go}
internal/modules/catalog/product/application/write/{skus.go,update.go}
internal/modules/catalog/product/store/gormstore/product_store.go
internal/modules/content/integrationtest/http/public_integration_test.go
internal/modules/reporting/{domain/query.go,transport/http/query.go}
internal/modules/dashboard/{contract/ports.go,application/service.go,transport/http/admin_handler.go,infrastructure/gormstore/{sql,overview,trend,profit,product,channel,store}.go}
internal/modules/affiliate/application/commission.go
internal/constants/constants.go + internal/bootstrap/database/migrations/{migrations.go,registry.go}
internal/config/config.go, config.yml.example
frontend/user/src/{constants/plans.ts,api/gptRecharge.ts,views/Recharge.vue}
frontend/user/tests/{planSelection,gptRecharge}.test.ts + tests-dom/recharge.test.ts
frontend/admin/src/utils/fulfillment.ts + views/admin/components/ProductEditModal.vue
scripts/{verify-gpt-test-channel-config,cleanup-gpt-test-channel}.sh + scripts/tests/*_test.sh
.github/workflows/ci.yml, .gitignore, .dockerignore, docs/ops/gpt-recharge-test-channel-runbook.md
```

## Review Focus

1. **隐藏 SKU 泄露与写路径冲突**：四档+MOCK001 同时活跃时，商品列表/详情/会员价/库存/分销定价/`products.price_amount`/`%MOCK001%` 搜索/文章关联卡均不出现 `MOCK001` 或 0.01；只有 MOCK001 活跃时商品公开不可见（主站与分销一致）。（Task 8 测试）
2. **门禁与幂等重放顺序**：关闭通道、空白名单、探测不可用、配额超限时，同 RequestKey 旧测试单仍返回原单；新单被拒不得取消旧单、写父/子单或预占卡密；`sku` 与 `sku_id` 同一门禁；已建 Mock 任务补交时非白名单 token 不得发 Mock。（Task 7/9 测试）
3. **测试失败/混合批次不影响真实销售**：Mock 失败不增真实熔断、Mock 成功不清真实计数、Mock egress 不用 `merchant-%d`；Reconcile 同批 `[realUUID, mockUUID]` 分两次取槽/调用；Mock 熔断行已播种且 uncertain 隔离。（Task 10 测试）
4. **Worker 生产硬限制与敏感信息**：危险场景清单硬拒绝，普通 4xx 安全场景允许；日志/管理导出/错误响应不含 token、Cookie、API Key、完整邮箱或 CDK；无/超长 `Idempotency-Key` 与 JCS 幂等符合契约。（Task 2/4/5 测试）
5. **场景与乐观锁真实行为**：40402 走 `upstream_unknown`+卡预占；Go 侧 failed 原因带 **12 位**指纹且不隔离卡（Worker 只返回受控 failed）；`manual` 30 分钟边界由 Go 时间注入验证；队列一次性消费使会话过期补交成功；纯 Query 步进不改 `state_version`，状态/终态变化才递增。（Task 3/4/7/10 测试）

---

### Task 0: 阶段 0 真实上游幂等拒绝探测（前置闸门）

**Files:** 不改代码；探测记录写入变更单/运行记录，并回填到 Task 14 Runbook。

- [ ] 在真实上游（非 Mock）按供应商确认的安全探测请求发送一次会被拒绝的 `POST /third-party/orders/direct`，带新 `Idempotency-Key`，记录请求时间、键、HTTP 状态、错误码、上游订单号是否为空；随后用同 key 提交修正后的同一意图请求（若可能产生真实订单，必须使用已批准的测试卡/测试账号并在结束后按退款/作废流程处理），记录是否 200 重放、40904 冲突或正常新建。
- [ ] 将结果写入记录并判定：若“拒绝不占幂等键”成立，继续本计划；若拒绝已占 key 或行为不确定，停止实施补交验收路径，修订设计为“会话过期补交使用派生次级幂等键”并重新评审。
- [ ] 确认生产支付渠道 `min_amount≤0.01`、币种 CNY、回调地址为生产；任一不满足则先处理渠道配置，不开始上线步骤。

---

### Task 1: Mock Worker 脚手架、完整 SQLite schema、基础路由与测试运行时

**Files:**
- Create: `tools/merchant-mock/package.json`, `pnpm-lock.yaml`, `tsconfig.json`, `wrangler.jsonc`, `vitest.config.ts`, `.dev.vars.example`, `.gitignore`, `README.md`, `test/env.d.ts`
- Create: `tools/merchant-mock/src/{worker,merchant-do,redact}.ts`
- Test: `tools/merchant-mock/test/contract.test.ts`

**Interfaces:**
- Consumes: 无。
- Produces: Worker 路由 `POST /api/v1/third-party/orders/direct|query`、`GET /__health`；`Env { MERCHANT_MOCK: DurableObjectNamespace; MOCK_API_KEY: string; HMAC_PEPPER: string; ENVIRONMENT: "local"|"production"; TEAM_DOMAIN?: string; POLICY_AUD?: string; ADMIN_EMAILS?: string; ADMIN_SERVICE_TOKEN_IDS?: string }`；DO 方法 `fetch(Request): Promise<Response>`；`redact.ts` 导出 `hmacHex(pepper, domain, value): Promise<string>`（64 位 hex）。
- `package.json` scripts：`test=vitest run`、`test:coverage=vitest run --coverage`、`typecheck=tsc --noEmit`、`dev=wrangler dev --local`、`build=wrangler deploy --dry-run`；devDependencies 用 `pnpm add -D -E` 精确锁定 `vitest` 与 `@vitest/coverage-v8` 同一 3.x 版本、`@cloudflare/vitest-pool-workers` 兼容版本、`wrangler` 4.x、`jose`、`typescript` 并提交 lockfile（先校验 peerDependencies）；`workers_dev:false`、`preview_urls:false`、`routes` 生产入口、`new_sqlite_classes` migration。
- `vitest.config.ts` 使用 `defineWorkersConfig` 指向 `wrangler.jsonc`，测试跑在 Workers pool；`coverage.thresholds.lines=90`；`test/env.d.ts` 引用 `cloudflare:test` 类型。
- `ensureSchema()` 一次性创建 v1 全部表/索引：`mock_meta`、`mock_config`、`orders`（含 `step_index/state_version/manual_override/payment_confirmed/subscription_verification_state/token_*_hmac/token_field_names` 等）、`idempotency_records(api_key_id,key)` 主键、`cdk_claims`（`WHERE released_at IS NULL` 的活动 CDK 部分唯一索引）、`request_logs`（滚动保留 500 条及清理索引）、`admin_actions`（action/before_json/after_json/actor/created_at）；建表幂等。

- [ ] **Step 1: 写失败测试**：`GET /__health` 200 `{"status":"ok"}` 无敏感头；无/错误 `X-API-Key` 访问 direct 分别 401 `40106`/`40107`（先鉴权再限 body）；错误 envelope 固定 `{"code":..,"message":"固定脱敏","data":null}`；2 MiB 上限 413、错误 Content-Type 415、未知路由 404 `40400`、方法不支持 405+`Allow`；`X-Request-Id` 仅接受 `[A-Za-z0-9._:-]{1,64}` 否则生成；`wrangler.jsonc`/`vitest.config.ts` 配置字段与 DO 初始化可重复；测试环境 `transactionSync` 可运行。
- [ ] **Step 2: 运行确认失败**：`cd tools/merchant-mock && pnpm install && pnpm test -- test/contract.test.ts`。
- [ ] **Step 3: 实现**：按 `wrangler.jsonc` 声明 `MerchantMockDO`（`idFromName("global")`）；constructor 用 `blockConcurrencyWhile(ensureSchema)`；`worker.ts` 校验 `ENVIRONMENT`、常量时间比较 API Key、限制体/Content-Type/路由/方法；`redact.ts` 用 WebCrypto HMAC-SHA256；响应带 `X-Request-Id`/`Cache-Control: no-store`；日志结构化只含 `event/request_id/route/status/duration_ms`。
- [ ] **Step 4: 运行通过并检查覆盖率**：`pnpm test:coverage` 强制阈值通过；`pnpm typecheck`、`pnpm build` 通过。
- [ ] **Step 5: Commit**：`git add tools/merchant-mock && git commit -m "chore(merchant-mock): scaffold worker, schema and test runtime"`

---

### Task 2: 创建订单契约、RFC8785/JCS 幂等、CDK 占用与错误码

**Files:**
- Create: `tools/merchant-mock/src/contract.ts`
- Modify: `tools/merchant-mock/src/merchant-do.ts`
- Test: `tools/merchant-mock/test/contract.test.ts`

**Interfaces:**
- Consumes: Task 1 DO、`hmacHex`、Worker 路由。
- Produces: `POST /orders/direct` 成功 201/重放 200，成功信封 `data:{order_no,card_key,order_type:"card_key",plan_type,email,status:"pending",message}`；`order_no=00000000-0000-4000-8000-<12hex>`；`plan_type` 由 CDK 前缀 `PLUS/PRO5/PRO20/PRO50/MOCK001` 推导；错误码映射含 40106/40107/40301/40005–40008/40009/40012/40020/40022/40024–40027/40402/40902/40903/40904/42200/42902/50300/50001，所有错误带 `data:null`。
- `normalizeRequestHash(body: unknown): Promise<string>` 严格 RFC 8785/JCS：保留 `null`（不得删字段）、对象键排序、数组保序、字符串 NFC、数字按 JCS 序列化、拒绝非有限数；SHA-256 在 `transactionSync` 之外 `await`，事务内不得 await。
- 创建顺序固定：鉴权/大小/JSON → **字段与格式校验**（必填 `user.email`/`account.id`、`orderType`、token 字段、`Idempotency-Key` 格式）→ 按 `(api_key_id, Idempotency-Key)` 查幂等记录（命中直接返回原快照，不消费队列、不推进步骤）→ 未命中才原子消费队列/选场景 → CDK/冲突检查 → 写订单/幂等记录/CDK claim → 提交业务事务 → 独立同步事务写 `request_logs`（拒绝请求也有日志）。`Idempotency-Key` **缺失合法**：不查不写幂等记录、不去重、允许重复建单；存在时去空白后必须 1–128 字节（空字符串/纯空白也 42200）。仅成功受理写幂等记录；拒绝不写订单/幂等/CDK；原始 token 不落库，`token_meta_json` 只存存在标记+HMAC+`hmac_version:"v1"`。

- [ ] **Step 1: 写失败测试**：首次 201、同 key 同内容 200 原 `order_no` 且不消费新武装队列、同 key 不同内容 40904 无副作用且有日志、同 CDK 不同 key 40902/40903、`MOCK001-MOCK-SUCCESS-0001`→`mock001`+保留 UUID 前缀；42200 字段/格式错误请求不消耗已武装队列；缺 `Idempotency-Key` 允许且允许重复建单、空/纯空白 key 42200；缺 `email/account.id` 42200；缺 access/session 映射 40005–40008，格式/过期映射 40024–40027；`40301` 建单拒绝；`42902` 带 `Retry-After`；非字符串/空白/超 128 字节 `Idempotency-Key` 42200；空 body/坏 JSON 42200；JCS 固定向量覆盖 `{"a":null}` 与 `{}` 不同、NFC、转义、整数/小数/科学计数/`-0`；持久化行无 token 原文、日志无 token/CDK/完整邮箱。
- [ ] **Step 2: 运行确认失败**：`pnpm test -- test/contract.test.ts`。
- [ ] **Step 3: 实现**：`contract.ts` 放纯校验/JCS 序列化/错误构造；DO 单次 `transactionSync` 完成幂等查/写、CDK claim、订单插入、首响应快照，日志在业务结束后的独立事务写；`hmacHex` 域分隔 `mock:token:v1:`/`mock:account:v1:`/`mock:card:v1:`。
- [ ] **Step 4: 运行通过并检查覆盖率**：`pnpm test:coverage`；`pnpm typecheck`。
- [ ] **Step 5: Commit**：`git add tools/merchant-mock && git commit -m "feat(merchant-mock): implement create order contract and JCS idempotency"`

---

### Task 3: 查询订单契约、批量语义与日志摘要

**Files:**
- Modify: `tools/merchant-mock/src/contract.ts`, `src/merchant-do.ts`
- Test: `tools/merchant-mock/test/contract.test.ts`

**Interfaces:**
- Consumes: Task 2 订单/幂等/日志表。
- Produces: `POST /orders/query` 接受字符串或 1–100 字符串数组；单笔不存在 40403；批量保持原顺序/重复项/跳过不存在项，全未匹配 `[]`；同一 HTTP 内重复 UUID 只推进一次 `step_index`；故障响应不推进；完整响应字段（spec §8.2）与北京时间格式 `YYYY-MM-DD HH:mm:ss`；`order_no` 缺失/空/超 100/非字符串 42200；`request_logs` 写原始条数 `order_count`、`first_order_no`、含重复项的 `order_nos_hash`；纯 `step_index/updated_at` 变化不递增 `state_version`，仅状态/终态/手动覆盖改变递增。

- [ ] **Step 1: 写失败测试**：创建两笔订单，单笔/批量 `[A,B,A]` 返回顺序与重复项、A `step_index` 仅 +1；不存在跳过/全不存在 `[]`/单笔 40403；空/101 项 42200；纯 pending 步进 `state_version` 不变，pending→success/failed/verification 递增；终态稳定；日志摘要含重复项且不含完整 body/CDK/token。
- [ ] **Step 2: 运行确认失败**：`pnpm test -- test/contract.test.ts`。
- [ ] **Step 3: 实现**：DO 事务按去重 UUID 计算步数再按原顺序组装；查询日志独立事务；`verification_state` CHECK 允许 `succeeded` 但本地业务只按白名单识别，未知值视为 unrecognized。
- [ ] **Step 4: 运行通过并检查覆盖率**：`pnpm test:coverage`；`pnpm typecheck`。
- [ ] **Step 5: Commit**：`git add tools/merchant-mock && git commit -m "feat(merchant-mock): implement batch query contract"`

---

### Task 4: 场景引擎、一次性队列与生产危险场景硬限制

**Files:**
- Create: `tools/merchant-mock/src/scenarios.ts`
- Modify: `tools/merchant-mock/src/merchant-do.ts`, `src/contract.ts`
- Test: `tools/merchant-mock/test/scenarios.test.ts`
- Modify: `/Users/wsd/Data/128plus/docs/128site-merchant-mock-design.md` §8.5（同步生产安全 4xx 清单）

**Interfaces:**
- Consumes: Task 2/3 DO。
- Produces: 场景注册表/参数 schema；优先级 `manual_override > 一次性 next_scenario_queue > CDK 命名匹配 > default_scenario`；CDK 正则 `^(PLUS|PRO5|PRO20|PRO50|MOCK001)-MOCK-([A-Z0-9_]+)-(\d+)$`；`DANGEROUS_SCENARIOS`（429/5xx/超时/畸形/断开/延迟参数）与 `PRODUCTION_ALLOWED_SCENARIOS`（安全成功/轮询/核验 + 普通业务 4xx：`create_session_expired`、`create_business_rejected`、`create_card_not_found`、`create_card_used`、`create_idempotency_conflict` 及对应安全查询场景）；`assertScenarioAllowed(env, scenario, params)`；生产双层校验（Worker 入口+DO 选场景前），危险场景拒绝 42200 并记审计；完整查询场景矩阵按 spec §8.4；失败原因指纹 12 位。

- [ ] **Step 1: 写失败测试**：队列武装 `create_session_expired` 首次被拒后同 key 换 token 重试成功（队列已消费）；`MOCK001-MOCK-PENDING_THEN_SUCCESS-0001` 按步骤推进；`manual` 首次保持 pending；查询矩阵覆盖 `pending_then_failed`（返回失败且不隔离卡；12 位指纹由 Go 侧断言）、`verification_*`（needs/unpaid/unknown）、`success_unpaid`、`query_wrong_attribution`、`query_missing_in_batch`、`query_duplicate_in_batch`、`query_result_conflict`；生产拒绝所有 `DANGEROUS_SCENARIOS`，允许安全成功/轮询/核验及普通业务 4xx；未知参数 42200；纯查询步进不改/关键状态改变 `state_version`。
- [ ] **Step 2: 运行确认失败**：`pnpm test -- test/scenarios.test.ts`。
- [ ] **Step 3: 实现**：`scenarios.ts` 场景注册表、严格参数校验（未知参数拒绝）、纯函数 `evaluate(order, scenario, stepIndex, params, env)`；DO 创建事务在幂等检查之后选场景并原子消费队列；查询故障在状态计算前返回且不推进；同步修订设计 §8.5 允许清单。
- [ ] **Step 4: 运行通过并检查覆盖率**：`pnpm test:coverage`；`pnpm typecheck`。
- [ ] **Step 5: Commit**：`git add tools/merchant-mock` + 设计文档修改 `git commit -m "feat(merchant-mock): add scenario engine and production guard"`

---

### Task 5: 管理面 Access 校验、状态机 API、控制台与 Worker CI

**Files:**
- Create: `tools/merchant-mock/src/{admin-auth,admin-api,admin-html}.ts`
- Modify: `tools/merchant-mock/src/{worker,merchant-do}.ts`, `package.json`, `wrangler.jsonc`
- Test: `tools/merchant-mock/test/admin.test.ts`
- Modify: `.github/workflows/ci.yml`

**Interfaces:**
- Consumes: Task 1–4。
- Produces: `/__admin` 与 `/__admin/api/*`：`GET config`（返回 `{environment, default_scenario, next_scenario, allowed_scenarios}`）、`POST config/default-scenario`、`POST config/next-scenario`、`GET orders?cursor=&limit=`、`GET orders/:orderNo`、`POST orders/:orderNo/advance`（`If-Match` 或 body `expected_version` 对应 `state_version`，冲突 409 `40901`）、`POST orders/:orderNo/state`（action 仅 `set_success/set_failed/set_verification`，终态不可自动回退）、`POST orders/:orderNo/unlock`（body `mode:"resume"|"reset_to_step"`，`reset_to_step` 需 0≤step≤max）、`POST cdk-claims/:cardKey/release`、`POST reset`（`confirm=true`，可选 `force=true`+`backup_id`，前置状态检查）、`GET logs`、`GET export`（默认脱敏；reveal 需二次确认并审计）；统一错误 `{error:{code,message}}`；`admin_actions.action` 稳定枚举。
- 安全：管理路由先校验 Access JWT/Service Token，非 JSON 写请求/跨 Origin 拒绝；HTML 输出转义，HTML 内联脚本使用每请求 nonce，CSP 仅允许 nonce（无 unsafe-inline），并带 `nosniff/no-store/no-referrer`。

- [ ] **Step 1: 写失败测试**：缺/伪造/错误 aud/iss/过期 JWT 401；非白名单 email 403；Service Token `common_name` 白名单通过/拒绝；非 JSON/跨 Origin 拒绝；分页/乐观锁冲突 409 `40901`；`advance` 后 manual_override=1 且 `state_version` 增加；`unlock` 两种模式与非法 step 400；`reset` 未 confirm 400、状态未 drain 409、带 backup_id+force 成功且保留 reset 审计；`export` 默认脱敏/reveal 审计；恶意 HTML 转义与 CSP 头通过；所有写操作写 `admin_actions` 且 before/after 脱敏。
- [ ] **Step 2: 运行确认失败**：`pnpm test -- test/admin.test.ts`。
- [ ] **Step 3: 实现**：`jose` 校验 `Cf-Access-Jwt-Assertion`（后备 `CF_Authorization`），JWKS 可测试注入本地 RSA 公钥；本地绕过仅 `ENVIRONMENT=local` + `localhost/127.0.0.1`；DO 事务写状态/审计；控制台原生 JS，内联脚本配每请求 CSP nonce；Worker CI job 用 Node 24.11.1/pnpm 10.34.3 执行 `pnpm install --frozen-lockfile && pnpm test && pnpm typecheck && pnpm build`。
- [ ] **Step 4: 运行通过并检查覆盖率**：`pnpm test:coverage`；`pnpm typecheck`、`pnpm build`。
- [ ] **Step 5: Commit**：`git add tools/merchant-mock .github/workflows/ci.yml && git commit -m "feat(merchant-mock): add protected admin console and CI"`

---

### Task 6: Go 测试 SKU 契约、配置字段与 `RechargeTestChannel` 策略

**Files:**
- Create: `internal/modules/gptrecharge/contract/testchannel.go`
- Modify: `internal/modules/gptrecharge/contract/{checkout,merchant,ports}.go`, `internal/modules/cardsecret/application/recharge/policy.go`
- Create: `internal/modules/gptrecharge/application/testchannel/service.go`
- Modify: `internal/config/config.go`, `config.yml.example`
- Test: `internal/modules/gptrecharge/contract/sku_plan_test.go`, `internal/modules/gptrecharge/application/testchannel/service_test.go`, `internal/modules/cardsecret/application/recharge/policy_test.go`, `internal/config/gpt_recharge_probe_test.go`（扩展）

**Interfaces:**
- Consumes: 无。
- Produces:
  - 契约：`SupportedSKUCodes`（包内 var）加入 `MOCK001`、`skuPlanCodes["MOCK001"]="mock001"`、`planPrefixes`（匿名 struct 切片）增加 `MOCK001-`；保持既有签名 `NormalizeSKUCode(raw) (string,bool)`、`PlanCodeFromSKU(raw) (string,bool)`、`PlanCodeFromCardKey(raw) string`；新增 `SKUCodeForPlan(planCode) (string,bool)`、`TestSKUCode="MOCK001"`、`TestPlanCode="mock001"`、`IsInternalTestSKU(raw) bool`、`IsPublicVisibleSKU(raw) bool`（=!IsInternalTestSKU 且归一化成功）。
  - 卡密：`skuPrefixes["MOCK001"]="MOCK001-"`，`reservedPrefixes` 加 `MOCK001-`。
  - `Channel` 常量 `ChannelReal="real"`、`ChannelMock="mock"`、`ChannelUnknown="unknown"`；`AccountIdentity{AccountID,Email}`；`AccountVerifier` 接口 `VerifySessionRechargeable(ctx, tenantID, browserDigest, sessionRef) (AccountIdentity,error)`；`DailyOrderCounter` 接口 `CountOrdersBySKUSince(skuCode string, since time.Time) (int64,error)`；`RechargeTaskLookup` 接口 `GetTaskByRequestKey(tenantID, requestKey string) (*gptdomain.Task,error)`。
  - `RechargeTestChannel` 接口：`Ready() bool`；`IsTestSKU(string) bool`；`CatalogFor(planQuery string) (includeTest, onlyTest bool)`（空/非法 plan 永远 `(false,false)`；`mock001` 且 Ready 时 `(false,true)`）；`VerifyAccount(ctx, tenantID, browserDigest, sessionRef) (AccountIdentity,error)`（Ready 才委托 Verifier）；`AllowCreate(identity) error`（Ready+白名单+UTC+8 日配额，事务外调用）；`AuthorizeCreate(identity) error`（仅纯内存检查 Ready+白名单，事务内新单路径调用）；`RouteForPlan(planCode) Channel`（四档→real、mock001→mock、未知→unknown）；`AuthorizeMockCreate(accountID) error`（Ready+白名单，无配额，Router 每次 Mock Create 调用）。
  - 配置 `GptRechargeConfig`：`TestSKUCode`, `TestSKUAllowedAccountIDs []string`, `TestSKUDailyOrderLimit int`, `MockMerchantEnabled`, `MockMerchantBaseURL`, `MockMerchantAPIKey`, `MockMerchantContractVersion`（snake_case，默认关闭）；`TestChannelConfigReady(mockClientReady bool) bool` 要求 SKU=`MOCK001`、mock enabled、mockClientReady、baseURL/APIKey/ContractVersion 非空、allowed ids 非空。
  - `testchannel.Service`：`Options{Config, MockClientReady bool, Verifier AccountVerifier, Counter DailyOrderCounter, Alerts AlertSink, Now func() time.Time}`；`New(opts) *Service`、`NewDisabled() *Service`；日界 `time.Date(y,m,d,0,0,0,0,time.FixedZone("Asia/Shanghai",28800)).UTC()`；`limit<=0` 按 0 处理（fail-closed）；拒绝日志 `gpt_recharge_test_channel_denied` 仅 `reason`。

- [ ] **Step 1: 写失败测试**：四档映射不变，`MOCK001` 归一化/`PlanCodeFromSKU`/`PlanCodeFromCardKey`/反向 `SKUCodeForPlan` 正确，未知返回空/unknown；卡前缀与保留前缀；配置默认关闭、缺任意 mock 字段/白名单/非法 SKU false、完整 true；`CatalogFor`/`RouteForPlan` 真值表；`AllowCreate` 白名单/空列表/超日限/计数错误/未就绪拒绝与 UTC+8 日界；`AuthorizeCreate` 纯内存拒绝；`AuthorizeMockCreate` 不查配额；`config.yml.example` 默认值正确。
- [ ] **Step 2: 运行确认失败**：`go test ./internal/modules/gptrecharge/contract ./internal/modules/gptrecharge/application/testchannel ./internal/modules/cardsecret/application/recharge ./internal/config`。
- [ ] **Step 3: 实现**：仅扩展白名单/前缀/策略服务，不改真实四档语义；`config.yml.example` 对照 `config.go` 补 `account_probe_*` 默认项与测试通道默认关闭；策略服务不含网络调用（委托接口）。
- [ ] **Step 4: 运行通过并检查覆盖率**：`go test -cover ./internal/modules/gptrecharge/contract ./internal/modules/gptrecharge/application/testchannel ./internal/modules/cardsecret/application/recharge ./internal/config`，新增代码 ≥90%。
- [ ] **Step 5: Commit**：`git add internal config.yml.example && git commit -m "feat(gptrecharge): add internal test SKU contract and policy"`

---

### Task 7: 账号身份、幂等预检、订单测试门禁、配额与存量测试单语义

**Files:**
- Modify: `internal/modules/gptrecharge/contract/account.go`, `internal/modules/gptrecharge/application/accountcheck/{service,sessiongate,disabled}.go`, `internal/app/container/container.go`, `internal/bootstrap/gptrecharge/wiring.go`, `internal/bootstrap/order/wiring.go`（仅若需要）
- Modify: `internal/modules/order/application/order_service.go`, `internal/modules/order/infrastructure/gormstore/order_store.go`
- Test: `internal/modules/gptrecharge/application/accountcheck/{service,sessiongate}_test.go`, `internal/modules/order/application/order_service_recharge_session_test.go`, `internal/modules/order/integrationtest/application/recharge_test.go`

**Interfaces:**
- Consumes: Task 6 `AccountIdentity`/`RechargeTestChannel`/`AccountVerifier`/`DailyOrderCounter`/`RechargeTaskLookup`。
- Produces:
  - `accountcheck.Service.VerifyRechargeable(ctx, tenantID, sessionRef, accessToken) (AccountProfile,error)` 抽出 `lookup+Decide`；`EnsureRechargeable` 委托它保持原签名；`SessionGate` 实现 `SessionAccountVerifier.VerifySessionRechargeable(ctx, tenantID, browserDigest, sessionRef) (AccountIdentity,error)`，复用缓存，`DisabledGate` 同时实现新接口并返回 `ErrAccountCheckUnavailable`；`container.GptRechargeAccountGate` 扩展为新接口。
  - `OrderService` 新增 `SetRechargeTestChannel(channel)`、`SetRechargeTaskLookup(lookup)`（wiring 注入 `c.GptRechargeStore`）。创建顺序：`Prepare`+风控/币种/渠道前置检查 → 确定请求 SKU 是否测试候选（`sku` 归一化或 `productSKURepo.GetByID` 只读查到的 `sku_id`；查不到视为非候选交事务内原校验）→ **仅测试候选**执行只读幂等预检 `GetTaskByRequestKey(req.SiteID, req.RequestKey)`（查询失败 fail-closed；命中候选则跳过账号网络核验/配额，进入事务由 `verifyRechargeReplay` 裁决；未命中则 `channel.VerifyAccount` 取身份 + `channel.AllowCreate(identity)` 事务外配额预检）→ 事务内解析/锁 SKU → 幂等回放命中返回原单 → 新单测试 SKU 再调用纯内存 `channel.AuthorizeCreate(identity)` → 取消旧待付 → 建单占卡。**真实四档完全不执行测试候选预检**，保持原 `EnsureSessionRechargeable` → 事务内回放顺序。测试拒绝返回 `ErrRechargeSKUUnsupported`。
  - `order/infrastructure/gormstore` 实现 `CountOrdersBySKUSince(skuCode string, since time.Time) (int64,error)`：`orders` join `order_items`（充值 item 在子单，不加 parent 过滤；orders 无 tenant_id），`COUNT(DISTINCT oi.order_id)`，按方言 `json_extract`/`::jsonb->>` 匹配 `sku_snapshot_json.sku_code`，只计 `created_at >= since`；wiring 对 `c.OrderStore` 断言实现 `DailyOrderCounter`（失败则禁用测试通道并记录受控警告，不阻断真实四档），注入策略 counter。
  - 存量语义：测试通道关闭/白名单清空/未装配时，已有测试单的回调、查询、取消释放、退款、人工复核继续工作；Mock client 缺失时查询报错转人工，不触达 real；非白名单账号的存量 Mock 任务补交由 Router 门卫拒绝（Task 9）。

- [ ] **Step 1: 写失败测试**：SessionGate 返回 identity，DisabledGate/未知/探测失败 fail-closed；预检命中时通道关闭、空白名单、探测不可用、配额超限四种情况下旧 RequestKey 均返回原单；新测试单非白名单/超日限/计数错误/通道未 Ready 拒绝且不创建订单、不取消旧单、不占卡；`sku=MOCK001` 与 `sku_id` 同门禁；四档不触发；计数 SQL 覆盖父/子单、真实/Mock 混合、UTC+8 日界、SQLite/Postgres 表达式；已建测试单取消/退款/查询不依赖测试通道开关；Go 侧 `pending_then_failed` 断言失败原因为 `upstream_failed:unclassified:<12位hex>` 且不隔离卡。
- [ ] **Step 2: 运行确认失败**：`go test ./internal/modules/gptrecharge/application/accountcheck ./internal/modules/order/application ./internal/modules/order/integrationtest/application`。
- [ ] **Step 3: 实现**：保持所有账号网络 I/O 与配额计数在事务外；事务内只做纯内存 `AuthorizeCreate`；测试身份不落日志；日志事件 `gpt_recharge_test_channels_unavailable`/`test_order_rejected` 仅 `reason/order_id`；同步更新 accountcheck 测试 fake 与 container 装配。
- [ ] **Step 4: 运行通过并检查覆盖率**：`go test -cover ./internal/modules/gptrecharge/application/accountcheck ./internal/modules/order/application ./internal/modules/order/infrastructure/gormstore ./internal/modules/order/integrationtest/application`；新增分支 ≥90%。
- [ ] **Step 5: Commit**：`git add internal/modules/gptrecharge internal/modules/order internal/app/container internal/bootstrap && git commit -m "feat(gptrecharge): gate test orders with replay-safe verification"`

---

### Task 8: 目录查询、公开可见性、价格/库存/会员价/分销与搜索过滤

**Files:**
- Modify: `internal/modules/gptrecharge/transport/http/orders.go`, `internal/bootstrap/gptrecharge/wiring.go`
- Modify: `internal/modules/catalog/product/transport/http/{public_view,public_stock}.go`, `internal/modules/catalog/product/application/write/{skus,update}.go`, `internal/modules/catalog/product/store/gormstore/product_store.go`
- Modify: `internal/modules/order/application/reseller_pricing.go`
- Test: `internal/modules/gptrecharge/transport/http/{orders_test,orders_contract_test}.go`, `internal/bootstrap/gptrecharge/recharge_cards_test.go`, 既有 `internal/modules/catalog/product/transport/http/{public_price,public_stock}_test.go`, 新建 `internal/modules/catalog/product/integrationtest/application/product_public_visibility_test.go`（与同目录现有测试同 package `application_test`）, `internal/modules/catalog/product/store/gormstore/product_store_test.go`, `internal/modules/content/integrationtest/http/public_integration_test.go`

**Interfaces:**
- Consumes: Task 6 `RechargeTestChannel`/`IsInternalTestSKU`/`IsPublicVisibleSKU`/`TestSKUCode`。
- Produces:
  - `PlanCatalog.Plans(ctx context.Context, planQuery string) ([]PlanItem,error)`；`StorefrontHandler.Plans` 读 `plan` query；`rechargePlanCatalog` 持策略，默认目录始终排除测试 SKU；仅 `CatalogFor` 允许且策略 Ready 返回只含 `MOCK001` 的目录（仍走 `collectable`/库存）；否则空目录；更新所有 fake/测试与 wiring 构造点。
  - **统一公开可见性**：所有公开读先得到 `visibleSKUs`，谓词固定为 `sku.IsActive && gptcontract.IsPublicVisibleSKU(sku.SKUCode)`（保留原有 `deleted_at`/归属/可用性条件），再做聚合/展示；可见 SKU 数为 0 → 商品不可见/404（主站与 reseller 分支一致）；写路径聚合使用同一谓词。
  - `public_view.go`：`PublicSKUs`/展示价/SKUID/促销价使用可见 SKU；加载的会员价按 `SKUID ∈ visibleIDs` 过滤；`public_stock.go` 的 `decorateProductStock`/`decorateUpstreamStock` 只统计可见 SKU；
  - `reseller_pricing.go`：`ResolveDisplayPrices` 输入前裁剪测试 SKU，无可见 SKU 返回不可见；`product_store.go` 搜索 `EXISTS` 内 `ps.deleted_at IS NULL AND ps.sku_code <> ?`（AND 组合，参数化 `TestSKUCode`），公开列表/可售判断同样排除；
  - 写路径：`normalizeProductSKUInputs` 保留 `hasAnyActive` 原校验并新增 `hasVisibleActive`；仅更新已有 `gpt_recharge` 商品时允许显式保留或新增 `MOCK001`，新建商品路径拒绝该编码；`minActivePrice`/`minActiveCostPrice` 只聚合可见 SKU；`update.go` 仅有可见活跃 SKU 时覆盖 `product.PriceAmount`，否则保留原规范价（新建则 0），不把 0.01 写入规范价；后台完整保存 5 个 SKU 与在途保护不变；
  - 内容关联商品卡读 `products.price_amount`，规范价正确即不泄露，补 content 集成测试。

- [ ] **Step 1: 写失败测试**：默认 `/plans` 无 MOCK001；`?plan=mock001` 未就绪空、就绪仅测试 SKU/¥0.01、不可售空；公开列表/详情/搜索 `MOCK001` 无结果；四档+MOCK001 同时活跃时规范价/展示价仍真实档、会员价不含测试 SKU、库存聚合不含测试库存、文章关联卡无 0.01/测试 SKU；仅 MOCK001 活跃时商品主站/分销均不可见；分销定价不把测试 SKU 当最低价；保存已有商品只改 PLUS 价格后 MOCK001 完整保留、规范价不变成 0.01；编辑已有商品新增 MOCK001 成功；新建商品传 MOCK001 被拒绝；停用真实 SKU 不参与价格/库存/会员价聚合；搜索按真实 SKU 仍可命中；`public_price_test.go`/`public_stock_test.go` 补会员价/库存聚合测试。
- [ ] **Step 2: 运行确认失败**：`go test ./internal/modules/gptrecharge/transport/http ./internal/modules/catalog/product/... ./internal/modules/content/integrationtest/http`。
- [ ] **Step 3: 实现**：公开读共享最小可见性 helper，不重复分支过滤；`PlanCatalog` 签名变更同步所有 fake；wiring 传策略；搜索参数化；写路径保留完整 SKU；补内容测试；无可见 SKU 时返回 404/不可见路径与现有 not-found 语义一致。
- [ ] **Step 4: 运行通过并检查覆盖率**：`go test -cover ./internal/modules/gptrecharge/transport/http ./internal/modules/catalog/product/... ./internal/modules/content/... ./internal/bootstrap/gptrecharge`；新增/改动核心逻辑 ≥90%。
- [ ] **Step 5: Commit**：`git add internal/bootstrap internal/modules/gptrecharge internal/modules/catalog internal/modules/content && git commit -m "feat(catalog): hide internal test SKU across public surfaces"`

---

### Task 9: `RoutingMerchant`、Mock 客户端装配与真实/Mock 路由

**Files:**
- Create: `internal/modules/gptrecharge/infrastructure/routingmerchant/{router.go,router_test.go}`
- Modify: `internal/bootstrap/gptrecharge/wiring.go`
- Test: `internal/bootstrap/gptrecharge/wiring_structure_test.go`（扩展既有结构测试）

**Interfaces:**
- Consumes: Task 6 常量/`RechargeTestChannel`、`gptmerchant.NewClient`。
- Produces: `routingmerchant.New(real, mock gptcontract.Merchant, channel gptcontract.RechargeTestChannel) *Router`（channel 可 nil 视为禁用；nil 时 mock 不可用）；实现 `Merchant`+`AuthCapability`：
  - `Create`：`PlanCodeFromCardKey` 为 `mock001`→先 `channel.AuthorizeMockCreate(input.AccountID)`（失败 `ErrMerchantRejected`，不发 HTTP）→`mock.Create`；四档→`real.Create`；未知/未配置→`ErrMerchantRejected`/`ErrMerchantNotConfigured`。
  - `Query`：按保留 UUID 前缀分 real/mock；每通道每批最多 100 条；结果按输入 UUID 队列保序合并（保留重复项/同 UUID 多结果冲突证据，未知跳过）；mock==nil 且含 mock ID 时在调用 real 前整体返回 `ErrMerchantNotConfigured`，不部分成功；子调用失败整体返回，不重试/不回落。
  - `AuthorizationContractReady` 只委托 real。
  - Wiring：真实 client 保持；测试配置完整且 enabled 时用 `NewClient` 构造 mock（生产只走 HTTPS `NewClient`；仅契约测试用 `newLoopbackClient`），缺配置/构造失败置 nil 并日志 `gpt_recharge_test_channel_disabled`；注入 Router 到 Submit/Poll/Reconcile、`AuthCapability`，测试策略注入 OrderService/Catalog/Router；真实 client 缺失仍触发 assembly blocker。

- [ ] **Step 1: 写失败测试**：MOCK 卡 Create 只命中 mock 且必须通过白名单；空白名单/未 Ready/非白名单账号不发 HTTP；真实卡只命中 real；未知前缀拒绝；无 mock 时 mock 前缀 Query 报错且 real 未调用；混合批次 `[real,mock,real,dup]` 各客户端只收自己的 UUID、输出保序/重复/冲突；超过 100 条自动分块；子调用失败整次失败；`AuthorizationContractReady` 只随 real；wiring 测试配置缺失只禁用测试不阻断真实。
- [ ] **Step 2: 运行确认失败**：`go test ./internal/modules/gptrecharge/infrastructure/routingmerchant ./internal/bootstrap/gptrecharge`。
- [ ] **Step 3: 实现**：Router 纯包装、无敏感日志；UUID 前缀常量放 contract/routingmerchant；按 UUID 建立结果索引并保留重复/冲突；wiring mock 构造失败降级 disable。
- [ ] **Step 4: 运行通过并检查覆盖率**：`go test -cover ./internal/modules/gptrecharge/infrastructure/routingmerchant ./internal/bootstrap/gptrecharge`；Router ≥90%。
- [ ] **Step 5: Commit**：`git add internal/modules/gptrecharge/infrastructure/routingmerchant internal/bootstrap/gptrecharge && git commit -m "feat(gptrecharge): route test SKU to mock merchant"`

---

### Task 10: 熔断、商户限流槽、Reconcile 混合批次按通道分区

**Files:**
- Modify: `internal/modules/gptrecharge/application/{breaker,submit,poll,reconcile}.go`, `internal/bootstrap/gptrecharge/wiring.go`
- Modify: `internal/constants/constants.go`, `internal/bootstrap/database/migrations/{migrations,registry}.go`, `internal/bootstrap/database/migrations/payment_provider_migration_test.go`
- Test: `internal/modules/gptrecharge/application/{submit,poll,reconcile}_test.go`（含 breaker 现有用例位置）

**Interfaces:**
- Consumes: Task 6 `Channel`/`IsInternalTestSKU`、Task 9 Router、`OrderSnapshotReader`。
- Produces:
  - 常量 `SettingKeyGptRechargeSubmitBreakerMock="gpt_recharge_submit_breaker_mock"`，迁移 `ON CONFLICT DO NOTHING` 播种真实与 mock 两行（兼容存量补行）并有迁移测试；`Breaker` 的内部 uncertain 状态按 channel/key 隔离（map/sync.Map），`Open/Status/Recover` 只读 real key+real uncertain；新增 `TripFor(channel, signal)`、`ClearStreakFor(channel, signal)`、`ClearAllStreaksFor(channel)`，原 `Trip/ClearStreak/ClearAllStreaks` 保持默认 real 兼容包装；mock 写入失败不影响真实 `Open`。
  - 统一任务通道解析：`channelOf(task)` 通过 `OrderSnapshotReader` 读取 `SKUCode` + `IsInternalTestSKU`，返回 `(channel, snapshot, err)`；快照失败返回 `ChannelUnknown` 并告警；`Submit` 在校验父单 ID 后、取槽前解析 channel，`handleCreateFailure` 接收 channel，单信号清零调用 `ClearStreakFor`，成功清零调用 `ClearAllStreaksFor`；`Poll/Reconcile` 不新增 breaker 写入（保持现状），`PollOptions/ReconcileOptions` 增加可选 `Reader`（wiring 必须注入，nil 走 unknown 测试）；egress：real `merchant-%d`/`merchant-default`，mock `mock-merchant-%d`/`mock-merchant-default`，unknown `unknown-merchant-%d`/`unknown-merchant-default`；e2e/reconcile 测试 fake 记录 egress。
  - Reconcile 查询：构造查询批次前按实际路由通道分区（Mock UUID 前缀或 `ChannelMock`；快照失败但 UUID 前缀明确仍按前缀），每个子批独立 `TakeMerchantSlot(egressForChannel)` + `Query` + `ApplyResults`；组键包含 channel；同一 MerchantID/版本/窗口的混合批拆成两次槽与调用；不做批量 Reader/额外缓存（接受 up to 100 批的逐任务读快照取舍，文档注明）。

- [ ] **Step 1: 写失败测试**：mock 连续 40012/42902 写 mock key 不影响 real `Open`；mock 成功不清 real streak；mock 写入失败/uncertain 不使 real `Open` 不可用；真实失败只写 real；Submit 取槽前有 channel，mock/real/unknown egress 互不相同；快照读取失败不触真实计数/槽；Reconcile `[realUUID, mockUUID, realDuplicate]` 两路各拿独立 egress 槽、各客户端只收自己 UUID、结果正确合并；nil Reader 走 unknown 且生产 wiring 注入；迁移幂等且两 breaker 行存在；四档原测试不回归；Go `pending_then_failed` 原因 12 位指纹与不隔离卡回归通过。
- [ ] **Step 2: 运行确认失败**：`go test ./internal/modules/gptrecharge/application ./internal/bootstrap/database/migrations ./internal/bootstrap/gptrecharge`。
- [ ] **Step 3: 实现**：Breaker key/uncertain 参数化；迁移播种；Submit 提前读快照一次并复用；Reconcile 查询前按通道拆批并独立取槽；所有日志 `breaker_tripped` 等带 `channel`，无敏感值；wiring 两处注入 Reader。
- [ ] **Step 4: 运行通过并检查覆盖率**：`go test -cover ./internal/modules/gptrecharge/application ./internal/bootstrap/database/migrations ./internal/bootstrap/gptrecharge`；新增分支 ≥90%。
- [ ] **Step 5: Commit**：`git add internal/modules/gptrecharge internal/constants internal/bootstrap && git commit -m "feat(gptrecharge): isolate breaker, slots and reconcile batches by channel"`

---

### Task 11: 管理订单筛选、经营报表与分销佣金排除测试单

**Files:**
- Modify: `internal/modules/order/contract/types.go`, `internal/modules/order/application/order_service_query.go`, `internal/modules/order/infrastructure/gormstore/order_store.go`, `internal/modules/order/transport/http/admin_handler.go`
- Modify: `internal/modules/reporting/{domain/query.go,transport/http/query.go}`, `internal/modules/dashboard/{contract/ports.go,application/service.go,transport/http/admin_handler.go,infrastructure/gormstore/{sql,overview,trend,profit,product,channel,store}.go}`
- Modify: `internal/modules/affiliate/application/commission.go`（先定位并复用实际支付后佣金入口，测试单跳过）
- Test: `internal/modules/order/infrastructure/gormstore/order_store_test.go`, 新建 `internal/modules/order/transport/http/admin_handler_test.go`, `internal/modules/reporting/transport/http/query_test.go`, `internal/modules/dashboard/infrastructure/gormstore/*_test.go`, 相应 affiliate 测试

**Interfaces:**
- Consumes: Task 6 `SKUCodeForPlan`/`IsInternalTestSKU`/`TestSKUCode`。
- Produces:
  - `ordercontract.ListFilter` 增加 `SKUCode`、`PlanType`（不改 `Store` 接口签名）；HTTP `AdminListOrders` 读 `sku_code`/`plan_type` 透传；application 层把 `plan_type` 通过 `SKUCodeForPlan` 转为 `SKUCode`；gormstore `ListAdmin` 仿 `ProductKeyword` 双分支覆盖父单自身 items 与子单 items，用方言 JSON 提取匹配快照 `sku_code`（参数化、compatible SQLite/Postgres）；管理列表默认两类订单均可见；管理订单列表响应结构保持不变（不新增依赖 items 的顶层 `sku_code/plan_type` 字段，避免额外预加载/N+1）；订单详情已有 items 快照可识别测试 SKU，列表用筛选参数定位。
  - 报表：`reportingdomain.Query` 增加 `IncludeTestOrders bool`，`reportinghttp.ParseQuery` 解析 `include_test_orders`；`dashboard/contract/ports.go` 相关方法增加参数（更新所有 gormstore/测试 mock）；`sql.go` 提供按订单 ID 表达式工作的 `excludeInternalTestOrders(db, orderIDExpr)`（EXISTS 子查询匹配 `order_items.sku_snapshot_json` 的 `sku_code='MOCK001'`，兼容父/子单），应用到 overview/trend/profit/product/channel/store 等订单/支付/退款/手续费统计；`inventory.go` 不套订单排除；`include_test_orders=true` 才跳过排除。
  - 分销佣金：支付后佣金入口对测试订单项跳过（同一 SKU 快照判定），不改变真实订单佣金。

- [ ] **Step 1: 写失败测试**：混合真实+MOCK001 已支付/未支付/退款/失败订单；`ListAdmin` 无筛选两类都可见，`sku_code=MOCK001`/`plan_type=mock001` 精确命中，真实筛选不含测试；父/子单覆盖；dashboard 默认利润/GMV/趋势/商品排行/渠道/支付退款/手续费不含测试单，`include_test_orders=true` 包含；SQLite/Postgres 查询测试；测试单不生成分销佣金；真实订单报表/佣金回归通过。
- [ ] **Step 2: 运行确认失败**：`go test ./internal/modules/order/... ./internal/modules/reporting/... ./internal/modules/dashboard/... ./internal/modules/affiliate/...`。
- [ ] **Step 3: 实现**：SQL 参数化、复用单一排除 helper、不建报表框架/新表；订单筛选在应用层转换 plan_type；报表参数链路贯通 handler→service→store；佣金入口只在支付后处理测试 SKU 跳过。
- [ ] **Step 4: 运行通过并检查覆盖率**：`go test -cover ./internal/modules/order/... ./internal/modules/reporting/... ./internal/modules/dashboard/... ./internal/modules/affiliate/...`；新增分支 ≥90%。
- [ ] **Step 5: Commit**：`git add internal/modules/order internal/modules/reporting internal/modules/dashboard internal/modules/affiliate && git commit -m "feat(reporting): exclude internal test orders from KPIs and commissions"`

---

### Task 12: 用户端 `?plan=mock001` 入口、目录切换、实时库存与竞态保护

**Files:**
- Modify: `frontend/user/src/constants/plans.ts`, `frontend/user/src/api/gptRecharge.ts`, `frontend/user/src/views/Recharge.vue`
- Test: `frontend/user/tests/planSelection.test.ts`, `frontend/user/tests/gptRecharge.test.ts`, `frontend/user/tests-dom/recharge.test.ts`

**Interfaces:**
- Consumes: Task 8 `/gpt-recharge/plans?plan=mock001`。
- Produces:
  - `TEST_PLAN_KEY='mock001'`、`TEST_SKU_CODE='MOCK001'`、`parseRechargePlanQuery(raw): PlanKey|'mock001'|null`；`PLAN_KEYS`/`PLAN_SKU_CODES` 保持四档，`planKeyOfSkuCode('MOCK001')===null`；`RechargePlanMode = 'normal'|'mock'`，统一 `planRequestOptions(mode)` 返回 `{ plan:'mock001', credentials:'same-origin' }` 或普通 `{credentials:'same-origin'}`。
  - `gptRechargeAPI.plans(options?: RechargeHttpOptions & { plan?: string })`：把非空 `plan` 编码进 `/gpt-recharge/plans?plan=<encoded>`，并从传给 `http.get` 的 options 中剥离 `plan`；不修改 `client.ts` 的 Abort 能力。
  - `Recharge.vue`：`mode` 由 route query 解析；首次加载、支付前实时库存校验（当前 `liveResponse`）共用 `planRequestOptions`；路由 query 变化时重新请求目录（包括空目录/`mock001→plus`），用递增 request seq 丢弃过期响应；测试模式只展示/预选 `MOCK001`、不可售显示不可售不回落真实档；普通模式默认目录无测试 SKU；价格使用保留 2 位小数的现有货币格式化，不用 `formatPlanPrice`（会丢分）；不新增主页/导航链接，充值页保持 `noindex`。

- [ ] **Step 1: 写失败测试**：`parseRechargePlanQuery(' MOCK001 ')`/未知/四档；`plans` 测试断言请求 path 带 `plan=mock001` 且 options 不带 `plan`；DOM 测试普通模式无 MOCK001、测试模式只显示/选中 MOCK001 且价格显示 `¥0.01`、测试目录空不选真实档、支付前 live plans 最后调用带 `plan='mock001'`、快速切换 `mock001→plus→mock001` 旧响应不覆盖、模式切换即使空目录也重新加载、普通档切换不重载目录；首页无 `plan=mock001` 静态断言。
- [ ] **Step 2: 运行确认失败**：`cd frontend/user && node --experimental-strip-types --test tests/planSelection.test.ts tests/gptRecharge.test.ts && pnpm vitest run tests-dom/recharge.test.ts`。
- [ ] **Step 3: 实现**：保留 `Recharge.vue` 现有未提交 UI 调整行为；按模式统一目录参数与 seq；watch 区分模式/普通档切换；测试模式锁定单 SKU 并保留 2 位价格；无测试目录时显示不可售。
- [ ] **Step 4: 运行测试与构建**：`node --experimental-strip-types --test tests/*.test.ts && pnpm run test:dom && pnpm run build`。
- [ ] **Step 5: Commit**：只暂存本任务改动 hunk（如 `git add -p frontend/user/src/views/Recharge.vue frontend/user/tests-dom/recharge.test.ts` + 明确新增/修改文件），避免混入已有账户 tag/复制图标等 UI 调整；`git commit -m "feat(user): support direct mock001 recharge entry"`

---

### Task 13: 后台商品 SKU 表单兼容 `MOCK001` 且完整保留现有 SKU

**Files:**
- Modify: `frontend/admin/src/utils/fulfillment.ts`, `frontend/admin/src/views/admin/components/ProductEditModal.vue`
- Test: `frontend/admin/src/utils/fulfillment.test.ts`

**Interfaces:**
- Consumes: Task 6 后端白名单、现有后台商品编辑 DTO。
- Produces: `normalizeRechargeSKUCode` 接受 `MOCK001`（不加入新建建议 `RECHARGE_SKU_CODES`）；`SKUFormItem` 保留 `original_sku_code`；编辑已有 `gpt_recharge` 商品时允许新增/保留 `MOCK001` 行但需二次确认，新建商品或把真实档改码为 `MOCK001` 被前端拒绝；导出纯函数 `normalizeSKUsForSubmit(form, {allowNewInternalTestSKU})` 重建最终 payload（含 `sku_code/price/cost/manual_stock/stock/is_active/sort_order` 等现有字段与顺序），`ProductEditModal` 提交复用；完整回传未修改的既有 SKU。

- [ ] **Step 1: 写失败测试**：`normalizeRechargeSKUCode('mock001')==='MOCK001'`、`RECHARGE_SKU_CODES` 仍四档、非法仍空；`normalizeSKUsForSubmit` 输入 `PLUS`+`MOCK001` 仅改 `PLUS` 价格时输出保留 `MOCK001` 全字段与顺序；`original_sku_code` + `allowNewInternalTestSKU` 检查：编辑已有商品可新增 `MOCK001`、新建商品拒绝、真实档改码为 `MOCK001` 拒绝。
- [ ] **Step 2: 运行确认失败**：`cd frontend/admin && pnpm vitest run src/utils/fulfillment.test.ts`。
- [ ] **Step 3: 实现**：仅调整归一化/提交序列化与提示文案（zh-CN/zh-TW/en-US 同步“编辑已有充值商品可新增 MOCK001，需确认”）；不改其他商品类型行为。
- [ ] **Step 4: 运行测试与构建**：`cd frontend/admin && pnpm run test && pnpm run build:fullstack`。
- [ ] **Step 5: Commit**：`git add frontend/admin && git commit -m "fix(admin): preserve internal test SKU when editing recharge product"`

---

### Task 14: 必跑契约 CI、检查/清理脚本、忽略规则与运维 Runbook

**Files:**
- Modify: `internal/modules/gptrecharge/infrastructure/merchant/client.go`
- Create: `internal/modules/gptrecharge/infrastructure/merchant/loopback.go`, `mock_contract_test.go`, `loopback_test.go`
- Create: `scripts/{verify-gpt-test-channel-config,cleanup-gpt-test-channel}.sh`, `scripts/tests/{verify-gpt-test-channel-config,cleanup-gpt-test-channel}_test.sh`
- Modify: `.github/workflows/ci.yml`, `.dockerignore`, `.gitignore`, `docs/ops/gpt-recharge-test-channel-runbook.md`
- Test: 上述 shell 测试、`mock_contract_test.go`、`loopback_test.go`

**Interfaces:**
- Consumes: 全部前述实现、Worker 本地命令。
- Produces:
  - `merchant/client.go` 提取内部构造 `newClient(cfg Config, allowLoopbackHTTP bool)`；`NewClient` production 仍强制 HTTPS；新增小型 `newLoopbackClient(cfg Config)` 仅允许 `http://127.0.0.1:<port>`/`http://localhost:<port>`，`cfg.ContractVersion` 可为测试值，其他超时/禁跳转/鉴权/信封校验不变；仅 `mock_contract_test.go` 使用。
  - `mock_contract_test.go` 不带 build tag，普通 `go test` 可编译；未设 `MOCK_MERCHANT_URL/MOCK_MERCHANT_API_KEY` 时 skip，设置 `MOCK_CONTRACT_REQUIRED=1` 时缺 env 直接 `t.Fatal`；覆盖 Create 201/幂等 200/40904/拒绝不占幂等/同 key 新 token 补交/40301/42902 Retry-After/批量顺序重复漏项/pending_verification；真实上游阶段 0 结果写入 Runbook。
  - `verify-gpt-test-channel-config.sh` 参数：`--config <path>`（默认 `config.yml`，本地读取校验）、`--shop-url`、`--merchant-worker-url`、`--worker-admin-url` + `--access-client-id/--access-client-secret` 或 `--access-jwt`（生产 Worker 环境校验必填，发送 `CF-Access-Client-Id/Secret` 或 JWT 头；缺凭证则失败而非跳过）、`--admin-url`/`--admin-token`（可选店铺后台检查）；校验真实地址非 Mock、mock HTTPS/非空/独立 key、测试 SKU/白名单/日限额、默认目录无 MOCK001、`plan=mock001` 仅测试 SKU、公开商品搜索/关联无泄露、Worker `/__health`、通过 `GET /__admin/api/config`（Access 鉴权）断言 `environment=="production"` 且危险场景不在 `allowed_scenarios`、支付 min_amount≤0.01/回调；Cloudflare WAF/Access/Service Token 只读核验列为明确人工步骤并给判定命令，不假装脚本自动通过。
  - `cleanup-gpt-test-channel.sh` 默认 dry-run：通过只读 SQLite（`--db <path>`）或管理员查询列出测试订单/支付/退款/卡密/任务终态及前置未完成单；`--force-reset-worker --worker-admin-url --access-client-id/--access-client-secret（或 --access-jwt） --backup-id` 必须同时提供备份 ID 与 Access 凭据，带合法 `Origin`/`Sec-Fetch-Site` 请求头调用 Worker 管理 reset（`confirm=true, force=true`），否则拒绝；不在生产 DELETE 已支付审计数据。
  - CI：`installer` job 加入 `bash -n`/`shellcheck` 两个脚本并**执行**两个 shell 测试；新增 `mock-contract` job 固定顺序：`actions/setup-go@v5` → `actions/setup-node@v4`（Node 24.11.1）+ `pnpm/action-setup@v4`（pnpm 10.34.3，启用 pnpm cache）→ `pnpm --dir tools/merchant-mock install --frozen-lockfile` → 写入临时 `.dev.vars`（`ENVIRONMENT=local`、`MOCK_API_KEY=test-mock-key`、`HMAC_PEPPER=test-pepper`）→ 后台启动 `pnpm --dir tools/merchant-mock exec wrangler dev --port 8787` → curl 重试等待 `/__health`（超时失败并输出 wrangler 日志）→ 设置 `MOCK_MERCHANT_URL=http://127.0.0.1:8787`/`MOCK_MERCHANT_API_KEY=test-mock-key`/`MOCK_CONTRACT_REQUIRED=1` 运行 `go test ./internal/modules/gptrecharge/infrastructure/merchant -run TestMockContract`；`.dockerignore` 排除 `tools/`，`.gitignore` 忽略 Worker 产物/node_modules/.dev.vars/coverage；Runbook 覆盖阶段 0、生产准备（在后台编辑已有充值商品新增 MOCK001 并二次确认、导入少量测试 CDK，不写迁移）、配置变更需 `docker compose up -d --force-recreate app`、密钥双值轮换、WAF 出口、Access/Service Token、7 天清理、drain 后停用、验收、清理与回滚顺序。
  - **实施勘误（2026-12-30 脚本/CI 审计修复）**：Worker job 实际执行 `pnpm test:coverage` 以强制 lines 90 阈值；Go `api` job 实际执行 `go test ./... -count=1 -coverpkg=./... -coverprofile=coverage.out`，随后运行 `scripts/check-go-diff-coverage.py`（默认阈值 90%；仅统计 `internal/modules/**` 非 `_test.go`、非 `internal/bootstrap/**`、非生成代码的新增/改动可执行行；PR 用 `GITHUB_BASE_SHA`，main push 且 merge-base 等于 HEAD 时回退 `HEAD^`，无 origin/main 时回退固定基线）。Access/JWT 凭据新增环境变量与 `0600` 文件输入；`verify` 在无 PyYAML 时使用内置 stdlib YAML 子集解析器，不支持的语法仍明确要求安装 PyYAML。另：设计稿 §8.1/§8.5 中场景选择、字段及幂等/队列/CDK 处理顺序若与实现不一致，以本计划 Task 2、Task 4、Task 7 等步骤及 `tools/merchant-mock/src` 实现为准；Runbook 6.4 已记录该漂移与同步责任。

- [ ] **Step 1: 写失败测试**：loopback 客户端拒绝非 loopback/HTTPS 生产配置；契约测试缺 env skip/REQUIRED fail；shell 测试用临时 YAML/HTTP fixture 断言缺配置/同 key/公开目录含 MOCK001/plan 返回真实档/搜索泄露/min_amount>0.01/Worker 非 production 均失败、正常 fixture 通过；cleanup 测试断言默认 dry-run 不修改 DB、未提供 backup_id/force/凭据不给 reset、存在未完成测试单时拒绝 reset；verify 测试覆盖 admin config 返回非 production/危险场景在列/401/403 均失败。
- [ ] **Step 2: 运行确认失败**：`bash scripts/tests/verify-gpt-test-channel-config_test.sh && bash scripts/tests/cleanup-gpt-test-channel_test.sh`；启动本地 Worker 后运行契约测试。
- [ ] **Step 3: 实现**：按上述接口实现 loopback/契约测试/脚本/CI/Runbook；脚本仅用仓库已有 bash/curl/python3（YAML 用 python3 `yaml`，缺依赖明确失败；SQLite dry-run 用 python3 标准库 `sqlite3`），CI installer job 安装 `python3-yaml`，不输出密钥；CI 强制跑测试与契约。
- [ ] **Step 4: 运行验证**：两个 shell 测试通过；本地 Worker 下 `go test ./internal/modules/gptrecharge/infrastructure/merchant -run TestMockContract` 通过；`go test ./...`、`go vet ./...`、gofmt、Worker/user/admin 测试与构建全部通过；`go run ./cmd/server check-config -c config.yml.example` 通过。
- [ ] **Step 5: Commit**：`git add internal/modules/gptrecharge/infrastructure/merchant scripts .github .dockerignore .gitignore docs/ops && git commit -m "ci: add mandatory mock contract job and test-channel operations"`

---

## Self-Review Notes

- **Spec coverage matrix：** §4.1–4.3→Task 6/7；§4.4→Task 9；§4.5→Task 6/7；§4.6→Task 8/13；§4.7→Task 4/10；§4.8→Task 12；§5–§8→Task 1–5；§9.1/9.3/9.4→Task 0/14；§9.2→Task 11。
- **过度设计控制：** 不新增独立数据库/队列、URL 令牌、Terraform、多维限流桶、生产定时清理或批量快照缓存；配额为事务外预检+事务内纯内存授权（允许并发微小超额）；报表只加单一 exclude helper；管理面复用原生 JS/现有测试运行时。
- **执行顺序：** 先完成 Task 0 闸门；实现按 Task 1→14 顺序；上线前先执行生产准备与 verify/cleanup dry-run，验收后按 Runbook drain/停用/回滚顺序执行。
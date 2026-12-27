# 128PLUS 订阅代充（CDK + 买家会话）实施计划

**本期范围**　T1–T21 全部 21 项均为本期实施内容，按本文顺序执行。联测默认使用合成交易与模拟上游响应；真实收付与真实买家凭据的使用需另行授权后执行。

> **生产继续停售。** T21 的 12/12 是必要条件。还须独立确认上游提供限于本次交易的受托授权、真实履约能力、支付与人工原路退款链路，以及队列、限流、心跳和库存就绪。任一条件未满足或无法确认，目录、下单、支付均不得开放。测试通过、配置开启、人工解除熔断均不能单独开售。

**开发顺序**　T1→T21 依次执行，每项按自身 Files/Interfaces/Steps 落地，任务内先测试后实现。后续任务依赖前面任务的端口与类型；若某项的落位与文件预算冲突，按该项写明的既定落位解决，不放宽架构测试。任务完成后即记账并进入下一项；受阻项不以跳过或替身测试登记为已完成，按 Ruling 记录裁定并继续。

**架构**　复用订单、支付收据、库存、退款、交易事件和对账。交易测试通过现有端口使用模拟结果，保持生产装配关闭。

**Tech Stack:** Go 1.26（模块化单体，`internal/modules/gptrecharge`）+ Vue 3（`frontend/user`、`frontend/admin`）+ GORM/SQLite（WAL，写连接 1）+ `internal/crypto`（AES-256-GCM）+ 既有 Redis 限流与 settings 表。

**Spec:** `docs/superpowers/specs/2026-12-26-gpt-recharge-session-design.md`（已批准，唯一事实源；本计划与 spec 冲突处以 spec 为准）。需求：`docs/128site-gpt-recharge-session-mode-PRD.md`。上游契约：`docs/merchant-api.md`。

## Global Constraints

- **只收会话**：`accessToken` / `sessionToken`（或 Session Cookie）/ `user.email` / `account.id`；不收密码、2FA、验证码。
- **全链路密文**：落库只用 `internal/crypto`（密钥 `crypto.DeriveKey(cfg.AESSecret)`，`aes_secret` 派生，nonce 前置 + hex）；解密只发生在提交上游的调用栈内；凭据不得进日志、URL/查询串、前端持久化存储、错误信息、监控上报。
- **同源与写保护**：买家写操作走既有 CSRF 中间件 + IP 限流；CORS 不得通配 + 凭据并用。
- **会话 TTL**：`30 分钟`，自提交时刻起算；补交新会话即新行，旧行**不续期**。
- **Identity 口径**：保留独立联系方式字段（`contact_ciphertext`/`contact_index` 不动），会话邮箱只作充值目标。
- **定价与 SKU**：Plus `plus`/`PLUS-` = 128 元；Pro100 `pro5`/`PRO5-` = 658 元；Pro200 `pro20`/`PRO20-` = 1088 元；Pro500 `pro50`/`PRO50-` = 3088 元。
- **失败对外承诺**：`40005–40008` / `40024–40027` → 提示「会话过期请重新复制」并允许补交；`40020` / `40009` → 提示失败并转人工退款。**两种情形都先落证据进 `manual_review`，退款只能由财务/客服经既有 `BeginRefund` 发起**（`refund_pending` 不由履约侧产生）。
- 先读一级 `status`。仅当其为 `pending_verification` 时，再读 `subscription_verification_state`。子状态 `pending` / `checking` 保持 `verification` 并退避查询原单，`needs_attention` / `failed` 或缺失、无法识别的值转人工核实。两种 `payment_confirmed` 都不得单独决定去向。整个待核验期间不退款、不重充、不放卡，只有一级 `success`、`payment_confirmed=true` 且核销条件全部满足才交付。
- 建单已外发但结果不明（含超时、无响应、5xx、429）时，保留交易证据，冻结订单并转 `manual_review`，原卡保持预占且不可分配。不得重发、退款、换卡或回池。已有 `order_no` 只查原单，CDK 不用 `lookup`。查询暂时失败按原单退避查询，超过总时限转人工。 结果不明立即擦除，租约仅用于执行权。
- 已付款待补交订单按父单不可变 `paid_at` 计算，满 3 小时仅生成待办和告警。保留原卡预占，不改任务状态、不新增冻结、不释放、不换卡、不自动退款。后续由客服跟进，退款和库存分别按证据裁决。
- **卡库存六行规则（唯一口径）**：未支付关闭→释放；已付款未履约→保持预占；明确成功且证据完整→核销；明确失败且有未消耗证明且订单已结束→释放；已使用/停用/争议→隔离；超时/不明/待核验→保持占用。**「退款证据」「履约失败证据」「CDK 未消耗证据」三者分别成立，不得因已退款认定卡可再售。** 释放与核销都只走 `cardsecret` 的 `FinishRecharge(cardID, skuID, childID, consume bool, now)`（同一套库存事实，与 `delivery.go` 最终核销一致）。
- **首发不做自动换卡重试**：所有「确认卡未消耗 + 明确失败」都走人工。
- **成功核销六条件**（缺一不可，`IsDeliverable()` 之后仍需全部成立）：归属正确的收款记录、上游订单归属与本次尝试一致、上游状态成功、上游支付已确认、CDK 与预留一致、无退款中/冻结/重复交付。**不得为迁就测试放宽 `IsDeliverable()`**（`Status == success && PaymentConfirmed`）。
- **资金不变量**：任何「已收款」路径都必须落到 `succeeded` / `manual_review`（以及人工退款产生的 `refund_pending`）之一；状态迁移一律 CAS（`WHERE id=? AND version=? AND status=?`）且在同事务内裁决；一次订单最多一笔上游订单。
- **不引入第三方依赖**；不接 metrics/Prometheus；不做多实例锁；保留现有授权表和调用方；除 T7 明示迁移外不新增状态或迁移；不引入新消息队列/新数据库/新调度器。
- **文件预算（硬性，架构测试会红）**：`internal/app/httpserver` 生产 ≤6 / 总数 ≤10（当前 5/10，**不得新增文件**）；`middleware` ≤16（已满）；`internal/bootstrap/<子目录>` ≤4（`bootstrap/gptrecharge` 已 4，**只改 `wiring.go`**）；`gormdb` ≤2；`migrations` ≤4；包级默认 生产 ≤12 / 总数 ≤20 —— `gptrecharge/application` 当前 **9/20**（无余量：新增文件前必须先删 `authorize.go`）、`gormstore` 9/19、`contract` 6/9、`domain` 3/4、`transport/http` 5/13。
- **import 方向**：domain 不依赖 application/infrastructure/transport；application 不依赖 gin/asynq/infrastructure/transport/bootstrap；transport 不依赖 infrastructure；GORM 只在 gormstore 内。
- 授权能力是独立的必要条件。保留 `ReadyForSale` 对 `AuthorizationContractReady()` 的检查。新增熔断和运行条件只能进一步限制销售。缺失门禁或无法确认就绪时返回空目录，拒绝下单和发起支付，不创建订单、预占卡、创建支付记录或签发链接。停售不阻断已发生交易的验款、对账和售后。
- 每个任务自带「失败测试 → 跑红 → 实现 → 跑绿 → 提交」；提交信息用中文 conventional commit；`go test ./...`、`go vet ./...`、`gofmt -l` 必须干净；本机运行 Go 命令一律 `env -u DYLD_LIBRARY_PATH go ...`。

## Review Focus

1. **凭据明文泄露面**（最可能翻车）：任何日志、响应体、错误串、DB 列、后台列表都可能带出 `accessToken`/`sessionToken` —— 期望：除密文列外全链路查不到原文。归属任务：T3（DB 列）、T4（响应/日志）、T11（提交栈日志）、T18（后台脱敏）。
2. **失败被写成「绕过退款事务的状态边」**（F01）：履约侧直接产出 `refund_pending` = 退款 CAS 与账务脱离同事务 —— 期望：`refund_pending` 只由 `BeginRefund` 产生；履约侧只写 `manual_review`。归属任务：T12（分流）、T19（事件）。
3. **结局不明被当成「可以重来」**（F03）：重发 = 双扣卡双扣积分，复用 `next_action_at` = 污染租约语义 —— 期望：冻结 + 人工，不重发不退款不回池。归属任务：T13。
4. **卡回池缺证据**（F02）：因「已退款」或「上游 400」就放卡，可能把已消耗的 CDK 再卖一次 —— 期望：只有「明确失败 + 未消耗证明 + 订单结束」三条件同时成立才释放，且释放与核销同走 `FinishRecharge`。归属任务：T12。
5. **停售只靠配置默认值**（F04）：谓词恒 false 必须有**行为测试**证明三处入口全拒，否则一次配置失误即开售。归属任务：T10（谓词恒 false + 三处拒绝）、T20（真实判定）、T21（第 12 项）。
6. **付款后无人跟进**（F07）：3 小时跟进若按 `updated_at` 判定、或去调只匹配 `submitting` 的 `MarkManualReview`，就必然不生效 —— 期望：按 `paid_at` 出待办/告警，不动状态。归属任务：T15。
7. **核销被简化**（F08）：测试若只查 `status==success` 就核销，会漏掉收款归属、上游归属、支付确认与退款互斥 —— 期望：六条件逐条缺失即不核销。归属任务：T14。

---

## File Structure

**新建（生产代码）**

| 文件 | 职责 |
|---|---|
| `internal/modules/gptrecharge/domain/session.go` | 会话聚合：状态常量、TTL、擦除原因、`gorm` 模型、`CanErase` |
| `internal/modules/gptrecharge/domain/upstream.go` | 上游失败分类 + 卡处置纯函数：错误码 → `FailureClass` → `Disposition` / `CardAction`（六行规则表，无依赖） |
| `internal/modules/gptrecharge/contract/session.go` | 会话端口与跨层类型：`Credential`、`SessionCredentialSource`、`SaleCapability`、会话错误哨兵 |
| `internal/modules/gptrecharge/application/credential/parse.go` | 会话 JSON 解析与付款前本地预校验 |
| `internal/modules/gptrecharge/application/credential/session.go` | 凭据服务：提交、销毁、补交/换号、提交时解密、擦除 |
| `internal/modules/gptrecharge/infrastructure/gormstore/session.go` | 会话持久化（CAS 绑定/消费/擦除、过期扫描；密文与摘要与 `access.go` 同款写法） |
| `internal/modules/gptrecharge/transport/http/session.go` | `SessionHandler`：提交 / 销毁 / 补交三个端点 |
| `docs/ops/gpt-recharge-session-runbook.md` | 熔断恢复（含「熔断不撤销已发链接」）、补交、3 小时待办、告警检索词（T20） |
| `docs/ops/gpt-recharge-acceptance-matrix.md` | 12 项生产验收矩阵的执行记录模板与结论（T21） |

**修改（生产代码）**

交易改动限定在各任务列出的现有模块，新增接口须先核对调用方与测试替身。文件清单中的所有条目均属于本期实现范围。

**保留**　授权契约、授权就绪判定、既有登记与回收机制、相关装配和回归测试。

---

## P1 凭据层

### Task 1: 会话聚合与状态

**Files:**
- Create: `internal/modules/gptrecharge/domain/session.go`
- Test: `internal/modules/gptrecharge/domain/session_test.go`

**Interfaces:**
- Consumes: 无
- Produces:
  - `type SessionState string`；常量 `SessionAttached SessionState = "attached"`、`SessionConsumed = "consumed"`、`SessionExpired = "expired"`、`SessionErased = "erased"`
  - `const SessionTTL = 30 * time.Minute`
  - 擦除原因（七个，与 spec §7.4 一致）：`EraseReasonConsumed = "consumed"`、`EraseReasonExpired = "expired"`、`EraseReasonBuyerDestroyed = "buyer_destroyed"`、`EraseReasonOrderCancelled = "order_cancelled"`、`EraseReasonRefunded = "refunded"`、`EraseReasonSuperseded = "superseded"`、`EraseReasonManualReview = "manual_review"`
  - `type Session struct{...}` + `func (Session) TableName() string`（返回 `"gpt_recharge_sessions"`）
  - `func CanEraseSession(state SessionState) bool`

- [ ] **Step 1: 写失败测试**

```go
func TestSessionTableShape(t *testing.T) {
	if got := (Session{}).TableName(); got != "gpt_recharge_sessions" {
		t.Fatalf("table = %q", got)
	}
	if SessionTTL != 30*time.Minute {
		t.Fatalf("TTL = %v, want 30m", SessionTTL)
	}
}

func TestCanEraseSession(t *testing.T) {
	for _, state := range []SessionState{SessionAttached, SessionConsumed, SessionExpired} {
		if !CanEraseSession(state) {
			t.Fatalf("%s 应允许擦除", state)
		}
	}
	for _, state := range []SessionState{SessionErased, SessionState("bogus")} {
		if CanEraseSession(state) {
			t.Fatalf("%s 不应允许擦除", state)
		}
	}
}
```

- [ ] **Step 2: 跑红**：`env -u DYLD_LIBRARY_PATH go test ./internal/modules/gptrecharge/domain/ -run 'TestSession' -v` → 期望 `undefined: Session / SessionTTL / CanEraseSession`。

- [ ] **Step 3: 实现**

`Session` 字段与 gorm tag（与 spec §6.1 一一对应，`payload_ciphertext` 是唯一密文列）：

```go
type Session struct {
	ID                uint         `gorm:"primarykey"`
	TenantID          string       `gorm:"type:varchar(64);not null;index:idx_gpt_sessions_tenant_state,priority:1"`
	RefDigest         string       `gorm:"type:varchar(128);not null;uniqueIndex"`
	BrowserDigest     string       `gorm:"type:varchar(128);not null;index"`
	PayloadCiphertext string       `gorm:"type:text;not null"`
	EmailIndex        string       `gorm:"type:varchar(128);not null;index"`
	State             SessionState `gorm:"type:varchar(16);not null;index:idx_gpt_sessions_tenant_state,priority:2"`
	OrderID           *uint        `gorm:"uniqueIndex"`
	ExpiresAt         time.Time    `gorm:"not null;index"`
	ConsumedAt        *time.Time
	ErasedAt          *time.Time
	EraseReason       string    `gorm:"type:varchar(32);not null;default:''"`
	CreatedAt         time.Time
	UpdatedAt         time.Time
}
```

- [ ] **Step 4: 跑绿**：同上命令 → `ok ... domain`。

- [ ] **Step 5: 提交**：`git add internal/modules/gptrecharge/domain/session*.go && git commit -m "feat(gptrecharge): 新增充值会话聚合与擦除状态"`

### Task 2: 会话解析与付款前本地预校验

**Files:**
- Create: `internal/modules/gptrecharge/application/credential/parse.go`、`internal/modules/gptrecharge/contract/session.go`
- Test: `internal/modules/gptrecharge/application/credential/parse_test.go`

**Interfaces:**
- Consumes: 无
- Produces（**跨包唯一的凭据类型定义在此**，`internal/modules/gptrecharge/contract/session.go`）：
  - `contract.Credential struct { Email, AccountID, AccessToken, SessionToken string }`（值语义；任何包都只认这一个类型，不得另建同名类型）
  - `contract` 错误哨兵：`ErrSessionMalformed`、`ErrSessionMissingField`（`fmt.Errorf("%w: %s", ErrSessionMissingField, field)`）、`ErrSessionAccessTokenExpired`、`ErrSessionEmailInvalid`、`ErrSessionTokenMissing`
  - `credential.ParseSessionJSON(raw string) (gptcontract.Credential, error)`
  - `credential.ValidateCredential(c gptcontract.Credential, now time.Time) error`
  - `credential.MaskEmail(email string) string`（`a***@example.com`，保留首字符与域名）

- [ ] **Step 1: 写失败测试**

```go
func TestParseSessionJSONAcceptsChatGPTShape(t *testing.T) {
	raw := `{"user":{"email":"Buyer@Example.com","id":"u-1"},"account":{"id":"acct-9"},"accessToken":"` + testJWT(t, time.Now().Add(time.Hour)) + `","sessionToken":"sess-abc","expires":"2026-12-27T00:00:00Z"}`
	c, err := ParseSessionJSON(raw)
	if err != nil { t.Fatalf("parse: %v", err) }
	if c.Email != "buyer@example.com" || c.AccountID != "acct-9" || c.SessionToken != "sess-abc" { t.Fatalf("got %+v", c) }
}

func TestParseSessionJSONRejects(t *testing.T) {
	cases := map[string]struct{ raw string; want error }{
		"畸形 JSON":      {`{"user":`, ErrSessionMalformed},
		"缺 account.id": {`{"user":{"email":"a@b.com"},"accessToken":"x"}`, ErrSessionMissingField},
		"空 sessionToken": {`{"user":{"email":"a@b.com"},"account":{"id":"a"},"accessToken":"` + testJWT(t, time.Now().Add(time.Hour)) + `","sessionToken":""}`, ErrSessionTokenMissing},
		"邮箱非法":         {`{"user":{"email":"not-an-email"},"account":{"id":"a"},"accessToken":"x","sessionToken":"s"}`, ErrSessionEmailInvalid},
	}
	// 每条断言 errors.Is(err, want)
}

func TestValidateCredentialRejectsExpiredAccessToken(t *testing.T) {
	// accessToken 的 exp 已过 → ErrSessionAccessTokenExpired；空 sessionToken → ErrSessionTokenMissing
}

func TestMaskEmail(t *testing.T) {
	if got := MaskEmail("buyer@example.com"); got != "b***@example.com" { t.Fatalf("got %q", got) }
}
```

`testJWT` 测试辅助：`base64url({"alg":"none"})+"."+base64url({"exp":<unix>,"iat":<unix-60>})+"."`，不签名（本端只解析 `exp`）。

- [ ] **Step 2: 跑红**：`env -u DYLD_LIBRARY_PATH go test ./internal/modules/gptrecharge/application/credential/ -v` → 期望 `undefined: ParseSessionJSON`。

- [ ] **Step 3: 实现**：`ParseSessionJSON` 用 `encoding/json` 解析到 `map[string]any` 后按 `user.email`、`account.id`、`accessToken`、`sessionToken`（缺失时尝试 `session` 或 `cookie` 字符串字段，任取非空）读取；邮箱归一化为 `strings.ToLower(strings.TrimSpace(...))`；`ValidateCredential` 用 `base64.RawURLEncoding` 解 JWT 中段取 `exp`（`json.Number`），`exp <= now.Unix()` 判过期。其余字段一律丢弃（不落库、不回显）。

- [ ] **Step 4: 跑绿**：同上 → `ok`。

- [ ] **Step 5: 提交**：`git commit -m "feat(gptrecharge): 会话 JSON 解析与付款前本地预校验"`

### Task 3: 会话持久化（密文 + 带密钥摘要 + 迁移注册）

**Files:**
- Create: `internal/modules/gptrecharge/infrastructure/gormstore/session.go`
- Modify: `internal/modules/gptrecharge/contract/session.go`（T2 已建；本任务追加端口与跨层接口）、`internal/modules/gptrecharge/contract/ports.go`（`Store` 增 7 个方法）、`internal/bootstrap/database/migrations/registry.go:105`（`AutoMigrate` 末尾追加 `gptrechargedomain.Session{}`）
- Test: `internal/modules/gptrecharge/infrastructure/gormstore/access_test.go`（**追加**测试函数，不新建文件——`gormstore` 已 9/19，`session.go` 会占到 20/20）

**Interfaces:**
- Consumes: `domain.Session`、`domain.SessionState`、`internal/crypto`、Task 2 的 `contract.Credential`
- Produces（`contract/session.go` 追加）：
  - `type SessionCredentialSource interface { LoadForSubmit(ctx context.Context, orderID uint) (Credential, uint, error); EraseAfterSubmit(ctx context.Context, sessionID uint, reason string) error }`
  - 错误哨兵：`ErrSessionNotFound`、`ErrSessionNotAttachable`、`ErrSessionOrderConflict`
- Produces（`contract/ports.go` 的 `Store` 追加 8 个方法，`gormstore.Store` 实现）：
  - `CreateSession(session *domain.Session) error`
  - `GetSessionByRefDigest(refDigest string) (*domain.Session, error)`
  - `GetSessionByOrderID(orderID uint) (*domain.Session, error)`（T7 付款推进用）
  - `BindSessionToOrder(sessionID, orderID uint, now time.Time) (bool, error)`
  - `MarkSessionConsumed(sessionID uint, now time.Time) (bool, error)`（清密文 → `payload_ciphertext=''`、`state=consumed`、`consumed_at`）
  - `EraseSession(sessionID uint, reason string, now time.Time) (bool, error)`（清密文、`state=erased`、`erased_at`、`erase_reason`）
  - `EraseSessionByOrderID(orderID uint, reason string, now time.Time) (bool, error)`
  - `ListExpiredSessions(now time.Time, afterID uint, limit int) ([]*domain.Session, error)`（`state IN (attached, consumed) AND expires_at <= now`，`id ASC` 游标分页）
- 摘要与密文口径（`gormstore/session.go`）：
  - `ref_digest = hex(HMAC-SHA256(sha256(indexSecret+"|session-ref"), trim(refRaw)))`
  - `email_index = hex(HMAC-SHA256(sha256(indexSecret+"|session-email"), lower(trim(email))))`
  - `payload_ciphertext = crypto.Encrypt(aesKey, json({email,account_id,access_token,session_token}))`，`aesKey = crypto.DeriveKey(aesSecret)`

- [ ] **Step 1: 写失败测试**（追加到 `gormstore/access_test.go`）

```go
func TestSessionStoreRoundTripKeepsCiphertextOnly(t *testing.T) {
	store := newSessionTestStore(t) // 既有测试的 SQLite 内存库 + Keys{AESSecret:"a", IndexSecret:"i"}
	plain := `{"email":"buyer@example.com","account_id":"acct-9","access_token":"tok-secret","session_token":"sess-secret"}`
	ciphertext, err := crypto.Encrypt(crypto.DeriveKey("a"), plain)
	session := &domain.Session{TenantID: "1", RefDigest: "digest-1", BrowserDigest: "b1", PayloadCiphertext: ciphertext,
		EmailIndex: "ei-1", State: domain.SessionAttached, ExpiresAt: time.Now().UTC().Add(domain.SessionTTL)}
	if err := store.CreateSession(session); err != nil { t.Fatalf("create: %v", err) }

	var rows []string
	store.DB().Raw("SELECT payload_ciphertext FROM gpt_recharge_sessions").Scan(&rows)
	if strings.Contains(rows[0], "tok-secret") || strings.Contains(rows[0], "sess-secret") {
		t.Fatalf("密文列出现明文: %s", rows[0])
	}
}

func TestBindSessionToOrderIsExclusive(t *testing.T) {
	// 同一 session 绑定 order 1 成功(true)，再绑 order 2 返回 false, ErrSessionOrderConflict 之外无错误
}

func TestMarkSessionConsumedClearsCiphertext(t *testing.T) {
	// MarkSessionConsumed 后 payload_ciphertext == ""、state == consumed、consumed_at 非空
}
```

- [ ] **Step 2: 跑红**：`env -u DYLD_LIBRARY_PATH go test ./internal/modules/gptrecharge/infrastructure/gormstore/ -run 'TestSession|TestBindSession|TestMarkSession' -v` → 期望 `store.CreateSession undefined`。

- [ ] **Step 3: 实现**：`Store` 上的方法全部走 `s.db.Model(&domain.Session{}).Where("id = ? AND state IN ...").Updates(...)`，`RowsAffected==1` 视为成功（既有 CAS 写法见 `gormstore/store.go:85`）；`BindSessionToOrder` 条件含 `state=attached AND order_id IS NULL`；`ListExpiredSessions` 按 `id` 游标。

- [ ] **Step 4: 跑绿**：同上 → `ok`。

- [ ] **Step 5: 迁移注册**：在 `registry.go` 的 `AutoMigrate` 参数表末尾（`Event` 之后、`);` 之前）追加 `&gptrechargedomain.Session{},`；跑 `env -u DYLD_LIBRARY_PATH go test ./internal/architecture/ ./internal/bootstrap/database/... ./internal/modules/gptrecharge/... ` → 全绿。

- [ ] **Step 6: 提交**：`git commit -m "feat(gptrecharge): 会话落库（密文+带密钥摘要）与 1:1 绑定"`

### Task 4: 提交 / 销毁 / 补交三个买家端点

**Files:**
- Create: `internal/modules/gptrecharge/application/credential/session.go`、`internal/modules/gptrecharge/transport/http/session.go`
- Modify: `internal/modules/gptrecharge/transport/http/routes.go:9-35`（注册三条路由）、`internal/bootstrap/gptrecharge/wiring.go`（装配 `credential.NewService` 与 `NewSessionHandler`）、`internal/app/container/container.go:172-180`（加 `GptRechargeSession *credential.Service`）
- Test: `internal/modules/gptrecharge/application/credential/session_test.go`、`internal/modules/gptrecharge/transport/http/session_test.go`

**Interfaces:**
- Consumes: Task 2 的 `ParseSessionJSON/ValidateCredential/MaskEmail`；Task 3 的 `Store.CreateSession/GetSessionByRefDigest/BindSessionToOrder/EraseSession`
- Produces：
  - `type Options struct { Store gptcontract.Store; AESSecret, IndexSecret string; Now func() time.Time }`
  - `func NewService(opts Options) *Service`
  - `func (s *Service) Submit(ctx context.Context, tenantID, browserDigest, raw string) (Result, error)`
  - `type Result struct { SessionRef string; ExpiresAt time.Time; EmailMasked, AccountIDMasked string }`
  - `func (s *Service) Destroy(ctx context.Context, tenantID, ref, browserDigest string) error`
  - `func (s *Service) AttachToOrder(ctx context.Context, tenantID string, orderID uint, ref, browserDigest string) error`
  - 服务实现 `contract.SessionCredentialSource`（`LoadForSubmit`／`EraseAfterSubmit`，T11 使用）
  - HTTP：`POST /api/v1/gpt-recharge/sessions`（csrf + limiter，body `{"session":"<整段 JSON>"}` → `{"session_ref":"...","expires_at":"...","email":"b***@example.com","account":"acc***"}`）、`DELETE /api/v1/gpt-recharge/sessions/:session_ref`（204）、`POST /api/v1/gpt-recharge/orders/:order_id/session`（body `{"session_ref":"..."}`，仅 `awaiting_auth` 可补交/换号）

- [ ] **Step 1: 写失败测试**

```go
func TestSubmitStoresOnlyCiphertextAndReturnsRef(t *testing.T) {
	// svc.Submit(ctx, "1", "b1", rawJSON) 返回 Result：
	// len(SessionRef) >= 43（32 字节 base64url）；EmailMasked == "b***@example.com"；ExpiresAt-now == 30m ±1s
	// 仓储里写入的行：PayloadCiphertext != "" 且不含 "tok-secret"，RefDigest != SessionRef（明文 ref 不落库）
}

func TestSubmitRejectsExpiredTokenBeforeStoring(t *testing.T) {
	// exp 已过的 accessToken → ErrSessionAccessTokenExpired，且 store.CreateSession 调用次数为 0（用 fake store 计数）
}

func TestDestroyRequiresSameBrowser(t *testing.T) {
	// 另一个 browserDigest 调 Destroy → ErrSessionNotFound；本人调 → 行 payload_ciphertext == ""、state == erased、erase_reason == buyer_destroyed
}

func TestSessionHTTPResponseNeverEchoesCredential(t *testing.T) {
	// httptest 打 POST /gpt-recharge/sessions，断言响应体不含 "tok-secret"、"sess-secret"、"accessToken"
}
```

- [ ] **Step 2: 跑红**：`go test ./internal/modules/gptrecharge/application/credential/ ./internal/modules/gptrecharge/transport/http/ -run 'TestSubmit|TestDestroy|TestSessionHTTP' -v` → 期望编译失败（`NewService` 未定义）。

- [ ] **Step 3: 实现**：`Submit` 生成 32 字节随机 ref（`crypto/rand`，`base64.RawURLEncoding`），先 `ParseSessionJSON` + `ValidateCredential` 再落库；`Destroy` 用 `ref_digest + browser_digest` 双条件取行，随后 `EraseSession(reason=buyer_destroyed)`；`AttachToOrder` 在 `state=attached` 且未绑单时 `BindSessionToOrder`，若目标订单任务已在 `awaiting_auth` 则同时触发 `AwaitingAuth → queued`（端口延迟到 T7/T17 接线，本任务只做绑定与错误码）。Handler 用既有 `Actor` 从 cookie 取 `browserDigest`（`contract/access.go` 的 `ParseBrowserCookieValue`），响应只回掩码。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/... ./internal/architecture/` → 全绿（含文件预算）。

- [ ] **Step 5: 提交**：`git commit -m "feat(gptrecharge): 会话提交/销毁/补交端点，响应只回掩码"`

### Task 5: 会话过期回收

**Files:**
- Modify: `internal/modules/gptrecharge/application/reconcile.go`（`Reconcile` 末尾追加扫描段）
- Test: `internal/modules/gptrecharge/application/reconcile_test.go`（追加）

**Interfaces:**
- Consumes: `Store.ListExpiredSessions`、`Store.EraseSession`
- Produces: `ReconcileService` 新私有方法 `sweepExpiredSessions(ctx context.Context, now time.Time) error`；常量 `sessionSweepPageSize = 100`；日志事件 `gpt_recharge_session_expired`（字段 `session_id, tenant_id, reason`）

- [ ] **Step 1: 写失败测试**

```go
func TestReconcileErasesExpiredSessions(t *testing.T) {
	// 造 2 条 attached + expires_at = now-1m 的会话，1 条 expires_at = now+10m
	// 调 svc.Reconcile(ctx, now)
	// 断言：过期两条 payload_ciphertext=="" && state==expired && erase_reason==expired；未过期那条密文仍在
}

func TestReconcileSkipsErasedSessions(t *testing.T) {
	// state==erased 的行不再被 ListExpiredSessions 返回（断言扫描次数与集合）
}
```

- [ ] **Step 2: 跑红**：`go test ./internal/modules/gptrecharge/application/ -run 'TestReconcileErasesExpiredSessions' -v` → FAIL（密文未清）。

- [ ] **Step 3: 实现**：游标循环 `for { rows := ListExpiredSessions(now, afterID, 100); if len==0 {break}; for each { EraseSession(id, EraseReasonExpired, now) } }`；每次擦除打 `Infow("gpt_recharge_session_expired", ...)`；擦除失败 `alerts.AlertRecharge("session_erase_failed", 0, 0, detail)` 并把错误累计（不中断整轮）。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/application/ -run 'TestReconcile' -v` → PASS。

- [ ] **Step 5: 提交**：`git commit -m "feat(gptrecharge): 会话过期回收（TTL 到期清零密文）"`

---

## P2 订单绑定与目录

### Task 6: 下单携带 `session_ref` 并在既有事务内 1:1 绑定

**Files:**
- Modify: `internal/modules/gptrecharge/contract/checkout.go:13`（`CheckoutInput` 加 `SessionRef`）、`internal/modules/gptrecharge/application/checkout.go:21`（`CheckoutRequest` 加 `SessionRef`、`Prepare` 校验非空）、`internal/modules/order/application/order_service.go:334-600`（事务内取会话 + 绑定 + 拒绝重复使用）
- Test: `internal/modules/order/application/order_service_recharge_session_test.go`（新建；该包生产文件已 12/12 满额、总数 18/20，**只允许加测试文件，不得加生产文件**）

**Interfaces:**
- Consumes: `Store.GetSessionByRefDigest`、`Store.BindSessionToOrder`、Task 3 的摘要算法（由 `credential.Service` 暴露 `RefDigest(ref string) string`）
- Produces:
  - `contract.CheckoutInput{ SiteID, SKU, SKUID, Contact, BrowserDigest, RequestKey, ClientIP, SessionRef string }`
  - `gptapplication.CheckoutRequest{ ..., SessionRef string }`
  - 错误哨兵：`ErrRechargeSessionRequired`、`ErrRechargeSessionUnusable`（不存在/已过期/已消费/已绑别的单/跨浏览器）
  - `credential.Service.RefDigest(ref string) string`

- [ ] **Step 1: 写失败测试**

```go
func TestCreateRechargeOrderBindsSessionOnce(t *testing.T) { /* 首单成功：session.OrderID == 子单 ID */ }
func TestCreateRechargeOrderRejectsReusedSession(t *testing.T) { /* 同一 session_ref 第二单 → ErrRechargeSessionUnusable，且不产生新订单 */ }
func TestCreateRechargeOrderRejectsExpiredSession(t *testing.T) { /* expires_at = now-1s → ErrRechargeSessionUnusable */ }
func TestCreateRechargeOrderRejectsForeignBrowser(t *testing.T) { /* session.BrowserDigest 与请求不同 → ErrRechargeSessionUnusable */ }
```

- [ ] **Step 2: 跑红**：`go test ./internal/modules/order/application/ -run 'TestCreateRechargeOrder.*Session' -v` → FAIL（`SessionRef` 字段不存在）。

- [ ] **Step 3: 实现**：在 `CreateRechargeOrder` 已打开的 `WithinTransaction` 内（`order_service.go:394` 附近取到 tx 绑定 `rechargeStore` 之后）依次：`GetSessionByRefDigest(RefDigest)` → 校验 `state==attached && OrderID==nil && ExpiresAt>now && BrowserDigest==req.BrowserDigest && TenantID==req.SiteID` → 建父子单/占卡（既有顺序不变）→ `BindSessionToOrder(session.ID, childOrder.ID, now)`。绑定失败整体回滚并返回 `ErrRechargeSessionUnusable`。

- [ ] **Step 4: 跑绿**：同上 → PASS；再跑 `go test ./internal/modules/order/... ./internal/app/httpserver/...` → 全绿。

- [ ] **Step 5: 提交**：`git commit -m "feat(order): 充值下单绑定会话引用（1:1，事务内裁决）"`

### Task 7: 付款确认后按会话可用性推进任务

**Files:**
- Modify: `internal/modules/gptrecharge/domain/state.go:38-41`（`pending_payment` 增 `queued` 边）、`internal/modules/payment/application/gptrecharge/receipt.go:787-795`（`Claim(pending→awaiting_auth)` 改为按会话判定）
- Test: `internal/modules/gptrecharge/domain/state_test.go`（追加）、`internal/modules/payment/application/gptrecharge/receipt_test.go`（追加）

**Interfaces:**
- Consumes: `Store.GetSessionByRefDigest`（此处按 `order_id` 查会话：新增 `GetSessionByOrderID(orderID uint) (*domain.Session, error)` 到 `Store`，实现放 `gormstore/session.go`）
- Produces: 迁移边 `pending_payment → queued`；`recordAttributed` 分支规则：会话 `state==attached && expires_at > now` → `Claim(pending→queued)` 并 `queue.EnqueueSubmit(taskID, attempt, 0)`；否则 → `Claim(pending→awaiting_auth)` 并告警 `session_missing_at_payment`

- [ ] **Step 1: 写失败测试**

```go
func TestPendingPaymentCanMoveToQueued(t *testing.T) { /* CanTransition(pending_payment, queued) == true；CanTransition(pending_payment, processing) == false */ }

func TestPaidTaskQueuesWhenSessionStillValid(t *testing.T) {
	// 造 pending_payment 任务 + 绑定会话(expires_at=now+20m) + 付款证据
	// ApplyRechargeReceipt 后：task.Status == queued；payload_ciphertext 仍在（尚未提交上游）
}

func TestPaidTaskAwaitsAuthWhenSessionExpired(t *testing.T) {
	// 会话 expires_at=now-1m → task.Status == awaiting_auth；alerts 收到 kind=="session_missing_at_payment"
}
```

- [ ] **Step 2: 跑红**：`go test ./internal/modules/payment/application/gptrecharge/ -run 'TestPaidTask' -v` → FAIL（当前恒 `awaiting_auth`）。

- [ ] **Step 3: 实现**：迁移表加一条边；`recordAttributed` 里把原来的单条 `Claim` 换成「先查会话 → 两次 Claim 之一」；`queued` 分支在同一事务提交后入队（沿用 `submit` 服务的 `EnqueueSubmit`，delay 0）。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/payment/... ./internal/modules/gptrecharge/...` → 全绿。

- [ ] **Step 5: 提交**：`git commit -m "feat(gptrecharge): 付款确认后按会话可用性进入 queued 或 awaiting_auth"`

### Task 8: 未付超时关闭 / 买家取消 → 会话立即擦除

**Files:**
- Modify: `internal/modules/order/application/order_service.go`（取消路径调用擦除）、`internal/modules/gptrecharge/application/reconcile.go:153-175`（`ExpiredOrders.CancelExpiredOrder` 调用点后追加擦除）
- Test: `internal/modules/gptrecharge/application/reconcile_test.go`（追加）

**Interfaces:**
- Consumes: `Store.EraseSessionByOrderID`
- Produces: 擦除原因复用 `EraseReasonOrderCancelled`（超时关闭）与 `EraseReasonRefunded`（订单进入退款）/ `EraseReasonBuyerDestroyed`（买家主动取消）；日志事件 `gpt_recharge_session_erased`（字段 `session_id, order_id, reason`）

- [ ] **Step 1: 写失败测试**

```go
func TestExpiredPendingOrderErasesSession(t *testing.T) {
	// pending_payment 任务 + 绑会话 + 父单过期 → 调 Reconcile → 会话 payload_ciphertext==""、state==erased、erase_reason==expired
}
```

- [ ] **Step 2: 跑红**：`go test ./internal/modules/gptrecharge/application/ -run 'TestExpiredPendingOrderErasesSession' -v` → FAIL。

- [ ] **Step 3: 实现**：`sweepExpiredPendingParents`（既有 `ListExpiredPendingParents` 循环，`reconcile.go:153`）在 `CancelExpiredOrder` 成功后调用 `EraseSessionByOrderID(parentOrderID, EraseReasonOrderCancelled, now)`；买家主动取消入口（`order_service.go` 取消方法）记 `buyer_destroyed`；退款事务提交后（`BeginRefund` 成功推进 `refund_pending`）记 `refunded`——都挂在既有事务/其后立即执行的路径上，**不新增扫描**。擦除失败不得阻断取消/退款（记 `session_erase_failed` 告警）。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/... ./internal/modules/order/...` → 全绿。

- [ ] **Step 5: 提交**：`git commit -m "fix(gptrecharge): 未付单超时/取消时立即擦除会话密文"`

### Task 9: 套餐目录与卡前缀绑定校验

**Files:**
- Modify: `internal/bootstrap/gptrecharge/wiring.go:297-306`（`rechargePlanCatalog` 判定三条件）、`internal/modules/gptrecharge/application/checkout.go:21`（`Prepare` 增加前缀/套餐一致性校验）、`internal/modules/gptrecharge/contract/checkout.go`（新增纯映射 `MatchSKUPlan`，复用既有 `SupportedSKUCodes`/`PlanCodeFromCardKey`）
- Test: `internal/modules/gptrecharge/contract/sku_plan_test.go`（新建；`contract` 6/9 → 7/10，在预算内。**不在 `application` 包加测试文件**——该包已 9 生产/20 总数，加文件即超预算红）

**Interfaces:**
- Consumes: `contract.SupportedSKUCodes`、`contract.NormalizeSKUCode`、`contract.PlanCodeFromCardKey`、`Store.RechargeInventory`（既有）
- Produces:
  - `contract.MatchSKUPlan(skuCode, cardKey string) (planCode string, ok bool)`，四组映射：`plus↔PLUS`、`pro5↔PRO5`、`pro20↔PRO20`、`pro50↔PRO50`
  - `gptapplication.ErrSKUPlanMismatch`；`Prepare` 校验 `MatchSKUPlan(req.SKU, cardKey)`，不一致即返回该错误
  - 目录判定不变（`Plans(ctx) ([]PlanItem, error)`），只收紧过滤条件

- [ ] **Step 1: 写失败测试**

```go
func TestMatchSKUPlan(t *testing.T) {
	// plus↔PLUS-、pro5↔PRO5-、pro20↔PRO20-、pro50↔PRO50- 各一条 ok==true 且 planCode 正确
	// 交叉组合（pro20 + "PLUS-ABC"）ok==false
}

func TestPlanCatalogHidesSoldOutSKU(t *testing.T) {
	// 库存 Available==0 / price<=0 / RechargeCollectable 失败 三种 SKU 各不出现在 Plans()（三个断言）
}
```

> 目录过滤的行为断言加在 `internal/modules/gptrecharge/transport/http/orders_test.go`（既有文件追加函数，不新建文件），用 fake `PlanCatalog` 返回已收紧的结果即可覆盖路由侧口径；真实的库存/价格判定由 `wiring.go` 的既有测试覆盖。

- [ ] **Step 2: 跑红** → FAIL。

- [ ] **Step 3: 实现**：`Prepare` 调 `contract.MatchSKUPlan`，不一致返回 `ErrSKUPlanMismatch`；目录侧把 `Available>0 && price>0 && RechargeCollectable(amount)==nil` 三条件串在既有过滤里。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/... ./internal/bootstrap/gptrecharge/` → 全绿。

- [ ] **Step 5: 提交**：`git commit -m "feat(gptrecharge): 目录只展示可履约套餐并校验卡前缀"`

---

## P3 履约改造

### Task 10: 保留独立授权门禁，验证三个买家入口

**范围**　`internal/modules/gptrecharge/application/reconcile.go`、`transport/http/{routes,orders}.go`（后者相对该模块）、既有 HTTP 与装配测试。保留授权契约、生产拒绝桩、依赖注入和相关测试。T20 只追加停售条件。

- [ ] **Step 1**　以实际路由注册表为准，在测试环境挂载真实 handler。准备有效的普通测试请求，确认正常对照组能够到达业务服务，拒绝用 404、参数错误或 CSRF 拦截冒充门禁生效。
- [ ] **Step 2**　分别覆盖门禁未注入、授权能力缺失、授权未就绪。其他配置、库存、队列和心跳均正常。验证 `GET /gpt-recharge/plans` 返回成功且 `plans=[]`，目录服务调用零次。
- [ ] **Step 3**　验证 `POST /gpt-recharge/orders` 和 `POST /gpt-recharge/orders/:order_id/pay` 返回明确业务拒绝，订单、占卡、支付尝试及网关调用增量均为零。使用路由组实际前缀。
- [ ] **Step 4**　补齐目录 handler 缺少 gate 时的关闭分支，保留现有拒绝路径。验证历史支付回调、查账及退款仍可进入各自的业务校验。
- [ ] **Step 5**　运行模块与现有 HTTP 集成测试。T20 再以独立的运行故障重复本组测试，避免恒关闭桩掩盖其他门禁故障。

---

### Task 11: 提交上游携带会话凭据 + 幂等键派生

**Files:**
- Modify: `internal/modules/gptrecharge/contract/merchant.go:241`（`CreateInput` 加凭据）、`internal/modules/gptrecharge/infrastructure/merchant/client.go:88-130`（请求体带 `accessToken`/`sessionToken`）、`internal/modules/gptrecharge/application/submit.go`（先解密再调用；幂等键改派生）
- Test: `internal/modules/gptrecharge/infrastructure/merchant/client_test.go`（追加）、`internal/modules/gptrecharge/application/submit_test.go`（追加）

**Interfaces:**
- Consumes: `contract.SessionCredentialSource`（Task 3 定义，Task 4 实现）
- Produces:
  - `contract.CreateInput{ MerchantID uint; IdempotencyKey, CardKey, Email, AccountID, AccessToken, SessionToken string }`
  - `SubmitOptions` 新增字段 `Sessions gptcontract.SessionCredentialSource`
  - 幂等键：`hex(HMAC-SHA256(key=sha256(indexSecret+"|idempotency"), msg=tenantID+"|"+strconv(orderID)+"|"+strconv(attemptNo)))`，64 字符；替换现有 `HMAC(taskID|attemptNo)`（`submit.go:539`）

- [ ] **Step 1: 写失败测试**

```go
func TestCreateSendsAccessAndSessionToken(t *testing.T) {
	// httptest 上游：断言 body 含 token.accessToken=="tok-secret"、token.sessionToken=="sess-secret"、
	// token.user.email=="buyer@example.com"、token.account.id=="acct-9"、orderType=="card_key"、cardKey=="PLUS-1"
	// 断言 header Idempotency-Key == "abc123"
}

func TestIdempotencyKeyIsStablePerAttempt(t *testing.T) {
	// 同 (tenant,order,attempt) 两次调用相等；attempt+1 不等；长度 == 64
}

func TestSubmitDecryptsOnlyInsideRequestScope(t *testing.T) {
	// fake Sessions.LoadForSubmit 返回凭据；断言上游请求体里确实带上了凭据（解密生效）
	// 断言：提交返回后 task.Status==queued 且 Sessions.EraseAfterSubmit 已被调用一次、reason=="consumed"
	//（擦除触发点固定在「提交有确定结局」处：201/200 受理、或 T12 的确定失败分支；结局不明不擦）
}
```

- [ ] **Step 2: 跑红** → FAIL（`CreateInput` 无 `AccessToken`）。

- [ ] **Step 3: 实现**：`Create` 组 body 时补 `token.accessToken`/`token.sessionToken`（空值则不写，但本流程必填）；`Submit` 在 `ClaimSubmit` 成功后 `Sessions.LoadForSubmit(ctx, orderID)`，凭据只留在局部变量、不写任何日志字段；受理成功后立即 `Sessions.EraseAfterSubmit(sessionID, EraseReasonConsumed)`（幂等：已擦除的行返回 false，不报错）。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/...` → 全绿。

- [ ] **Step 5: 提交**：`git commit -m "feat(gptrecharge): 提交上游携带会话凭据与按订单/尝试派生的幂等键"`

### Task 12: 失败分流、人工退款资格与库存证据（R01、R02）

> F01 整改：本任务**不得产出 `refund_pending`**。履约侧只写既有合法边 `submitting → manual_review`；`refund_pending` 只能由财务 `BeginRefund` 认领收据后产生。
> F02 整改：卡处置按六行规则表；首发不做自动换卡重试。

**Files:**
- Create: `internal/modules/gptrecharge/domain/upstream.go`
- Modify: `internal/modules/gptrecharge/application/submit.go:285-363`（把 `MerchantFailure` 分支改为「分类 → 落证据 → `manual_review` + 卡处置」）
- Test: `internal/modules/gptrecharge/domain/upstream_test.go`、`internal/modules/gptrecharge/application/submit_test.go`（追加）
- Modify: `internal/modules/gptrecharge/application/{poll,refund}.go`、`infrastructure/gormstore/{access,refund}.go`（相对于 gptrecharge 模块）、对应 contract、后台复核入口及 `internal/modules/order/application/refund/recharge.go`。复用既有复核记录、事件、权限与事务。新增权限时同步角色种子与覆盖测试。
- Test: 退款应用包、复核仓储和 T21 #5–7，使用真实事务与库存端口，禁止以纯函数测试替代。

**Interfaces:**
- Consumes: `contract.MerchantFailure{Code int}`、`contract.Result`、`Store.MarkManualReview`、`Store.FreezeTask`
- Produces:
  - `type FailureClass string`；常量 `FailureSessionExpired="session_expired"`、`FailureBusinessRejected="business_rejected"`、`FailureCardUnusable="card_unusable"`、`FailureProtocol="protocol"`、`FailureThrottled="throttled"`、`FailureUpstream="upstream"`、`FailureUnknown="unknown"`
  - `func ClassifyUpstreamFailure(httpStatus, code int) FailureClass`
  - `type Disposition string`；**只有两个值**：`DisposeManualReview="manual_review"`、`DisposeRetryAfterAuth="retry_after_auth"`（后者仅用于「会话过期类」：进 `manual_review` 并由客服/补交入口推进 `awaiting_auth`，**仍不产生 `refund_pending`**）
  - `func (c FailureClass) Disposition() Disposition`
  - 失败分类只产生 `CardHold`（保持原预占）或 `CardIsolate`（风险隔离）。释放由订单结束事务独立判断，不从错误码推导。
  - `func (c FailureClass) CardRule() CardRule`
  - 正常已付款单仅在明确失败、订单结束且有独立未消耗证明时释放原卡。证明须对应本次尝试及原卡，可用可靠的未外发记录或上游明确未耗回执。缺少本地交付记录、卡仍预占、HTTP 400、退款到账均不能替代证明。没有证明时照常登记已发生的退款，保留预占并标记隔离，告警跟进，不得恢复可售。已用、停用或有争议的卡不可回池。未付正常关闭且从未外发的订单沿用原释放流程。

- [ ] **Step 1: 写失败测试**（表驱动，逐码断言三条：类 / 去向 / 卡规则）

```go
func TestClassifyUpstreamFailureTable(t *testing.T) {
	cases := []struct{ status, code int; class FailureClass; disp Disposition; card CardRule }{
		{400, 40005, FailureSessionExpired, DisposeRetryAfterAuth, CardHold},
		{400, 40008, FailureSessionExpired, DisposeRetryAfterAuth, CardHold},
		{400, 40024, FailureSessionExpired, DisposeRetryAfterAuth, CardHold},
		{400, 40027, FailureSessionExpired, DisposeRetryAfterAuth, CardHold},
		{400, 40020, FailureBusinessRejected, DisposeManualReview, CardHold},
		{400, 40009, FailureBusinessRejected, DisposeManualReview, CardHold},
		{400, 40022, FailureUpstream, DisposeManualReview, CardHold},
		{400, 40012, FailureUpstream, DisposeManualReview, CardHold},
		{409, 40902, FailureCardUnusable, DisposeManualReview, CardIsolate},
		{409, 40903, FailureCardUnusable, DisposeManualReview, CardIsolate},
		{409, 40904, FailureProtocol, DisposeManualReview, CardHold},
		{422, 42200, FailureProtocol, DisposeManualReview, CardHold},
		{429, 42902, FailureUnknown, DisposeManualReview, CardHold},   // 未知→冻结人工（T13）
		{503, 50300, FailureUnknown, DisposeManualReview, CardHold},
		{500, 50001, FailureUnknown, DisposeManualReview, CardHold},
		{0, 0, FailureUnknown, DisposeManualReview, CardHold},          // 超时/无响应
	}
	for _, c := range cases { /* 三断言 */ }
}

func TestDefiniteFailureNeverProducesRefundPending(t *testing.T) {
	// 逐个回放上表「明确失败」用例（排除 FailureUnknown）：
	// 断言 task.Status == manual_review（从未出现 refund_pending）；refund 表新增行数 == 0
}

func TestRefundDecisionRequired(t *testing.T) {
    // 普通备注、未知结果、待核验、过期裁决、其他冻结均拒绝。明确失败经授权裁决后可认领。
    // 并发裁决、退款、交付不互相绕过，认领回滚后收据与任务同步恢复。
}
func TestRefundCompletionReleasesCardExactlyOnce(t *testing.T) {
    // 正常实收 + 有效裁决 + 原卡未耗证据，真实 BeginRefund / ConfirmRefund 后只释放一次。
    // 缺证对照组退款照常落账，原卡隔离不可售。重复确认不重复记账或释放。
    // 异常实收退款不修改正常任务和原卡。
}
```

- [ ] **Step 2: 跑红**：`go test ./internal/modules/gptrecharge/domain/ -run TestClassifyUpstreamFailureTable -v` → FAIL（`undefined: ClassifyUpstreamFailure`）。

- [ ] **Step 3: 实现并验证三条边界**

  1. 明确失败落证据并 `MarkManualReview`，失败分类只保持预占或隔离。未知统一走 T13。履约侧不直接写 `refund_pending`，不自动换卡。
  2. 对正常归属的实收，明确失败先落证据并冻结转 `manual_review`。普通复核备注不授予退款资格。有权限的财务人员须核实本次尝试已明确失败且不会继续交付，登记可退款裁决，绑定任务、版本、尝试、当前冻结原因、收据、证据引用、操作人和时间。未知、待核验、证据冲突、已交付或存在其他冻结原因时拒绝。裁决不解除其他冻结，不授予再次履约权限。 补充受控裁决事件，关联证据引用，单独校验裁决权限，不能解析自由文本授权。`BeginRefund` 是唯一退款认领入口。锁内重读并核对有效裁决及当前版本，仅对匹配的明确失败冻结允许本次退款，原有非冻结退款资格与金额校验保留。认领收据、生成退款请求号、任务转 `refund_pending` 同事务提交，冲突则回滚。认领成功后财务在网关人工原路退，结果不明先核账，不再次打款。到账后 `ConfirmRefund` 凭渠道证据幂等记账并关闭正常订单。异常实收只处理对应收据，不动正常任务或卡。退款裁决仅限本次申请。若裁决后发生冲正、新的证据冲突、任务版本或尝试变化，原裁决失效。即使首个冻结原因没有改变，也必须拒绝旧裁决。退款结果未知时保留原退款请求号和在途状态，只有渠道证明确未打款才可撤销认领。曾经外发的失败单退回人工复核，不自动恢复履约。
  3. 调整 `RefundEligible` 与 `BeginRefund` 的锁内资格检查，保留通用冻结保护，按当前任务版本及尝试复核裁决，禁止先解冻再另开事务。修改 `ConfirmRefund → releaseUnusedHoldAfterRefund`，在原事务核对原预占、SKU、子单、尝试与未耗证据。满足条件才调用 `FinishRecharge(..., false, now)`。缺证明保持预占并隔离，写审计、提交后告警。数据库故障按事务回滚并用原渠道凭证补记，禁止重复打款。
  4. **核对两层条件更新**。现有 `RecordAdminReview` 只记录备注，事件没有独立的退款裁决字段。复用事件表增加受控事件类型和可追溯证据引用，绑定裁决后的任务版本、尝试、收据与冻结原因，不依赖自由文本。裁决与任务版本更新同事务，过期并发操作不得同时生效。
  5. `gormstore/refund.go` 的通用 `ClaimRefundTransition` 要求冻结原因为空，保留这一限制。对已裁决的明确失败，在 `BeginRefund` 原事务内使用专用条件更新，从 `manual_review` 原子推进至 `refund_pending`，同时消耗匹配裁决、仅清除本次允许处理的失败冻结并保留审计。核对原状态、版本、尝试、冻结原因与收据，未命中则回滚。不得先解除冻结再认领。认领后仍以在途退款阻断交付，到账走原 `ConfirmRefund`。
  6. `FreezeTask` 保留首个原因，后到冲正或收据冲突可能不改变状态和原因。此类事件落库时必须同事务推进任务版本，认领时检查未解决冲突与冲正事实。覆盖“先裁决、再冲正、最后认领”及“冲正后重新裁决”两种顺序，均拒绝。确认未打款沿用 `ResolveUnpaidRefund`，已外发单回人工并重新裁决，旧裁决不能复用。

- [ ] **Step 4: 跑绿**　`go test ./internal/modules/gptrecharge/... ./internal/modules/order/application/refund`，另跑 T21 #5–7。

- [ ] **Step 5: 提交**：`git commit -m "feat(gptrecharge): 明确失败落证据转人工，卡按库存六行规则处置"`

### Task 13: 结局不明 → 冻结订单与库存 + 转人工（不重发、不退款、不回池）

> F03 整改（保守口径）：**不做自动重试、不引入业务窗口字段、不复用 `next_action_at`**。
> 事实核对：`ClaimSubmit` 只领取 `queued` → `submitting`（`gormstore/attempt.go:33`，且 CAS 条件里还要求 `grant_expires_at > now` 等字段，T10 保留这些条件）；它**不能**重新领取 `submitting` 的任务。任何「重新领取同一 attempt 重发」的设计都需先改 `ClaimSubmit`，本期明确不做。

**Files:**
- Modify: `internal/modules/gptrecharge/application/submit.go`（`ResolveUnknown` 与传输错误分支：改为冻结 + 转人工 + 擦除，删掉任何重新入队/重新领取路径）
- Modify: `internal/modules/gptrecharge/application/reconcile.go`（沿用过期租约扫描，禁止重新派发）
- Test: `internal/modules/gptrecharge/application/submit_test.go`、`reconcile_test.go`（追加）

**Interfaces:**
- Consumes: `Store.MarkManualReview`（`submitting → manual_review`，同时写 `frozen_reason`）、`Store.FreezeTask`、`Sessions.EraseAfterSubmit`
- Produces:
  - `const UnknownOutcomeReason = "upstream_unknown"`（写入 `frozen_reason` 与事件字段，便于检索待人工单量）
  - 既有 `ListExpiredSubmitting` 处理租约过期的 `submitting`，走 `ResolveUnknown`。不要用仅扫描 `processing / verification` 的 `ListStuckInFlight` 判断建单租约。
  - **明确删除**：T12 曾预留的 `MarkUnknownWindow` / `unknownRetryWindow` / `unknownRetryBackoff` 一概不实现

- [ ] **Step 1: 写失败测试**

```go
func TestUnknownOutcomeFreezesWithoutRetry(t *testing.T) {
	// fake merchant 第 1 次返回 timeout error
	// 断言：上游 Create 调用次数 == 1（没有第二次）；
	//      task.Status == manual_review 且 task.FrozenReason == "upstream_unknown"；
	//      EnqueueSubmit 未被再次调用（fake queue 计数 == 0）；
	//      会话 payload_ciphertext == "" 且 erase_reason == "manual_review"
}

func TestUnknownOutcomeNoRefundNoCardRelease(t *testing.T) {
	// 同上场景：退款表新增 0 行；预留卡仍属本单（未释放、未核销）
}

func TestExpiredSubmittingNeverReplays(t *testing.T) {
    // 租约到期后执行两轮对账，确认仅冻结转人工，无重发、退款或放卡。
}
```

- [ ] **Step 2: 跑红**：`go test ./internal/modules/gptrecharge/application/ -run 'TestUnknown|TestExpiredSubmitting' -v` → FAIL。

- [ ] **Step 3: 实现**　外发结局未知与租约过期复用 `ResolveUnknown`，按版本和尝试条件冻结，记事件、执行既有清理并告警。重复投递不得再次外发，核对队列禁重试策略，不依赖错误名称阻止重投。保留 `next_action_at` 的租约语义。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/application/ -run 'TestUnknown|TestExpiredSubmitting' -v` → PASS。

- [ ] **Step 5: 提交**：`git commit -m "fix(gptrecharge): 结局不明改为冻结转人工，取消自动重发"`

### Task 14: 查询结果分级处理 + 核销六条件 + 残留密文兜底擦除

> F06 整改：恢复「待核验分级」，不得简化成「一律转人工」。
> F08 整改：核销必须逐条满足六条件；`IsDeliverable()` 语义不放宽。

**Files:**
- Modify: `internal/modules/gptrecharge/application/poll.go:80-430`（`IsInProgress` 自动轮询、`success` 分支走核销六条件、其余分支 → `manual_review`）
- Test: `internal/modules/gptrecharge/application/poll_test.go`（追加）

**Interfaces:**
- Consumes: `contract.Result.IsDeliverable()`（`success && payment_confirmed`）、`contract.Result.IsInProgress()`（`pending|processing|checking`）、`Store.MarkReviewAfterQuery`、`Store.EraseSessionByOrderID`
- Produces: `PollOptions` 新增 `Sessions gptcontract.SessionCredentialSource`（仅作**兜底擦除**）；分类映射固定为：
  - `IsInProgress()` → 继续轮询（`ScheduleNextAction` 既有退避），**不改状态、不放卡、不退款**
  - `IsDeliverable()` → 进入核销（六条件全部通过才 `succeeded`）
  - `success` 但 `payment_confirmed=false` → `manual_review(reason="verification_ambiguous")`
  - `failed` → `manual_review(reason="upstream_failed")`（卡按失败原因：`卡不可用` 类 → 隔离，其余保持预占）
  - 先读一级 `status`。仅当其为 `pending_verification` 时，再读 `subscription_verification_state`。子状态 `pending` / `checking` 保持 `verification` 并退避查询原单，`needs_attention` / `failed` 或缺失、无法识别的值转人工核实。两种 `payment_confirmed` 都不得单独决定去向。整个待核验期间不退款、不重充、不放卡，只有一级 `success`、`payment_confirmed=true` 且核销条件全部满足才交付。
  - 保留 `PollService.dispatch` 的两层分流。一级 `checking` 用例不能替代核验子状态用例。

- [ ] **Step 1: 写失败测试**

```go
func TestInProgressKeepsPollingWithoutSideEffects(t *testing.T) {
	// 三种状态 pending/processing/checking 各一次：任务状态不变、卡未动、无退款、ScheduleNextAction 被调用
}

func TestSettleRequiresAllSixConditions(t *testing.T) {
	// 表驱动：基线六条件全满足 → succeeded；
	// 然后逐条破坏（① 收款未归属 ② upstream_uuid 不一致 ③ status!=success ④ payment_confirmed=false
	//   ⑤ 预留卡与交付卡不一致 ⑥ 已退款/冻结/已有交付记录）→ 每一条都必须「不核销」
}

func TestSuccessWithoutPaymentConfirmedGoesManual(t *testing.T) { /* → manual_review，无退款、无重充 */ }

func TestQueryFailedGoesManualNotRefund(t *testing.T) {
	// failed → manual_review；refund 表新增 0 行；卡不可用原因 → 隔离，其余保持预占
}

func TestPendingVerificationBySubstate(t *testing.T) {
    // 固定一级 pending_verification，分别测试 payment_confirmed=true/false。
    // pending、checking 继续查原单，needs_attention、failed、未知或缺失转人工。
    // 两组均不新增建单、退款、核销或释放。随后一级 success 且满足六条件才交付一次。
}

func TestLingeringCiphertextErasedOnQuery(t *testing.T) {
	// 会话仍 attached（模拟提交阶段中断）→ 查询成功/转人工后 payload_ciphertext==""，reason 分别为 consumed / manual_review
}
```

- [ ] **Step 2: 跑红**：`go test ./internal/modules/gptrecharge/application/ -run 'TestInProgress|TestSettle|TestSuccessWithout|TestQueryFailed|TestPendingVerification|TestLingering' -v` → FAIL。

- [ ] **Step 3: 实现**：`PollService.dispatch` 按上面的映射表分派；核销分支**复用既有 `delivery.go` 事务**（它已实现六条件中的归属收款、上游归属、退款互斥、单 item、唯一交付），本任务只补两处断言式前置：`Result.PaymentConfirmed` 与「预留 `cardID` 与交付卡一致」，并在任一条件不满足时**不核销、不落交付**；`IsDeliverable()` 保持原样（不改 `contract/merchant.go`）。会话兜底擦除只在密文仍非空时执行。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/application/ -run 'TestInProgress|TestSettle|TestSuccessWithout|TestQueryFailed|TestPendingVerification|TestLingering' -v` → PASS。

- [ ] **Step 5: 提交**：`git commit -m "fix(gptrecharge): 查询结果分级 + 核销六条件 + 残留密文兜底擦除"`

### Task 15: 已付款未补交 3 小时 → 待办与告警（按 `paid_at`，不改状态）

已付款待补交订单按父单不可变 `paid_at` 计算，满 3 小时仅生成待办和告警。保留原卡预占，不改任务状态、不新增冻结、不释放、不换卡、不自动退款。后续由客服跟进，退款和库存分别按证据裁决。

> F07 整改：一律按**不可变 `paid_at`** 计算；首发实现为**待办/告警查询**，不调 `MarkManualReview`（它只匹配 `submitting`，对 `awaiting_auth` 必然不生效），不新增状态迁移，不冻结订单。

**Files:**
- Modify: `internal/modules/gptrecharge/application/reconcile.go`（新增 `reportOverdueAwaitingAuth`）、`internal/modules/gptrecharge/contract/ports.go` + `infrastructure/gormstore/reconcile.go`（新增 `ListAwaitingAuthPaidBefore(paidBefore time.Time, afterID uint, limit int) ([]*domain.Task, error)`）、`internal/modules/gptrecharge/transport/http/admin.go`（列表支持 `overdue=1` 过滤）
- Test: `internal/modules/gptrecharge/application/reconcile_test.go`（追加）、`internal/modules/gptrecharge/transport/http/admin_test.go`（追加）

**Interfaces:**
- Consumes: 父订单 `orders.paid_at`（不可变）、既有 `AdminReadStore.ListTasksFiltered`
- Produces:
  - `const overdueAwaitingAuthAfter = 3 * time.Hour`
  - `Store.ListAwaitingAuthPaidBefore(paidBefore, afterID, limit)`：`status='awaiting_auth'` 且父单 `paid_at <= paidBefore`，按任务 `id` 游标（**不读 `updated_at`**）
  - `ReconcileService.reportOverdueAwaitingAuth(ctx, now)`：逐条 `logger.Warnw("gpt_recharge_awaiting_auth_overdue", "task_id", ..., "order_id", ..., "paid_at", ..., "overdue_hours", ...)` + `alerts.AlertRecharge("awaiting_auth_overdue", taskID, attemptNo, ...)`；**不改状态、不冻结、不擦除密文（本来已擦）**
  - 后台列表 `GET /api/v1/admin/gpt-recharge/orders?overdue=1` 返回超 3 小时仍未补交的单

- [ ] **Step 1: 写失败测试**

```go
func TestOverdueAwaitingAuthUsesPaidAtNotUpdatedAt(t *testing.T) {
	// 任务 awaiting_auth，父单 paid_at = now-3h1m，但 task.updated_at = now（刚被后台看过/事件写过）
	// 断言：Reconcile 后该单被计入 overdue（告警 1 条，overdue_hours >= 3）
}

func TestFreshAwaitingAuthNotOverdue(t *testing.T) { /* paid_at = now-10m → 不计入 */ }

func TestOverdueDoesNotChangeTaskState(t *testing.T) {
	// 同一场景断言：task.Status 仍 awaiting_auth；task.FrozenReason 仍为空；无新事件写入任务状态迁移
}

func TestAdminOverdueFilter(t *testing.T) { /* ?overdue=1 只返回超时单；不带该参数行为不变 */ }
```

- [ ] **Step 2: 跑红**：`go test ./internal/modules/gptrecharge/application/ -run 'TestOverdue|TestFreshAwaitingAuthNotOverdue' -v` → FAIL。

- [ ] **Step 3: 实现**：`ListAwaitingAuthPaidBefore` 用 `JOIN orders ON orders.id = gpt_recharge_tasks.parent_order_id` 取 `paid_at`（SQLite/PG 均支持），游标 `task.id`；`reportOverdueAwaitingAuth` 每轮 reconcile 跑一次，只做日志 + 告警 + 计数；后台读模型加 `overdue` 过滤（同一 SQL 条件，`paid_at <= now-3h`）。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/... ` → 全绿。

- [ ] **Step 5: 提交**：`git commit -m "feat(gptrecharge): 已付款未补交 3 小时待办与告警（按 paid_at，不改状态）"`

---

## P4 前端与售后

### Task 16: 买家 `/recharge` 改版

**Files:**
- Modify: `frontend/user/src/views/Recharge.vue`、`frontend/user/src/api/gptRecharge.ts`（删 4 个授权端点、加 `submitSession`/`destroySession`）
- Test: 现有前端无单测框架 —— 以 `pnpm run build` + 手工验证为准（见 Step 4）

**Interfaces:**
- Consumes: `POST /api/v1/gpt-recharge/sessions`（T4）、`POST /api/v1/gpt-recharge/orders`（T6，body 增 `session_ref`）
- Produces: `submitSession(session: string): Promise<{session_ref: string; expires_at: string; email: string; account: string}>`；`createOrder(input: {...; session_ref: string})`

- [ ] **Step 1: 写失败断言（构建级）**：在 `frontend/user/src/api/gptRecharge.ts` 里先删掉 `challenge/previewGrant/confirmGrant/changeAccount` 四个导出，`grep -rn "previewGrant\|confirmGrant" frontend/user/src` 必须为 0 命中。

- [ ] **Step 2: 跑红**：`cd frontend/user && pnpm run build` → 期望因 `Recharge.vue` 仍引用被删函数而失败。

- [ ] **Step 3: 实现**：`Recharge.vue` 改为：四档卡片（价格 128/658/1088/3088，来自 `/plans`）→ 邮箱输入 → 会话粘贴框（`<textarea>`，`autocomplete="off"`，`spellcheck="false"`）→ 提交前本地校验（空/非 JSON/无 exp 直接提示「会话已过期，请重新复制」）→ 授权勾选（文案含：仅用于本次充值、持有上限 30 分钟、失败按页面说明退款、凭据会提交给上游服务商）→ 未勾选禁用按钮 → 先 `submitSession` 拿 `session_ref` → 再 `createOrder` → 跳支付。凭据只存组件内存，不得写 `localStorage/sessionStorage`。

- [ ] **Step 4: 跑绿**：`pnpm run build` 成功；手工检查 DevTools → Application 无凭据残留、Network 无凭据出现在 URL。

- [ ] **Step 5: 提交**：`git commit -m "feat(recharge): 买家页改为提交会话 + 授权勾选"`

### Task 17: 订单页进度、补交会话与销毁入口

**Files:**
- Modify: `frontend/user/src/views/RechargeOrder.vue`、`RechargeOrderDetail.vue`、`frontend/user/src/api/gptRecharge.ts`
- Modify（后端支撑）: `internal/modules/gptrecharge/transport/http/session.go`（`POST /orders/:order_id/session` 已存在，补「补交后触发 awaiting_auth→queued」接线）、`internal/modules/gptrecharge/application/credential/session.go`（`AttachToOrder` 成功后调 `Store.Claim(awaiting_auth→queued)` + `EnqueueSubmit`）
- Test: `internal/modules/gptrecharge/application/credential/session_test.go`（追加）

**Interfaces:**
- Consumes: Task 4 的 `AttachToOrder`、`Store.Claim`、Task 12 的 `FailureSessionExpired`（判定任务是否因「会话过期类失败」进入 `manual_review`）
- Produces: `attachOrderSession(orderId: number, sessionRef: string)`；后端 `AttachToOrder` 语义扩展为「绑定新会话 + 若任务在 `awaiting_auth`（含由 `manual_review` 且 `frozen_reason=session_expired` 经合法边 `manual_review → awaiting_auth` 先转入）则推入 `queued` 并 `EnqueueSubmit`」

- [ ] **Step 1: 写失败测试**

```go
func TestAttachToOrderRequeriesAwaitingAuthTask(t *testing.T) {
	// task 在 awaiting_auth + 新会话合法 → AttachToOrder 后 task.Status==queued 且 EnqueueSubmit 被调用一次
}

func TestAttachToOrderRecoversFromSessionExpiredManualReview(t *testing.T) {
	// task 在 manual_review 且 frozen_reason=="session_expired"（T12 的产物）
	// → manual_review → awaiting_auth（既有合法边）→ queued；frozen_reason 清空；EnqueueSubmit 一次
}

func TestAttachToOrderRejectsFrozenTargetTask(t *testing.T) {
	// 目标是 queued/submitting/processing，或 frozen_reason 属「非会话过期」类（如 upstream_unknown / 卡不可用）
	// → ErrSessionNotAttachable（目标冻结，防付款后换号；也防把结局不明的单重新推出）
}
```

- [ ] **Step 2: 跑红** → FAIL。

- [ ] **Step 3: 实现**：后端按上述；前端订单页按 `status` 展示阶段（已付款 → 充值中 → 成功 / 待人工 / 失败），`awaiting_auth` 显示补交框（复用 T16 的粘贴组件）与「立即销毁我的凭据」按钮（调 `DELETE /sessions/:ref`），失败态展示退款说明。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/...` + `cd frontend/user && pnpm run build` 均通过。

- [ ] **Step 5: 提交**：`git commit -m "feat(recharge): 订单页补交会话、销毁凭据与进度展示"`

### Task 18: 后台待人工队列与凭据脱敏查看留痕

**Files:**
- Modify: `frontend/admin/src/views/GptRecharge.vue`、`frontend/admin/src/api/gptRecharge.ts`、`internal/modules/gptrecharge/transport/http/admin.go`（列表过滤增加 `status=awaiting_auth|manual_review`）、`internal/modules/gptrecharge/transport/http/routes.go:38-45`（删授权相关后台端点若有、加会话掩码字段）
- Test: `internal/modules/gptrecharge/transport/http/admin_test.go`（追加）

**Interfaces:**
- Consumes: 既有 `AdminReadStore.ListTasksFiltered`、`AuditRecorder.RecordContactReveal`（复用其审计口径，操作类型 `recharge_session_reveal`）
- Produces: `GET /api/v1/admin/gpt-recharge/orders?status=manual_review` 返回项新增 `session_state`、`session_email_masked`、`session_erased_at`；`POST /orders/:id/reveal-session`（二次确认 header `X-Confirm-Reveal: 1`，无该 header 返回 428）

- [ ] **Step 1: 写失败测试**

```go
func TestAdminListMasksSession(t *testing.T) { /* 响应 JSON 不含 "tok-secret"/"sess-secret"/完整邮箱 */ }
func TestRevealRequiresConfirmation(t *testing.T) { /* 缺 X-Confirm-Reveal → 428；带该 header → 200 且审计写入一次 */ }
```

- [ ] **Step 2: 跑红** → FAIL。

- [ ] **Step 3: 实现**：列表默认掩码；明文查看走 `SessionCredentialSource.LoadForSubmit`（按 orderID 解出会话）并写审计（操作人、订单号、时间、内容摘要 = `contract.EvidenceFingerprint(email)`），响应不缓存（`Cache-Control: no-store`）。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/transport/http/` + `cd frontend/admin && pnpm run build`。

- [ ] **Step 5: 提交**：`git commit -m "feat(admin): 待人工队列与凭据脱敏查看留痕"`

---

## P5 观测与验收

### Task 19: 结构化日志事件与三个检索口径

**Files:**
- Modify: `application/credential/session.go`、`application/submit.go`、`application/poll.go`、`application/reconcile.go`、`infrastructure/gormstore/session.go`（统一 `logger.Infow/Warnw` 事件）
- Test: `internal/modules/gptrecharge/application/credential/events_test.go`（新建；用 `go.uber.org/zap/zaptest/observer` 抓日志断言事件名与字段）

**Interfaces:**
- Consumes: `internal/logger`
- Produces: 事件名与必需字段（一次定义，后续不得改名）
  - `gpt_recharge_session_created{session_id,tenant_id,email_index_prefix}`、`gpt_recharge_session_attached{session_id,order_id}`、`gpt_recharge_session_consumed{session_id,order_id}`、`gpt_recharge_session_erased{session_id,order_id,reason}`、`gpt_recharge_session_expired{session_id,reason}`（命名以 spec §11 为准；T19 已按下述串落地）
  - `submit_accepted{task_id,attempt_no,upstream_uuid}`、`submit_definite_failure{task_id,code,class,disposition}`、`submit_unknown{task_id,attempt_no,reason}`（**无 deadline 字段**：本期没有业务窗口）
  - `query_verified{task_id,status,verification_state}`、`manual_review_entered{task_id,attempt_no,reason}`、`refund_recorded{receipt_id,order_id,amount}`、`breaker_tripped{signal,streak}`、`gpt_recharge_awaiting_auth_overdue{task_id,order_id,paid_at,overdue_hours}`
  - 三个检索口径对应的字段必须齐全：**待人工单量** = `manual_review_entered` 的 `reason` 分布；**履约失败率** = `submit_definite_failure` + `submit_unknown` 对 `submit_accepted` 的比值；**擦除失败次数** = `session_erase_failed` 告警计数

- [ ] **Step 1: 写失败测试**：断言 5 个关键事件（`session_created`/`session_erased`/`submit_accepted`/`submit_unknown`/`manual_review_entered`）在对应动作发生时各出现 1 条，且字段键名与上面一致、值里不含 `tok-secret`/`sess-secret`。

- [ ] **Step 2: 跑红** → FAIL（事件缺失）。

- [ ] **Step 3: 实现**：逐点补日志；`manual_review_entered` 与 `refund_recorded` 由既有 `Alerts.AlertRecharge` 出口并行保留（告警 kind 不变）。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/gptrecharge/... -run 'TestEvents' -v` → PASS。

- [ ] **Step 5: 提交**：`git commit -m "feat(gptrecharge): 会话/履约/退款结构化事件与检索字段"`

### Task 20: 熔断（原子计数 + fail-closed + 人工恢复）与 `ReadyForSale` 行为验证

> `40022`、`40012`、建单 5xx 分别计数，各自连续 5 次即持久停售并告警，不设时间窗口。每次建单结果只记一次。仅能证明对应能力恢复的新建单受理才清相关计数，其他信号互不清零，历史订单查询成功不清计数。`42902` 单独告警，不计入三类阈值。持续限流导致无法履约或已确认上游不可用时立即停售，不等计满。
>
> 计数清零不得修改 `open`。已开启的熔断跨重启保持，仅授权管理员核实恢复后可显式解除，原子清计数并留存操作人、时间和原因。读写故障按停售处理。旧链接到账仍验款记账，暂停新外发并跟进在途订单，原单查询、对账、退款继续。
>
> T20 仅验证运行条件，不自动开售。保留独立受托授权与履约能力门禁，任何条件缺失时三入口拒绝。

**Files:**
- Modify: `internal/modules/settings/contract/store.go`（新增 `Mutate(key string, fn func(current jsonmap.JSON) (jsonmap.JSON, error)) (jsonmap.JSON, error)`）、`internal/modules/settings/infrastructure/gormstore/store.go`（实现：事务内 `SELECT ... FOR UPDATE` 行锁后读改写；SQLite 由单写连接串行化）、`internal/modules/settings/application/core.go`（透传 `Mutate`）、**接口扩方法的连带**：`internal/modules/settings/application/smtp_test.go` 的 `mockSettingRepo` 与 `internal/bootstrap/userauth/telegram_verify_test.go` 的 `unavailableTelegramSettingStore` 各补一个 `Mutate`（改既有测试文件，不新建）
- Modify: `internal/modules/gptrecharge/application/{reconcile,submit}.go`、`internal/bootstrap/gptrecharge/wiring.go` 与现有后台权限及审计入口。保留授权依赖，熔断端口追加到既有 contract。补充运维手册。
- Test: `internal/modules/settings/application/registry_validation_test.go`（追加服务委托测试，真实并发由 T21 #9 验证）、`internal/modules/gptrecharge/application/reconcile_test.go`（追加熔断断言；**只追加函数不新建文件**）、`internal/modules/gptrecharge/transport/http/orders_test.go`（三入口行为测试，追加）

**Interfaces:**
- Consumes: `settingsapp.Service.GetByKey(key) (jsonmap.JSON, error)`（既有）、新增 `Mutate`
- Produces:
  - 熔断端口区分 `Open`、`Trip(signal)`、`ClearStreak(signal)`。管理员恢复走单独受权操作，记录操作者、时间和原因，不向业务成功回调暴露恢复权限。
  - settings 键 `gpt_recharge_submit_breaker`，值 `{"open":bool,"streak":{"40022":int,"40012":int,"upstream_5xx":int},"opened_at":RFC3339}`
  - 常量 `breakerStreakThreshold = 5`；`ErrSaleBreakerOpen`
  - 在既有 `ReadyForSale` 上增加熔断判定。保留授权能力、配置、队列、限流及心跳检查。测试每一项时让其他条件独立满足，另测首次启动无状态行、缺行、损坏及读写失败。
  - 仅相关建单能力得到新受理证明时可调用 `ClearStreak`，只更新计数。查询结果不写熔断状态。持续限流确认无法履约时直接持久停售。

- [ ] **Step 1: 写失败测试**

```go
func TestBreakerCountsAreAtomicUnderConcurrency(t *testing.T) {
	// 同一 settings 行并发 5 次 Trip("40022")（goroutine + WaitGroup）
	// 断言最终 streak["40022"] == 5 且 open == true（丢计数即失败）
}

func TestBreakerStaysOpenUntilAdminRecovery(t *testing.T) {
    // 分别验证三类第 4 次不触发、第 5 次触发，其他信号不清计数。单次 42902 只告警。
    // 历史成功不得阻止第 5 次触发。开闸前清计数、迟到成功、重启、无权恢复均保持停售。
    // 持续限流确认无法履约立即停售。仅授权恢复可清 open 并留痕，其他开售条件仍须独立检查。
}

func TestBreakerFailClosedOnReadError(t *testing.T) {
	// fake settings 返回 error → ReadyForSale 返回错误，三入口停止新售
}

func TestBreakerSurvivesRestart(t *testing.T) {
	// 写入 open=true 后用新实例（新建 store/service）读 → 仍 open==true（无内存态）
}

func TestReadyForSaleReflectsRuntimeConditions(t *testing.T) {
	// 配置全开 + 熔断关，但运行条件检查失败（fake 返回 error）→ Ready == false
}
```

- [ ] **Step 2: 跑红**　验证计数丢失、错误自动恢复和状态读写故障均会被测试捕获。

- [ ] **Step 3: 实现**　复用 settings，首次初始化唯一状态行且默认停售，不能在重启时覆盖。PG 事务内锁行，SQLite 单写事务内读写。所有更新走 `Mutate`，计数与置位原子提交，事务后告警。计数清零保留原 `open`。缺行、损坏或写失败时拒绝新售并告警。不得绕过受权恢复直接改配置放行。

- [ ] **Step 4: 跑绿**：`go test ./internal/modules/settings/... ./internal/modules/gptrecharge/... ./internal/modules/gptrecharge/transport/http/ ./internal/architecture/` → 全绿（含 bootstrap 4 文件预算）。

- [ ] **Step 5: 写 runbook**　记录停售原因、旧链接收款对账、待办筛选、恢复权限和审计、三入口复核及 T21 证据位置。恢复需先确认故障消除，单独检查授权、实际履约和运行条件。不得通过测试、重启或业务回调自动放行。

- [ ] **Step 6: 提交**：`git commit -m "feat(gptrecharge): 熔断原子计数与 fail-closed，销售闸接入真实能力判定"`

### Task 21: 生产验收矩阵（真实 PostgreSQL + Redis，12 项）

> T21 使用隔离的真实 PostgreSQL 与 Redis，禁用缓存。机器核对 `TestAcceptanceMatrix` 的 12 个直属场景 `01` 至 `12`，每项恰好运行并通过一次，父测试通过，进程成功，零失败、零跳过。环境缺失、无匹配、漏项、重复、额外场景、输出不完整或记录不全均阻断。记录候选 Git commit、镜像标识、数据库及 Redis 版本、运行时间、命令、逐项结果与脱敏证据。

**Files:**
- Create: `docs/ops/gpt-recharge-acceptance-matrix.md`（执行记录模板 + 每项结论 + 证据位置）
- Test: `internal/app/httpserver/integrationtest/acceptance_matrix_test.go`（计划新建，`//go:build acceptance`）。在既有 CI 或验收脚本加入结果核对，复用现有工具。

**Interfaces:**
- Consumes: T1–T20 产出及隔离测试环境 `DATABASE_URL`、`REDIS_ADDR`。缺失、连通性失败或环境不符直接失败，禁止回退内存库或生产环境。
- Produces: 父测试 `TestAcceptanceMatrix` 下固定 12 个直属子测试，子项断言在各自场景内完成。

**12 项验收（逐条落地，不得合并）**

| # | 场景 | 断言要点 |
|---|---|---|
| 01 | 回调并发 | 20 次并发回调只形成一笔有效收款、一次账务影响和一个履约资格。 |
| 02 | 崩溃恢复 | 记账后进程立即退出，重启可从持久化状态恢复，资金与任务不丢不重。 |
| 03 | 响应丢失 | 建单响应丢失，外发总数为 1，冻结转人工，原卡仍预占，不重发、不退款、不回池。 |
| 04 | 核销恢复 | 核销事务故障后恢复，库存只消费一次，交付只落一条。 |
| 05 | 裁决互斥 | 明确失败冻结经有效裁决可认领。普通备注、旧裁决、后到冲正或收据冲突不能授权退款。人工裁决、认领与交付竞争最多一个互斥结果生效。 |
| 06 | 退款幂等 | 同一收据并发认领只成功一次，回滚无残留。到账重复确认只记一笔。渠道结果未知保持在途，确证未打款后旧裁决失效。异常实收不动正常任务和卡。 |
| 07 | 库存证据 | 真实 `ConfirmRefund` 分别验证有未耗证明只释放一次、缺证照常记账但原卡隔离不可售。另验 40902/40903 隔离，无响应仅保留预占，不调用释放。 |
| 08 | 自动核验 | 一级 `pending_verification` 下子状态 `pending → checking` 后一级 `success` 且支付确认，满足六条件只核销一次。另验两种支付标志及需人工、异常子状态均不误交付。 |
| 09 | 熔断恢复 | 并发 5 次 `40022` 熔断，重启、历史成功、计数清零均不解闸。验证其他两类阈值、限流分流、配置读写故障和授权人工恢复。 |
| 10 | 旧链接到账 | 停售后旧链接付款仍验款记账并跟进，禁止新增外发，原单查询、退款不受停售影响。 |
| 11 | 逾期待办 | 付款满 3 小时且近期更新仍触发待办与告警，状态和原卡预占不变，不退款、不换卡。 |
| 12 | 运行依赖 | 独立模拟授权能力缺失、目录门禁未注入、Redis 故障与 Worker 心跳过期。逐一验证空目录、下单和支付无副作用，已有实收仍能核查和处理。 |

- [ ] **Step 1: 写验收测试骨架**：12 个子测试全部先写成「断言 → 必然失败」（用 `t.Fatalf("未实现")` 打底），确认 `-tags acceptance` 能编译并全部 FAIL。

- [ ] **Step 2: 逐个场景接通**：按 #1→#12 顺序实现（每项完成即单独提交，避免一次性大 diff）；每项都必须**真跑一次**并把日志片段与耗时写进 `docs/ops/gpt-recharge-acceptance-matrix.md`。

- [ ] **Step 3: 记录表**　T21 使用隔离的真实 PostgreSQL 与 Redis，禁用缓存。机器核对 `TestAcceptanceMatrix` 的 12 个直属场景 `01` 至 `12`，每项恰好运行并通过一次，父测试通过，进程成功，零失败、零跳过。环境缺失、无匹配、漏项、重复、额外场景、输出不完整或记录不全均阻断。记录候选 Git commit、镜像标识、数据库及 Redis 版本、运行时间、命令、逐项结果与脱敏证据。

- [ ] **Step 4: 全量运行并机器校验**　对候选版本注入测试环境变量后执行 `go test -count=1 -json -tags acceptance ./internal/app/httpserver/integrationtest/ -run '^TestAcceptanceMatrix$'`。保留原命令退出码，解析指定包的 JSON 事件，按完整测试名检查 01–12 的 run 与 pass 集合及次数，另验父测试及包通过。任何 fail、skip、未知场景、缺失、重复、无匹配或解析错误均退出非零。用缺环境、空输出、漏一项、重复一项、跳过、截断和完整通过样本验证门禁。

- [ ] **Step 5: 提交**：`git commit -m "test(gptrecharge): 生产验收矩阵 12 项（真实 PG+Redis）"`

> **生产继续停售。** T21 的 12/12 是必要条件。还须独立确认上游提供限于本次交易的受托授权、真实履约能力、支付与人工原路退款链路，以及队列、限流、心跳和库存就绪。任一条件未满足或无法确认，目录、下单、支付均不得开放。测试通过、配置开启、人工解除熔断均不能单独开售。

---

## Self-Review

**1. Spec 覆盖**（逐节对任务）：

| Spec 节 | 任务 |
|---|---|
| §4.1 复用 `awaiting_auth` | T7（付款后进 awaiting_auth）、T15（3 小时待办/告警）、T17（补交回 queued） |
| §4.2 / §6.1 / §6.2 会话 1:1 与会话表 | T1、T3、T6 |
| §6.3 交易复用与授权前置 | T10、T12、T20 |
| §7.1 主流程 | T4→T6→T7→T11→T12/T13→T14 |
| §7.2 独立销售门禁 | T10、T20、T21 #12 |
| §7.3 换号冻结 | T4（`AttachToOrder` 仅 attached 可绑）、T17（queued 拒绝） |
| §7.4 擦除七原因（含 `order_cancelled` / `refunded` / `superseded` / `manual_review`）+ 不明口径保守化 | T1、T5、T8、T11、T12、T13、T17 |
| §7.5 幂等键（仅防同尝试重复外发） | T11、T13 |
| §8.1 退款唯一入口（`refund_pending` 只由 `BeginRefund` 产生） | T12、T8、T14 |
| §8.2 结果矩阵（明确失败→`manual_review`、未知→冻结、待核验分级） | T12、T13、T14 |
| §8.3 卡库存六行规则 + 三证据分立 + `FinishRecharge` 单一事实 | T12、T14、T8 |
| §8.4 核销六条件 | T14（六条件逐条突变） |
| §9 安全 8 条 | T2/T4（掩码与不回显）、T3（密文）、T18（后台留痕）、T16（合规勾选）、Global Constraints |
| §10 前端 | T16、T17 |
| §11 可观测与停售闸（原子计数/fail-closed/人工恢复/不撤销已发链接） | T19、T20、T21（#9/#10/#12） |
| §12 测试策略 | 各任务测试 + T10 守门测试 + T21 验收矩阵 |
| §12.1 生产验收矩阵 12 项 | T21 |
| §13 分期 | P1–P5 与 T1–T21 对应（P5 = T19、T20、T21） |
| §14 明确不做 | Global Constraints（无 metrics、无分布式锁、无密钥轮换、无 grant 清理、无自动换卡、无未知重试窗口、不新增状态/基础设施/复用 `next_action_at`） |
| §15 留给实施者 | 表名/字段命名在此已定（`gpt_recharge_sessions`、`session_ref`）；轮询与退避参数在 T14 |
| §16 业务口径 | 价格/前缀/30 分钟/3 小时（按 `paid_at`）/400 分流/身份模型/结局不明 B（保守） |
| §18 评审修订记录 | F01→T12、F02→T12/T14、F03→T13、F04→T10/T20、F05→T20、F06→T14、F07→T15、F08→T14、验收矩阵→T21 |

**2. 步骤核对**　T12 需覆盖真实退款事务，T14 覆盖核验子状态，T20 覆盖人工恢复，T21 核对执行证据。

**3. 事务核对**　T12 同时验证应用资格与仓储条件更新，T20 验证持久化和受权恢复。退款、冻结、库存更新均使用各自原事务句柄。

**4. Review Focus 归属**：7 条均有对应任务测试（见上表与各任务 Step 1）。

**5. 任务数**　保留 T1–T21，未增任务。

## 评审修订记录

| 复核 | 规范与执行位置 |
|---|---|
| R01 | PRD R7、Spec §8.1、T12 与 T21 #5–6。裁决和普通备注分离，退款认领不解除其他冻结。 |
| R02 | PRD R8、Spec §8.3、T12 与 T21 #7。退款到账与原卡可售分别取证。 |
| R03 | PRD R11、Spec §11、T20 与 T21 #9–10。清计数与人工恢复分离。 |
| R04 | PRD R6、Spec §8.2、T14 与 T21 #8。按核验子状态处理。 |
| R05 | PRD §10、Spec §12.1、T21。固定 12 项逐项核对，未运行不得放行。 |

三个业务决策已定稿。R5 采用未知不重发，满 3 小时仅跟进并继续预占，熔断按信号连续 5 次计数，42902 单独告警。共 21 个任务，未执行验收。

package integrationtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	gptcrypto "github.com/dujiao-next/internal/crypto"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	categorydomain "github.com/dujiao-next/internal/modules/catalog/category/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcredential "github.com/dujiao-next/internal/modules/gptrecharge/application/credential"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	orderrefund "github.com/dujiao-next/internal/modules/order/application/refund"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentapp "github.com/dujiao-next/internal/modules/payment/application/gptrecharge"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	paymentgormstore "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"
	promotioncontract "github.com/dujiao-next/internal/modules/promotion/contract"
	promotiondomain "github.com/dujiao-next/internal/modules/promotion/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// 本文件是 T16 双库故障注入与发布演练的集成测试。并发子测试在真实 GORM 事务上驱动
// 充值领域服务（提交 / 收款归属 / 原路退款 / 访问找回 / 补偿协调闸门），断言资金
// 不变量，而不是只校验 HTTP 状态码。夹具只使用合成数据；上游商户、额度闸门、卡密
// 与告警出口均为测试替身；协调器为状态可切换的假实现（真实 Redis 路径未验证）。
//
// 环境注入：
//   - GPT_RECHARGE_TEST_PG_DSN：非空时使用 PostgreSQL，缺省走内存 SQLite。
//   - GPT_RECHARGE_TEST_REDIS_ADDR：Redis 地址；发布验收夹具的一部分。
//   - GPT_RECHARGE_RELEASE_CHECK=1：发布验收闸门；缺 PG DSN 或 Redis 地址时必须
//     FAIL（不是 skip），不得在缺真实双库夹具时悄悄放行。

const flowRechargeSecret = "flow-recharge-secret-with-32-bytes-0123456789ab"

// releaseGateError 返回发布闸门的判定结果：RELEASE_CHECK=1 且缺任一夹具时返回错误，
// 其余情况（含未开启发布检查）返回 nil。判定抽成纯函数，缺夹具 FAIL 语义才能被单测
// 钉住——否则把 Fatalf 改成 Logf 悄悄放行也不会有用例变红（复审观察项 N4）。
func releaseGateError(pgDSN, redisAddr, releaseCheck string) error {
	if strings.TrimSpace(releaseCheck) != "1" {
		return nil
	}
	if strings.TrimSpace(pgDSN) == "" || strings.TrimSpace(redisAddr) == "" {
		return errors.New("GPT_RECHARGE_RELEASE_CHECK=1 要求同时注入 PostgreSQL DSN（GPT_RECHARGE_TEST_PG_DSN）" +
			"与 Redis 地址（GPT_RECHARGE_TEST_REDIS_ADDR），当前缺夹具，拒绝放行")
	}
	return nil
}

// releaseFixtureSummary 只报告双库夹具是否就绪，不输出任何连接串内容。缺陷 30：
// DSN 与 Redis 地址都可能内嵌密码，发布检查的 t.Logf 会随 -v 或失败日志进 CI，
// 因此日志只允许出现 ready / missing，绝不回显地址本身。
func releaseFixtureSummary(pgDSN, redisAddr string) string {
	return fmt.Sprintf("fixtures ready (postgres: %s, redis: %s)", fixturePresence(pgDSN), fixturePresence(redisAddr))
}

// fixturePresence 把夹具注入情况压成 ready / missing，避免任何连接串片段外泄。
func fixturePresence(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "missing"
	}
	return "ready"
}

// flowDBSeq 给每个夹具分配独立的内存库名。不能用 time.Now().UnixNano()：
// 并行子测试可能落在同一时钟刻度上，导致两个夹具共用同一个 cache=shared 内存库，
// 触发 "table orders already exists" 的随机失败（实测约 1/5 概率）。
var flowDBSeq atomic.Uint64

// ensureFlowSchema 在真实 PostgreSQL 上为单个夹具建独立 schema；schema 名由本进程
// 自增序号生成，不含外部输入，直接拼进 DDL 不会引入注入面。
func ensureFlowSchema(pgDSN, schema string) error {
	base, err := gorm.Open(postgres.Open(pgDSN), &gorm.Config{})
	if err != nil {
		return err
	}
	if err := base.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE").Error; err != nil {
		return err
	}
	if err := base.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		return err
	}
	sqlDB, err := base.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

func flowTestDB(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	pgDSN := strings.TrimSpace(os.Getenv("GPT_RECHARGE_TEST_PG_DSN"))
	var dialector gorm.Dialector
	var dsn string
	if pgDSN != "" {
		// 并行子测试共用一个 PostgreSQL 库时必须隔离 schema，否则各自的 AutoMigrate
		// 会在 pg_class/pg_type 上撞车（duplicate key ... relname_nsp_index）。
		schema := fmt.Sprintf("flow_%d", flowDBSeq.Add(1))
		require.NoError(t, ensureFlowSchema(pgDSN, schema))
		dialector = postgres.Open(pgDSN + " search_path=" + schema)
	} else {
		dsn = fmt.Sprintf("file:gpt_flow_%d?mode=memory&cache=shared&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", flowDBSeq.Add(1))
		dialector = sqlite.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{})
	require.NoError(t, err)
	// SQLite 单写者：主连接池串行化事务，CAS 条件更新裁决同代次竞争；退款事务内
	// 对支付行的只读查询另走一条独立连接，避免同一事务自取连接造成自死锁。
	second := db
	if pgDSN == "" {
		sqlDB, err := db.DB()
		require.NoError(t, err)
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		second, err = gorm.Open(sqlite.Open(dsn), &gorm.Config{})
		require.NoError(t, err)
		secondDB, err := second.DB()
		require.NoError(t, err)
		secondDB.SetMaxOpenConns(1)
	}
	require.NoError(t, db.AutoMigrate(
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&orderdomain.OrderRefundRecord{},
		&categorydomain.Category{},
		&productdomain.Product{},
		&productdomain.ProductSKU{},
		&cardsecretdomain.Batch{},
		&cardsecretdomain.Secret{},
		&paymentdomain.PaymentChannel{},
		&paymentdomain.Payment{},
		&fulfillmentdomain.Fulfillment{},
		&gptdomain.Task{},
		&gptdomain.Receipt{},
		&gptdomain.Event{},
		&gptdomain.Session{},
	))
	return db, second
}

// ---- 测试替身 ----

type flowMerchant struct {
	mu           sync.Mutex
	createN      int
	lastInput    gptcontract.CreateInput
	accepted     gptcontract.Accepted
	queryResults []gptcontract.Result
	err          error
}

func (f *flowMerchant) Create(_ context.Context, in gptcontract.CreateInput) (gptcontract.Accepted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createN++
	f.lastInput = in
	return f.accepted, f.err
}

func (f *flowMerchant) lastCreate() gptcontract.CreateInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastInput
}

func (f *flowMerchant) Query(_ context.Context, _ []string) ([]gptcontract.Result, error) {
	return f.queryResults, nil
}

func (f *flowMerchant) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createN
}

type flowGate struct {
	enabled bool
	slot    bool
	taken   int
}

func (g *flowGate) SubmissionAllowed() bool { return g.enabled }

func (g *flowGate) TakeMerchantSlot(_ context.Context, _ string) (bool, error) {
	g.taken++
	return g.slot, nil
}

func (g *flowGate) ReleaseMerchantSlot(_ context.Context) {}

type flowCards struct {
	card gptcontract.ReservedCard
}

func (c *flowCards) ReservedRechargeCard(_ uint) (gptcontract.ReservedCard, error) {
	return c.card, nil
}

func (c *flowCards) IsolateReservedCard(_, _ uint) error { return nil }

type flowReader struct{}

func (r *flowReader) GetRechargeOrderSnapshot(orderID uint) (gptcontract.OrderSnapshot, error) {
	return gptcontract.OrderSnapshot{
		OrderNo:  fmt.Sprintf("RG-%d", orderID),
		SKUCode:  "PLUS",
		Amount:   "100.00",
		Currency: "CNY",
		Status:   "paid",
		BizType:  constants.FulfillmentTypeGPTRecharge,
	}, nil
}

type flowAlerts struct {
	mu    sync.Mutex
	kinds []string
}

func (a *flowAlerts) AlertRecharge(kind string, _ uint, _ int, _ string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, kind)
}

// flowCoordinator 是协调器（队列 / 调度器 / 心跳）的状态可切换假实现，用于演练
// ReadyForSale 开售闸门在 Redis 断连、心跳过期、调度器停止、队列禁用与恢复后的
// 判定；它不连接真实 Redis，真实适配器路径未验证。
type flowCoordinator struct {
	mu               sync.Mutex
	queueEnabled     bool
	limiterAvailable bool
	submissionOn     bool
	aliveAt          time.Time
	aliveErr         error
	enqueuedSubmit   []uint
}

func (c *flowCoordinator) EnqueueSubmit(taskID uint, _ int, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enqueuedSubmit = append(c.enqueuedSubmit, taskID)
	return nil
}

func (c *flowCoordinator) EnqueueQuery(_ uint, _ int, _ time.Duration) error { return nil }

func (c *flowCoordinator) EnqueueReconcile() error { return nil }

func (c *flowCoordinator) SubmissionAllowed() bool { return c.submissionOn }

func (c *flowCoordinator) TakeMerchantSlot(_ context.Context, _ string) (bool, error) {
	return true, nil
}

func (c *flowCoordinator) ReleaseMerchantSlot(_ context.Context) {}

func (c *flowCoordinator) MarkAlive(_ context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.aliveAt = time.Now().UTC()
	return c.aliveErr
}

func (c *flowCoordinator) LastAlive(_ context.Context) (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.aliveAt, c.aliveErr
}

func (c *flowCoordinator) QueueEnabled() bool { return c.queueEnabled }

func (c *flowCoordinator) RateLimiterAvailable(_ context.Context) (bool, error) { return true, nil }

// ---- 夹具 ----

// flowEncryptTargetEmail 用与仓储相同的派生密钥加密授权目标邮箱。
func flowEncryptTargetEmail(t *testing.T, email string) string {
	t.Helper()
	ciphertext, err := gptcrypto.Encrypt(gptcrypto.DeriveKey(flowRechargeSecret), email)
	require.NoError(t, err)
	return ciphertext
}

func flowEncryptedContact(t *testing.T, db *gorm.DB, task *gptdomain.Task) {
	t.Helper()
	store := gptgormstore.New(db, flowRechargeSecret)
	require.NoError(t, store.CreateTask(task))
}

// seedFlowOrder 落库一个充值父子单、订单项与任务；orderStatus 控制父/子单是否已付，
// withReceipt 控制是否落一笔已归属实收。reservedCard 为 true 时预占一张内部卡密。
func seedFlowOrder(t *testing.T, db *gorm.DB, seq uint, orderStatus string, taskStatus gptdomain.Status, withReceipt, reservedCard bool) *gptdomain.Task {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(time.Hour)

	parent := &orderdomain.Order{
		OrderNo:          fmt.Sprintf("DJRGP-FLOW-%d", seq),
		UserID:           0,
		Status:           orderStatus,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		WalletPaidAmount: money.FromDecimal(decimal.Zero),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		BizType:          constants.FulfillmentTypeGPTRecharge,
		ExpiresAt:        &expires,
		ClientIP:         "203.0.113.20",
		PaidAt:           ptrTime(now),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if orderStatus == constants.OrderStatusPendingPayment {
		parent.PaidAt = nil
	}
	require.NoError(t, db.Create(parent).Error)

	child := &orderdomain.Order{
		OrderNo:          fmt.Sprintf("DJRGP-FLOW-%d-CHILD", seq),
		ParentID:         &parent.ID,
		UserID:           0,
		Status:           orderStatus,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		WalletPaidAmount: money.FromDecimal(decimal.Zero),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		BizType:          constants.FulfillmentTypeGPTRecharge,
		ExpiresAt:        &expires,
		ClientIP:         "203.0.113.20",
		PaidAt:           ptrTime(now),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if orderStatus == constants.OrderStatusPendingPayment {
		child.PaidAt = nil
	}
	require.NoError(t, db.Create(child).Error)

	item := &orderdomain.OrderItem{
		OrderID:         child.ID,
		ProductID:       1,
		SKUID:           101,
		TitleJSON:       jsonmap.JSON{"zh-CN": "充值套餐"},
		SKUSnapshotJSON: jsonmap.JSON{"sku_code": "PLUS"},
		Quantity:        1,
		UnitPrice:       money.FromDecimal(decimal.NewFromInt(100)),
		TotalPrice:      money.FromDecimal(decimal.NewFromInt(100)),
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	require.NoError(t, db.Create(item).Error)

	if reservedCard {
		flowSeedReservedCard(t, db, child.ID)
	}

	grantExpires := now.Add(time.Hour)
	task := &gptdomain.Task{
		TenantID:           "main",
		ParentOrderID:      &parent.ID,
		ChildOrderID:       child.ID,
		RequestKey:         fmt.Sprintf("flow-req-%d", seq),
		Status:             taskStatus,
		AttemptNo:          0,
		BrowserDigest:      "digest-A",
		AccessVersion:      0,
		Contact:            "buyer@example.com",
		GrantRefCiphertext: "grant-ciphertext",
		GrantExpiresAt:     &grantExpires,
		TargetAccountID:    ptrString("acct-flow"),
		TargetDigest:       ptrString("target-digest"),
		// 授权目标邮箱密文：提交以授权目标为上游 email，联系方式不参与（缺陷 19）。
		TargetEmailCiphertext: flowEncryptTargetEmail(t, "buyer@example.com"),
		ChallengeDigest:       ptrString("challenge-digest"),
		ChallengeExpiresAt:    &grantExpires,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	flowEncryptedContact(t, db, task)

	if withReceipt {
		receipt := &gptdomain.Receipt{
			Provider:           constants.PaymentProviderEpay,
			MerchantAccount:    "M1001",
			ChannelTradeNo:     fmt.Sprintf("T-FLOW-%d", seq),
			GatewayOrderNo:     fmt.Sprintf("RGP-FLOW-%d", seq),
			PaymentID:          nil,
			OrderID:            &parent.ID,
			FulfillmentOrderID: &parent.ID,
			Amount:             money.FromDecimal(decimal.NewFromInt(100)),
			Currency:           "CNY",
			EvidenceSource:     paymentcontract.EpayEvidenceSourceCallback,
			ProofKind:          paymentcontract.EpayProofCallbackMD5Signed,
			Disposition:        gptdomain.ReceiptDispositionAttributed,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		require.NoError(t, gptgormstore.New(db, flowRechargeSecret).CreateReceipt(receipt))
	}
	return task
}

func flowSeedReservedCard(t *testing.T, db *gorm.DB, childID uint) {
	t.Helper()
	now := time.Now().UTC()
	card := &cardsecretdomain.Secret{
		ProductID:  1,
		SKUID:      101,
		Status:     cardsecretdomain.StatusReserved,
		OrderID:    &childID,
		Purpose:    cardsecretdomain.PurposeRecharge,
		ReservedAt: &now,
		Secret:     fmt.Sprintf("reserved-secret-%d", childID),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	require.NoError(t, db.Create(card).Error)
}

func flowReservedCards(t *testing.T, db *gorm.DB, childID uint) []cardsecretdomain.Secret {
	t.Helper()
	var cards []cardsecretdomain.Secret
	// 按唯一卡密查询：关单释放后 order_id 被清空，不能再按 order_id 过滤。
	require.NoError(t, db.Where("secret = ?", fmt.Sprintf("reserved-secret-%d", childID)).Find(&cards).Error)
	return cards
}

func flowLoadTask(t *testing.T, db *gorm.DB, id uint) gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	require.NoError(t, db.First(&task, id).Error)
	return task
}

func flowListReceipts(t *testing.T, db *gorm.DB, orderID uint) []gptdomain.Receipt {
	t.Helper()
	var receipts []gptdomain.Receipt
	require.NoError(t, db.Where("order_id = ? AND deleted_at IS NULL", orderID).Find(&receipts).Error)
	return receipts
}

func flowDeliveryCount(db *gorm.DB, orderID uint) int64 {
	var n int64
	_ = db.Model(&fulfillmentdomain.Fulfillment{}).Where("order_id = ?", orderID).Count(&n).Error
	return n
}

func flowSubmissionService(db *gorm.DB, merchant *flowMerchant, gate *flowGate, cards *flowCards, reader *flowReader) *gptapplication.SubmitService {
	return gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, flowRechargeSecret),
		Merchant: merchant,
		Gate:     gate,
		Cards:    cards,
		Alerts:   &flowAlerts{},
		Reader:   reader,
		Secret:   flowRechargeSecret,
	})
}

// flowOrderQueue 是订单超时取消 / 状态邮件入队的 noop 端口：贯通用例只验证下单主链路，
// 不依赖后台任务投递。
type flowOrderQueue struct{}

func (flowOrderQueue) Enabled() bool                                  { return true }
func (flowOrderQueue) EnqueueTimeoutCancel(uint, time.Duration) error { return nil }
func (flowOrderQueue) EnqueueStatusEmail(uint, string) error          { return nil }

// flowNoopPromotion 是促销活动仓储的 noop 实现：贯通用例不涉及活动价。
type flowNoopPromotion struct{}

func (flowNoopPromotion) GetByID(uint) (*promotiondomain.Promotion, error) { return nil, nil }
func (flowNoopPromotion) GetActiveByProduct(uint, time.Time) (*promotiondomain.Promotion, error) {
	return nil, nil
}
func (flowNoopPromotion) GetAllActiveByProduct(uint, time.Time) ([]promotiondomain.Promotion, error) {
	return nil, nil
}
func (flowNoopPromotion) Create(*promotiondomain.Promotion) error { return nil }
func (flowNoopPromotion) Update(*promotiondomain.Promotion) error { return nil }
func (flowNoopPromotion) Delete(uint) error                       { return nil }
func (flowNoopPromotion) List(promotioncontract.ListFilter) ([]promotiondomain.Promotion, int64, error) {
	return nil, 0, nil
}

// flowPassThroughCollectability 放行收款限额判定：贯通用例金额固定在渠道限额内。
type flowPassThroughCollectability struct{}

func (flowPassThroughCollectability) RechargeAmountLimits() (decimal.Decimal, decimal.Decimal, error) {
	return decimal.NewFromInt(1), decimal.NewFromInt(10000), nil
}

// TestRechargeSessionBoundHappyPath 跨模块贯通：真实仓储建会话 → 真实订单服务下单（绑定父单）
// → 真实收款归属（queued，不是 awaiting_auth）→ 真实提交编排（按父单取到会话、携带凭据外呼、
// 受理成功后会话擦除 consumed、密文清空）。每一段都走生产代码路径，不用替身绕过被测环节。
func TestRechargeSessionBoundHappyPath(t *testing.T) {
	ctx := context.Background()
	db, _ := flowTestDB(t)
	now := time.Now().UTC()

	// 1) 商品分类 + SKU + 一张可用内部卡（真实下单占卡所需）。
	category := categorydomain.Category{
		ID:        1,
		Slug:      "gpt-recharge-happy",
		NameJSON:  jsonmap.JSON{"zh-CN": "充值套餐分类"},
		IsActive:  true,
		CreatedAt: now,
	}
	require.NoError(t, db.Create(&category).Error)

	product := productdomain.Product{
		CategoryID:      1,
		Slug:            "gpt-recharge-happy",
		TitleJSON:       jsonmap.JSON{"zh-CN": "充值套餐"},
		PriceAmount:     money.FromDecimal(decimal.NewFromInt(100)),
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	require.NoError(t, db.Create(&product).Error)
	sku := productdomain.ProductSKU{
		ProductID:        product.ID,
		SKUCode:          "PLUS",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		CostPriceAmount:  money.FromDecimal(decimal.NewFromInt(50)),
		IsActive:         true,
		ManualStockTotal: constants.ManualStockUnlimited,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	require.NoError(t, db.Create(&sku).Error)
	cardFP := "happy-card-fp"
	keyVer := "v1"
	card := cardsecretdomain.Secret{
		ProductID:   product.ID,
		SKUID:       sku.ID,
		Secret:      "happy-card-secret",
		Status:      cardsecretdomain.StatusAvailable,
		Purpose:     cardsecretdomain.PurposeRecharge,
		Fingerprint: &cardFP,
		KeyVersion:  &keyVer,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, db.Create(&card).Error)

	// 2) 真实仓储建一条有效会话：attached、未绑单、未过期，密文 + 邮箱 / 账号掩码齐备。
	store := gptgormstore.New(db, flowRechargeSecret)
	const (
		siteID        = "main.example.test"
		browserDigest = "browser-happy-path"
		ref           = "ref-happy-path"
		email         = "happy@example.com"
		accountID     = "acct-happy"
		accessToken   = "tok-happy-access"
		sessionTok    = "sess-happy-session"
	)
	refDigest, err := store.SessionRefDigest(ref)
	require.NoError(t, err)
	emailIndex, err := store.SessionEmailIndex(email)
	require.NoError(t, err)
	payload, err := json.Marshal(map[string]string{
		"email":         email,
		"account_id":    accountID,
		"access_token":  accessToken,
		"session_token": sessionTok,
	})
	require.NoError(t, err)
	ciphertext, err := gptcrypto.Encrypt(gptcrypto.DeriveKey(flowRechargeSecret), string(payload))
	require.NoError(t, err)
	session := gptdomain.Session{
		TenantID:          siteID,
		RefDigest:         refDigest,
		BrowserDigest:     browserDigest,
		PayloadCiphertext: ciphertext,
		EmailIndex:        emailIndex,
		EmailMasked:       gptcredential.MaskEmail(email),
		AccountMasked:     gptcredential.MaskAccountID(accountID),
		State:             gptdomain.SessionAttached,
		ExpiresAt:         now.Add(gptdomain.SessionTTL),
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	require.NoError(t, store.CreateSession(&session))

	// 3) 真实订单服务下单：触发生产 BindSessionToOrder，绑定到父单（买家可见订单）。
	orderSvc := orderapp.NewOrderService(orderapp.OrderServiceOptions{
		OrderStore:        ordergormstore.New(db, flowRechargeSecret),
		ProductStore:      productgormstore.NewProductStore(db),
		ProductSKUStore:   productgormstore.NewSKUStore(db),
		PromotionRepo:     flowNoopPromotion{},
		Queue:             flowOrderQueue{},
		RechargeProductID: product.ID,
		ExpireMinutes:     15,
	})
	orderSvc.SetRechargeCollectability(flowPassThroughCollectability{})

	order, err := orderSvc.CreateRechargeOrder(gptcontract.CheckoutInput{
		SiteID:        siteID,
		SKU:           "PLUS",
		Contact:       "buyer@example.com",
		BrowserDigest: browserDigest,
		RequestKey:    "RK-HAPPY-1",
		SessionRef:    ref,
		ClientIP:      "203.0.113.10",
	})
	require.NoError(t, err)
	require.Len(t, order.Children, 1)
	childID := order.Children[0].ID

	var bound gptdomain.Session
	require.NoError(t, db.First(&bound, session.ID).Error)
	require.NotNil(t, bound.OrderID, "会话必须绑定到父单")
	require.Equal(t, order.ID, *bound.OrderID, "会话 order_id 必须等于父单 ID")
	require.NotEqual(t, childID, *bound.OrderID, "会话不得绑定到子单")

	// 4) 真实收款归属：任务必须 queued（会话有效），只产生 1 条有效收款、金额一致。
	channel := &paymentdomain.PaymentChannel{
		Name:            "易支付支付宝",
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		ConfigJSON:      jsonmap.JSON{"merchant_id": "M1001", "epay_version": "v1", "gateway_url": "https://epay.example.com"},
		IsActive:        true,
	}
	require.NoError(t, db.Create(channel).Error)

	attempt := &paymentdomain.Payment{
		OrderID:           order.ID,
		ChannelID:         channel.ID,
		ProviderType:      constants.PaymentProviderEpay,
		ChannelType:       constants.PaymentChannelTypeAlipay,
		InteractionMode:   constants.PaymentInteractionRedirect,
		Amount:            money.FromDecimal(decimal.NewFromInt(100)),
		Currency:          "CNY",
		Status:            constants.PaymentStatusInitiated,
		GatewayOrderNo:    "RGP-HAPPY-PAY",
		PaymentAttemptKey: ptrString("RGP-HAPPY-PAY"),
		ProviderPayload: jsonmap.JSON{
			"merchant_id":  "M1001",
			"epay_version": "v1",
			"biz_type":     constants.FulfillmentTypeGPTRecharge,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(attempt).Error)

	paymentStore := paymentgormstore.New(db, flowRechargeSecret)
	receiptSvc := paymentapp.NewService(paymentapp.Options{
		Config: paymentapp.Config{
			Enabled:         true,
			ProductID:       strconv.FormatUint(uint64(product.ID), 10),
			EpayChannelID:   channel.ID,
			EpayVersion:     "v1",
			MerchantBaseURL: "https://epay.example.com",
		},
		PaymentStore: paymentStore,
		ChannelStore: paymentgormstore.NewChannelStore(db),
		Creator:      nil,
		Verifier:     nil,
	})
	_, err = receiptSvc.ApplyRechargeReceipt(ctx, paymentcontract.EpayEvidence{
		MerchantID:     "M1001",
		GatewayOrderNo: "RGP-HAPPY-PAY",
		TradeNo:        "T-HAPPY-PAY",
		PaymentType:    constants.PaymentChannelTypeAlipay,
		AmountRaw:      "100.00",
		Currency:       "CNY",
		Source:         paymentcontract.EpayEvidenceSourceCallback,
		ProofKind:      paymentcontract.EpayProofCallbackMD5Signed,
		Status:         constants.EpayTradeStatusSuccess,
	})
	require.NoError(t, err)

	receipts := flowListReceipts(t, db, order.ID)
	require.Len(t, receipts, 1, "只产生一条有效收款")
	require.NotNil(t, receipts[0].OrderID)
	require.Equal(t, order.ID, *receipts[0].OrderID)
	require.Equal(t, money.FromDecimal(decimal.NewFromInt(100)), receipts[0].Amount)

	var task gptdomain.Task
	require.NoError(t, db.Where("parent_order_id = ?", order.ID).First(&task).Error)
	require.Equal(t, gptdomain.StatusQueued, task.Status, "会话有效时收款归属后任务必须 queued，不得落 awaiting_auth")

	// 5) 真实提交编排：按父单取到会话，凭据随 CreateInput 外呼；受理成功后会话擦除 consumed、密文清空。
	merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-HAPPY-1", CardKey: "PLUS-cdk-happy", OrderType: "card_key", PlanType: "plus"}}
	credSvc := gptcredential.NewService(gptcredential.Options{
		Store:     gptgormstore.New(db, flowRechargeSecret),
		AESSecret: flowRechargeSecret,
	})
	submitSvc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, flowRechargeSecret),
		Merchant: merchant,
		Gate:     &flowGate{enabled: true, slot: true},
		Cards:    &flowCards{card: gptcontract.ReservedCard{CardID: card.ID, SKUID: sku.ID, CardKey: "PLUS-cdk-happy"}},
		Alerts:   &flowAlerts{},
		Reader:   &flowReader{},
		Sessions: credSvc,
		Secret:   flowRechargeSecret,
	})
	require.NoError(t, submitSvc.Submit(ctx, task.ID, 0))

	last := merchant.lastCreate()
	require.Equal(t, email, last.Email)
	require.Equal(t, accountID, last.AccountID)
	require.Equal(t, accessToken, last.AccessToken)
	require.Equal(t, sessionTok, last.SessionToken)
	require.Equal(t, 1, merchant.createCount())

	reloadedTask := flowLoadTask(t, db, task.ID)
	require.Equal(t, gptdomain.StatusProcessing, reloadedTask.Status)

	var erased gptdomain.Session
	require.NoError(t, db.First(&erased, session.ID).Error)
	require.Equal(t, gptdomain.SessionErased, erased.State)
	require.Equal(t, gptdomain.EraseReasonConsumed, erased.EraseReason)
	require.Empty(t, erased.PayloadCiphertext, "受理成功后会话密文必须清空")
}

func ptrString(v string) *string { return &v }

func ptrTime(v time.Time) *time.Time { return &v }

// TestRechargeEndToEnd 汇聚 T16 并发资金不变量演练：
//  1. 并发提交争抢同一预留卡：仅一个 Worker 领取代次，上游只建单一次，卡不重复消耗；
//  2. 付款与关单并发：已付款不得被关单吞掉，闭单先赢则迟到款只走异常 / 原路退款路径；
//  3. 退款与提交并发：退款在途时提交被拒，不耗卡、不出现双卡 / 双退款；
//  4. 双设备并发找回：仅唯一赢家绑定访问权，另一设备被拒，旧 Cookie 失效；
//  5. 故障注入：UUID 丢失 / 旧代次重放 / 收款前拒绝 / 外呼回包丢失；
//  6. 协调器断连：停卖不影响在途推进，心跳恢复后重新放行。
func TestRechargeEndToEnd(t *testing.T) {
	pgDSN := strings.TrimSpace(os.Getenv("GPT_RECHARGE_TEST_PG_DSN"))
	redisAddr := strings.TrimSpace(os.Getenv("GPT_RECHARGE_TEST_REDIS_ADDR"))
	releaseCheck := strings.TrimSpace(os.Getenv("GPT_RECHARGE_RELEASE_CHECK"))

	// 发布验收闸门：RELEASE_CHECK=1 必须注入真实双库夹具；缺任一夹具直接 FAIL，
	// 不允许 skip 或在 SQLite 上悄悄放行发布结论。
	if err := releaseGateError(pgDSN, redisAddr, releaseCheck); err != nil {
		t.Fatalf("%v", err)
	}
	if releaseCheck == "1" {
		t.Logf("release gate: %s", releaseFixtureSummary(pgDSN, redisAddr))
	} else {
		t.Log("release gate: off (default SQLite in-memory; PG/Redis 路径未验证)")
	}

	t.Run("concurrent_submit_single_acquisition", func(t *testing.T) {
		t.Parallel()
		db, _ := flowTestDB(t)
		merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-F1", CardKey: "PLUS-cdk-1", OrderType: "card_key", PlanType: "plus"}}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 11, SKUID: 101, CardKey: "PLUS-cdk-1"}}
		reader := &flowReader{}
		task := seedFlowOrder(t, db, 1001, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		svc := flowSubmissionService(db, merchant, gate, cards, reader)

		ctx := context.Background()
		const workers = 2
		var wg sync.WaitGroup
		results := make(chan error, workers)
		barrier := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-barrier
				results <- svc.Submit(ctx, task.ID, 0)
			}()
		}
		close(barrier)
		wg.Wait()
		close(results)

		var winners, losers int
		for err := range results {
			switch {
			case err == nil:
				winners++
			case errors.Is(err, gptapplication.ErrSubmitConflict), errors.Is(err, gptapplication.ErrSubmitNotReady):
				losers++
			default:
				t.Fatalf("unexpected submit error: %v", err)
			}
		}
		// 不变量：同代次仅一个持有者，另一个必须失败。
		require.Equal(t, 1, winners, "exactly one submitter must acquire the generation")
		require.Equal(t, 1, losers, "the competing submitter must be rejected")
		// 不变量：上游建单只发生一次；预留卡在提交阶段尚未核销（仍处 reserved），
		// 重复核销由落账 Settle CAS 与唯一交付记录兜底。
		require.Equal(t, 1, merchant.createCount(), "upstream Create must be called exactly once")

		reloaded := flowLoadTask(t, db, task.ID)
		// 受理事实落库且只落一次：上游 UUID 已绑定，任务进入在途（processing）。
		require.NotNil(t, reloaded.UpstreamUUID)
		require.Equal(t, "UP-F1", *reloaded.UpstreamUUID)
		require.Equal(t, gptdomain.StatusProcessing, reloaded.Status)
		require.Equal(t, 0, reloaded.AttemptNo)
		require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID), "no delivery record at submit stage")

		// 库存事实：恰好一张预占卡，仍处 reserved，未被核销 / 未重复消耗。
		held := flowReservedCards(t, db, task.ChildOrderID)
		require.Len(t, held, 1, "exactly one reserved card held by the child order")
		require.Equal(t, cardsecretdomain.StatusReserved, held[0].Status)
		require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID))
	})

	t.Run("payment_vs_close_no_swallowed_payment", func(t *testing.T) {
		t.Parallel()
		db, _ := flowTestDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		channel := &paymentdomain.PaymentChannel{
			Name:            "易支付支付宝",
			ProviderType:    constants.PaymentProviderEpay,
			ChannelType:     constants.PaymentChannelTypeAlipay,
			InteractionMode: constants.PaymentInteractionRedirect,
			ConfigJSON: jsonmap.JSON{
				"merchant_id":  "M1001",
				"epay_version": "v1",
				"gateway_url":  "https://epay.example.com",
			},
			IsActive: true,
		}
		require.NoError(t, db.Create(channel).Error)

		// 待付款父子单 + 任务（收款尚未归属），预占一张内部卡。
		task := seedFlowOrder(t, db, 1002, constants.OrderStatusPendingPayment, gptdomain.StatusPendingPayment, false, true)
		parentID := *task.ParentOrderID
		childID := task.ChildOrderID

		attempt := &paymentdomain.Payment{
			OrderID:           parentID,
			ChannelID:         channel.ID,
			ProviderType:      constants.PaymentProviderEpay,
			ChannelType:       constants.PaymentChannelTypeAlipay,
			InteractionMode:   constants.PaymentInteractionRedirect,
			Amount:            money.FromDecimal(decimal.NewFromInt(100)),
			Currency:          "CNY",
			Status:            constants.PaymentStatusInitiated,
			GatewayOrderNo:    "RGP-FLOW-PAY",
			PaymentAttemptKey: ptrString("RGP-FLOW-PAY"),
			ProviderPayload: jsonmap.JSON{
				"merchant_id":  "M1001",
				"epay_version": "v1",
				"biz_type":     constants.FulfillmentTypeGPTRecharge,
			},
			CreatedAt: now,
			UpdatedAt: now,
		}
		require.NoError(t, db.Create(attempt).Error)

		paymentStore := paymentgormstore.New(db, flowRechargeSecret)
		receiptSvc := paymentapp.NewService(paymentapp.Options{
			Config: paymentapp.Config{
				Enabled:         true,
				ProductID:       "1",
				EpayChannelID:   channel.ID,
				EpayVersion:     "v1",
				MerchantBaseURL: "https://epay.example.com",
			},
			PaymentStore: paymentStore,
			ChannelStore: paymentgormstore.NewChannelStore(db),
			Creator:      nil,
			Verifier:     nil,
		})

		evidence := paymentcontract.EpayEvidence{
			MerchantID:     "M1001",
			GatewayOrderNo: "RGP-FLOW-PAY",
			TradeNo:        "T-FLOW-PAY",
			PaymentType:    constants.PaymentChannelTypeAlipay,
			AmountRaw:      "100.00",
			Currency:       "CNY",
			Source:         paymentcontract.EpayEvidenceSourceCallback,
			ProofKind:      paymentcontract.EpayProofCallbackMD5Signed,
			Status:         constants.EpayTradeStatusSuccess,
		}

		// 走生产取消 / 关单用例（OrderService.CancelOrder），不手改订单状态；其事务内
		// 锁内复核用途一致性、关闭任务并释放预占卡。
		orderSvc := orderapp.NewOrderService(orderapp.OrderServiceOptions{
			OrderStore:        ordergormstore.New(db, flowRechargeSecret),
			RechargeProductID: 1,
		})

		ctx := context.Background()
		var wg sync.WaitGroup
		barrier := make(chan struct{})
		payResult := make(chan error, 1)
		closeErr := make(chan error, 1)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-barrier
			// 收款归属必须成功落账：服务报错即真实失败，不得吞掉。
			_, err := receiptSvc.ApplyRechargeReceipt(ctx, evidence)
			payResult <- err
		}()
		go func() {
			defer wg.Done()
			<-barrier
			_, err := orderSvc.CancelOrder(parentID, 0)
			closeErr <- err
		}()
		close(barrier)
		wg.Wait()
		close(payResult)
		close(closeErr)

		payErr := <-payResult
		_ = <-closeErr
		require.NoError(t, payErr, "receipt attribution must persist without service error")

		reloadedTask := flowLoadTask(t, db, task.ID)
		reloadedParent, err := ordergormstore.New(db, flowRechargeSecret).GetByID(parentID)
		require.NoError(t, err)
		receipts := flowListReceipts(t, db, parentID)

		// 强断言：已注入迟到付款，回执必须落库（异常或归属），不允许"零回执即通过"。
		require.NotEmpty(t, receipts, "injected late payment must land as either attributed or exception receipt")

		var attributed, exception int
		for _, r := range receipts {
			switch r.Disposition {
			case gptdomain.ReceiptDispositionAttributed:
				attributed++
			case gptdomain.ReceiptDispositionException:
				exception++
			}
		}

		// 一致性格言：关单胜出后，凡出现该单回执，处置必须为异常（或已进入退款在途 /
		// 已退款）；绝不允许"已关单 + 有归属回执 + 无异常 / 退款记录"。
		t.Logf("race outcome: task=%s parent=%s attributed=%d exception=%d",
			reloadedTask.Status, reloadedParent.Status, attributed, exception)
		if reloadedTask.Status == gptdomain.StatusClosed {
			require.Equal(t, constants.OrderStatusCanceled, reloadedParent.Status)
			require.Equal(t, 0, attributed, "closed order must not carry an attributed receipt")
			for _, r := range receipts {
				inFlightRefund := r.RefundRequestNo != nil && *r.RefundRequestNo != ""
				require.True(t, r.Disposition == gptdomain.ReceiptDispositionException || inFlightRefund,
					"closed-order receipt must be exception or in-flight refund, got disposition=%s", r.Disposition)
			}
			// 关单释放预占卡：库存事实回到 available，不再占用子单。
			released := flowReservedCards(t, db, childID)
			for _, c := range released {
				require.Equal(t, cardsecretdomain.StatusAvailable, c.Status)
				require.Nil(t, c.OrderID)
			}
		} else {
			// 付款先赢：任务进入授权 / 排队链路，父单已付，且恰好一笔归属实收。
			require.Equal(t, gptdomain.StatusAwaitingAuth, reloadedTask.Status)
			require.Equal(t, constants.OrderStatusPaid, reloadedParent.Status)
			require.Equal(t, 1, attributed, "attributed receipt must be recorded once")
			require.Equal(t, 0, exception)
		}
	})

	t.Run("closed_order_late_payment_exception", func(t *testing.T) {
		t.Parallel()
		db, _ := flowTestDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		channel := &paymentdomain.PaymentChannel{
			Name:            "易支付支付宝",
			ProviderType:    constants.PaymentProviderEpay,
			ChannelType:     constants.PaymentChannelTypeAlipay,
			InteractionMode: constants.PaymentInteractionRedirect,
			ConfigJSON: jsonmap.JSON{
				"merchant_id":  "M1001",
				"epay_version": "v1",
				"gateway_url":  "https://epay.example.com",
			},
			IsActive: true,
		}
		require.NoError(t, db.Create(channel).Error)

		// 待付款父子单 + 任务，预占一张内部卡。
		task := seedFlowOrder(t, db, 1010, constants.OrderStatusPendingPayment, gptdomain.StatusPendingPayment, false, true)
		parentID := *task.ParentOrderID
		childID := task.ChildOrderID

		attempt := &paymentdomain.Payment{
			OrderID:           parentID,
			ChannelID:         channel.ID,
			ProviderType:      constants.PaymentProviderEpay,
			ChannelType:       constants.PaymentChannelTypeAlipay,
			InteractionMode:   constants.PaymentInteractionRedirect,
			Amount:            money.FromDecimal(decimal.NewFromInt(100)),
			Currency:          "CNY",
			Status:            constants.PaymentStatusInitiated,
			GatewayOrderNo:    "RGP-FLOW-PAY2",
			PaymentAttemptKey: ptrString("RGP-FLOW-PAY2"),
			ProviderPayload: jsonmap.JSON{
				"merchant_id":  "M1001",
				"epay_version": "v1",
				"biz_type":     constants.FulfillmentTypeGPTRecharge,
			},
			CreatedAt: now,
			UpdatedAt: now,
		}
		require.NoError(t, db.Create(attempt).Error)

		// 先走生产关单用例（真实取消路径），关闭订单并释放预占卡。
		orderSvc := orderapp.NewOrderService(orderapp.OrderServiceOptions{
			OrderStore:        ordergormstore.New(db, flowRechargeSecret),
			RechargeProductID: 1,
		})
		closed, err := orderSvc.CancelOrder(parentID, 0)
		require.NoError(t, err)
		require.Equal(t, constants.OrderStatusCanceled, closed.Status)

		// 关单胜出后到账的迟到付款：服务不得报错丢单，必须落一笔异常回执。
		receiptSvc := paymentapp.NewService(paymentapp.Options{
			Config: paymentapp.Config{
				Enabled:         true,
				ProductID:       "1",
				EpayChannelID:   channel.ID,
				EpayVersion:     "v1",
				MerchantBaseURL: "https://epay.example.com",
			},
			PaymentStore: paymentgormstore.New(db, flowRechargeSecret),
			ChannelStore: paymentgormstore.NewChannelStore(db),
		})
		evidence := paymentcontract.EpayEvidence{
			MerchantID:     "M1001",
			GatewayOrderNo: "RGP-FLOW-PAY2",
			TradeNo:        "T-FLOW-PAY2",
			PaymentType:    constants.PaymentChannelTypeAlipay,
			AmountRaw:      "100.00",
			Currency:       "CNY",
			Source:         paymentcontract.EpayEvidenceSourceCallback,
			ProofKind:      paymentcontract.EpayProofCallbackMD5Signed,
			Status:         constants.EpayTradeStatusSuccess,
		}
		payment, err := receiptSvc.ApplyRechargeReceipt(context.Background(), evidence)
		require.NoError(t, err, "late payment on closed order must record an exception, not a swallowed error")
		require.NotNil(t, payment)

		reloadedTask := flowLoadTask(t, db, task.ID)
		require.Equal(t, gptdomain.StatusClosed, reloadedTask.Status)

		// 强断言：迟到付款必须落库回执；关单后回执只允许 exception 或进入退款在途。
		receipts := flowListReceipts(t, db, parentID)
		require.NotEmpty(t, receipts, "injected late payment must land as an exception receipt")
		for _, r := range receipts {
			inFlightRefund := r.RefundRequestNo != nil && *r.RefundRequestNo != ""
			require.True(t, r.Disposition == gptdomain.ReceiptDispositionException || inFlightRefund,
				"closed-order receipt must be exception or in-flight refund, got disposition=%s", r.Disposition)
		}

		// 库存事实：关单释放预占卡，回到 available 且不再绑定子单。
		released := flowReservedCards(t, db, childID)
		require.Len(t, released, 1)
		require.Equal(t, cardsecretdomain.StatusAvailable, released[0].Status)
		require.Nil(t, released[0].OrderID)
	})

	t.Run("refund_vs_submit_no_dual_card_or_refund", func(t *testing.T) {
		t.Parallel()
		db, readDB := flowTestDB(t)
		task := seedFlowOrder(t, db, 1003, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		receipts := flowListReceipts(t, db, *task.ParentOrderID)
		require.Len(t, receipts, 1)
		receipt := receipts[0]

		// 绑定一笔成功支付，供退款链路核对实收快照。
		payment := &paymentdomain.Payment{
			OrderID:         *task.ParentOrderID,
			ChannelID:       1,
			ProviderType:    constants.PaymentProviderEpay,
			ChannelType:     constants.PaymentChannelTypeAlipay,
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			FeePolicy:       constants.PaymentFeePolicyNone,
			Currency:        "CNY",
			Status:          constants.PaymentStatusSuccess,
			GatewayOrderNo:  receipt.GatewayOrderNo,
			ProviderPayload: jsonmap.JSON{"biz_type": constants.FulfillmentTypeGPTRecharge},
			CreatedAt:       time.Now().UTC(),
			UpdatedAt:       time.Now().UTC(),
		}
		require.NoError(t, db.Create(payment).Error)
		require.NoError(t, db.Model(&gptdomain.Receipt{}).Where("id = ?", receipt.ID).
			Update("payment_id", payment.ID).Error)

		orderStore := ordergormstore.New(db, flowRechargeSecret)
		refundSvc := orderrefund.NewRechargeRefundService(orderrefund.RechargeRefundOptions{
			OrderStore: orderStore,
			Payments:   paymentgormstore.New(readDB, flowRechargeSecret),
			Settings:   nil,
		})

		merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-F3", CardKey: "PLUS-cdk-3", OrderType: "card_key", PlanType: "plus"}}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 31, SKUID: 101, CardKey: "PLUS-cdk-3"}}
		reader := &flowReader{}
		submitSvc := flowSubmissionService(db, merchant, gate, cards, reader)

		ctx := context.Background()
		var wg sync.WaitGroup
		barrier := make(chan struct{})
		refundResult := make(chan error, 1)
		submitResult := make(chan error, 1)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-barrier
			_, err := refundSvc.BeginRefund(receipt.ID, 1)
			refundResult <- err
		}()
		go func() {
			defer wg.Done()
			<-barrier
			submitResult <- submitSvc.Submit(ctx, task.ID, 0)
		}()
		close(barrier)
		wg.Wait()
		close(refundResult)
		close(submitResult)

		refundErr := <-refundResult
		submitErr := <-submitResult

		reloaded := flowLoadTask(t, db, task.ID)
		reloadedReceipt := flowListReceipts(t, db, *task.ParentOrderID)[0]
		refundWon := reloaded.Status == gptdomain.StatusRefundPending
		t.Logf("race outcome: refundWon=%v task=%s outbound=%d deliveries=%d",
			refundWon, reloaded.Status, merchant.createCount(), flowDeliveryCount(db, task.ChildOrderID))

		// 不变量：退款与提交互斥，恰有一方推进。
		if refundWon {
			require.NoError(t, refundErr, "refund claim must succeed when it wins")
			require.Error(t, submitErr, "submit must be rejected while refund is in flight")
			require.NotNil(t, reloadedReceipt.RefundRequestNo)
			require.NotEmpty(t, *reloadedReceipt.RefundRequestNo)
			// 退款在途：上游不得建单；预留卡尚未核销（落账 Settle 前不交付、不核销）。
			require.Equal(t, 0, merchant.createCount(), "no outbound submit while refund in flight")
			require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID), "no delivery / card consumption while refund in flight")
			held := flowReservedCards(t, db, task.ChildOrderID)
			require.Len(t, held, 1)
			require.Equal(t, cardsecretdomain.StatusReserved, held[0].Status)
		} else {
			require.Error(t, refundErr, "refund must be rejected when submit wins")
			require.Nil(t, reloadedReceipt.RefundRequestNo, "no refund request claimed")
			require.Equal(t, gptdomain.StatusProcessing, reloaded.Status)
			// 提交赢家：上游恰好建单一次。
			require.Equal(t, 1, merchant.createCount())
		}

		// 不变量：收款行只允许一个在途退款请求号，不出现双退款。
		var refundRequests int
		for _, r := range flowListReceipts(t, db, *task.ParentOrderID) {
			if r.RefundRequestNo != nil && *r.RefundRequestNo != "" {
				refundRequests++
			}
		}
		require.LessOrEqual(t, refundRequests, 1, "at most one in-flight refund request per receipt")
	})

	t.Run("concurrent_recovery_single_winner", func(t *testing.T) {
		t.Parallel()
		db, _ := flowTestDB(t)
		task := seedFlowOrder(t, db, 1004, constants.OrderStatusPaid, gptdomain.StatusAwaitingAuth, true, false)
		accessSvc := gptapplication.NewService(gptapplication.Options{
			Store:          gptgormstore.New(db, flowRechargeSecret),
			Reader:         &flowReader{},
			IndexSecret:    flowRechargeSecret,
			RecoverySecret: flowRechargeSecret,
		})

		actorA := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}
		code, err := accessSvc.IssueRecoveryCode(*task.ParentOrderID, actorA)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(code), 32)

		const devices = 2
		var wg sync.WaitGroup
		results := make(chan error, devices)
		barrier := make(chan struct{})
		for _, digest := range []string{"digest-B", "digest-C"} {
			wg.Add(1)
			go func(d string) {
				defer wg.Done()
				<-barrier
				_, err := accessSvc.Recover("buyer@example.com", code, gptcontract.Actor{
					TenantID:      task.TenantID,
					BrowserDigest: d,
				})
				results <- err
			}(digest)
		}
		close(barrier)
		wg.Wait()
		close(results)

		var winners, losers int
		for err := range results {
			if err == nil {
				winners++
			} else if errors.Is(err, gptapplication.ErrRecoveryInvalid) {
				losers++
			} else {
				t.Fatalf("unexpected recovery error: %v", err)
			}
		}
		require.Equal(t, 1, winners, "exactly one device may win the recovery")
		require.Equal(t, 1, losers, "the other device must be rejected")

		reloaded := flowLoadTask(t, db, task.ID)
		require.Contains(t, []string{"digest-B", "digest-C"}, reloaded.BrowserDigest)
		winnerDigest := reloaded.BrowserDigest
		require.Equal(t, uint64(1), reloaded.AccessVersion, "access version advances exactly once")

		// 未赢设备的摘要没有写进任务：它读不到，旧设备 A 也失权。
		// 缺陷 35：鉴权只认站点 + 浏览器摘要，版本不再参与判定，因此 A 携带任何版本都被拒。
		loserDigest := "digest-B"
		if winnerDigest == "digest-B" {
			loserDigest = "digest-C"
		}
		for _, denied := range []gptcontract.Actor{
			{TenantID: task.TenantID, BrowserDigest: "digest-A"},
			{TenantID: task.TenantID, BrowserDigest: "digest-A"},
			{TenantID: task.TenantID, BrowserDigest: loserDigest},
		} {
			_, err := accessSvc.ReadOrder(*task.ParentOrderID, denied)
			require.ErrorIs(t, err, gptapplication.ErrAccessDenied, "stale/non-winner cookie must be denied: %+v", denied)
		}
		// 唯一赢家可读取：请求侧不携带任何版本，身份只由站点 + 摘要决定（缺陷 35）。
		_, err = accessSvc.ReadOrder(*task.ParentOrderID, gptcontract.Actor{
			TenantID:      task.TenantID,
			BrowserDigest: winnerDigest,
		})
		require.NoError(t, err, "winner must read with digest only")
	})

	// 故障注入 ①：上游已收包但 UUID 丢失 → 任务转人工复核，零交付、零退款、卡仍预留。
	t.Run("fault_uuid_lost_manual_review", func(t *testing.T) {
		t.Parallel()
		db, _ := flowTestDB(t)
		// 上游受理但未回传 UUID：accepted.UpstreamUUID 为空。
		merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "", CardKey: "PLUS-cdk-u", OrderType: "card_key"}}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 41, SKUID: 101, CardKey: "PLUS-cdk-u"}}
		reader := &flowReader{}
		task := seedFlowOrder(t, db, 1005, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		svc := flowSubmissionService(db, merchant, gate, cards, reader)

		err := svc.Submit(context.Background(), task.ID, 0)
		require.ErrorIs(t, err, gptapplication.ErrSubmitInvalid)

		reloaded := flowLoadTask(t, db, task.ID)
		require.Equal(t, gptdomain.StatusManualReview, reloaded.Status, "lost UUID must freeze task to manual_review")
		require.Nil(t, reloaded.UpstreamUUID)
		// 零交付、零退款请求；上游仅试建单一次，不重复消耗。
		require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID))
		require.Equal(t, 1, merchant.createCount())
		for _, r := range flowListReceipts(t, db, *task.ParentOrderID) {
			require.Nil(t, r.RefundRequestNo)
		}
		held := flowReservedCards(t, db, task.ChildOrderID)
		require.Len(t, held, 1)
		require.Equal(t, cardsecretdomain.StatusReserved, held[0].Status)
	})

	// 故障注入 ②：旧代次（旧队列消息）重放 → 拒绝覆盖当前事实，不重建单、不重复交付。
	t.Run("replay_stale_attempt_no_redelivery", func(t *testing.T) {
		t.Parallel()
		db, _ := flowTestDB(t)
		merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-F6", CardKey: "PLUS-cdk-6", OrderType: "card_key", PlanType: "plus"}}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 51, SKUID: 101, CardKey: "PLUS-cdk-6"}}
		reader := &flowReader{}
		task := seedFlowOrder(t, db, 1006, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		svc := flowSubmissionService(db, merchant, gate, cards, reader)

		require.NoError(t, svc.Submit(context.Background(), task.ID, 0))
		firstOutbound := merchant.createCount()
		firstDeliveries := flowDeliveryCount(db, task.ChildOrderID)

		// 旧代次消息（attempt=7）重放：当前代次为 0，必须按陈旧代次拒绝。
		err := svc.Submit(context.Background(), task.ID, 7)
		require.ErrorIs(t, err, gptapplication.ErrStaleAttempt)

		reloaded := flowLoadTask(t, db, task.ID)
		require.Equal(t, gptdomain.StatusProcessing, reloaded.Status)
		require.Equal(t, "UP-F6", *reloaded.UpstreamUUID)
		// 不重建单、不重复交付。
		require.Equal(t, firstOutbound, merchant.createCount(), "stale replay must not create a second outbound order")
		require.Equal(t, firstDeliveries, flowDeliveryCount(db, task.ChildOrderID), "stale replay must not deliver a second card")
		held := flowReservedCards(t, db, task.ChildOrderID)
		require.Len(t, held, 1)
		require.Equal(t, cardsecretdomain.StatusReserved, held[0].Status)
	})

	// 故障注入 ③a：收款提交前（无归属实收）提交必须被拒，零外呼、零交付、零退款。
	t.Run("fault_before_payment_rejected", func(t *testing.T) {
		t.Parallel()
		db, _ := flowTestDB(t)
		merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-F7", CardKey: "PLUS-cdk-7", OrderType: "card_key", PlanType: "plus"}}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 61, SKUID: 101, CardKey: "PLUS-cdk-7"}}
		reader := &flowReader{}
		// 未付款任务、无归属实收。
		task := seedFlowOrder(t, db, 1007, constants.OrderStatusPendingPayment, gptdomain.StatusPendingPayment, false, false)
		svc := flowSubmissionService(db, merchant, gate, cards, reader)

		err := svc.Submit(context.Background(), task.ID, 0)
		require.Error(t, err)

		reloaded := flowLoadTask(t, db, task.ID)
		require.NotEqual(t, gptdomain.StatusProcessing, reloaded.Status)
		require.Equal(t, 0, merchant.createCount(), "no outbound before payment attributed")
		require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID))
	})

	// 故障注入 ③b：外呼已发出但回包 / 结果不确定（上游错误）→ 转人工，不重放建单。
	t.Run("fault_outbound_reply_lost_manual_review", func(t *testing.T) {
		t.Parallel()
		db, _ := flowTestDB(t)
		merchant := &flowMerchant{
			accepted: gptcontract.Accepted{UpstreamUUID: "UP-F8", CardKey: "PLUS-cdk-8", OrderType: "card_key", PlanType: "plus"},
			err:      errors.New("upstream gateway timeout: result uncertain"),
		}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 71, SKUID: 101, CardKey: "PLUS-cdk-8"}}
		reader := &flowReader{}
		task := seedFlowOrder(t, db, 1008, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		svc := flowSubmissionService(db, merchant, gate, cards, reader)

		err := svc.Submit(context.Background(), task.ID, 0)
		require.Error(t, err)

		reloaded := flowLoadTask(t, db, task.ID)
		require.Equal(t, gptdomain.StatusManualReview, reloaded.Status, "uncertain outbound result must freeze to manual_review")
		require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID))
		require.Equal(t, 1, merchant.createCount(), "outbound fired once; no replay after uncertain result")
		held := flowReservedCards(t, db, task.ChildOrderID)
		require.Len(t, held, 1)
		require.Equal(t, cardsecretdomain.StatusReserved, held[0].Status)
	})

	// 协调器 / 心跳闸门：Redis 断连、心跳过期、心跳从未写入、队列禁用与限流不可用均拒绝
	// 新收款；已付 / 在途任务不受停卖影响仍可推进；心跳恢复后重新放行。
	t.Run("sale_gate_coordinator_disconnect_recovery", func(t *testing.T) {
		t.Parallel()
		db, _ := flowTestDB(t)
		coord := &flowCoordinator{queueEnabled: true, submissionOn: true}
		reconcile := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			SaleSwitch:     saleSwitchOpen{},
			Store:          gptgormstore.New(db, flowRechargeSecret),
			Coordinator:    coord,
			Alerts:         &flowAlerts{},
			AuthCapability: readyAuthContract{},
		})
		ctx := context.Background()

		// 就绪：队列启用 + 限流可达 + 心跳新鲜。
		require.NoError(t, coord.MarkAlive(ctx))
		require.NoError(t, reconcile.ReadyForSale(ctx), "fresh heartbeat must allow sale")

		// Redis 断连：心跳读取失败 → 拒绝新收款。
		coord.aliveErr = errors.New("redis unavailable")
		require.ErrorIs(t, reconcile.ReadyForSale(ctx), gptapplication.ErrSaleNotReady)

		// 停卖只拦截新收款入口；已付 / 在途任务不经过开售闸门，断连期间仍可推进既有任务。
		inFlightTask := seedFlowOrder(t, db, 1009, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-F9", CardKey: "PLUS-cdk-9", OrderType: "card_key", PlanType: "plus"}}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 81, SKUID: 101, CardKey: "PLUS-cdk-9"}}
		submitSvc := flowSubmissionService(db, merchant, gate, cards, &flowReader{})
		require.NoError(t, submitSvc.Submit(ctx, inFlightTask.ID, 0), "in-flight task must advance despite sale gate closed")
		require.Equal(t, 1, merchant.createCount())
		coord.aliveErr = nil

		// 心跳过期（stale）→ 拒绝新收款。
		coord.aliveAt = time.Now().UTC().Add(-10 * time.Minute)
		require.ErrorIs(t, reconcile.ReadyForSale(ctx), gptapplication.ErrSaleStale)

		// 心跳从未写入（零值）→ 拒绝新收款。
		coord.aliveAt = time.Time{}
		require.ErrorIs(t, reconcile.ReadyForSale(ctx), gptapplication.ErrSaleNotReady)

		// 队列禁用 → 拒绝新收款。
		coord.queueEnabled = false
		require.ErrorIs(t, reconcile.ReadyForSale(ctx), gptapplication.ErrSaleDisabled)

		// 总开关关闭（SaleDisabled）：即使心跳新鲜、队列启用也拒绝新收款（缺陷 14）。
		coord.queueEnabled = true
		saleOff := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			SaleSwitch:     saleSwitchOpen{},
			Store:          gptgormstore.New(db, flowRechargeSecret),
			Coordinator:    coord,
			Alerts:         &flowAlerts{},
			AuthCapability: readyAuthContract{},
			SaleDisabled:   true,
		})
		require.NoError(t, coord.MarkAlive(ctx))
		require.ErrorIs(t, saleOff.ReadyForSale(ctx), gptapplication.ErrSaleDisabled,
			"master switch off must close new sales even with fresh heartbeat")

		// 恢复：队列启用 + 重新写心跳 → 重新放行。
		coord.queueEnabled = true
		require.NoError(t, coord.MarkAlive(ctx))
		require.NoError(t, reconcile.ReadyForSale(ctx), "recovered heartbeat must reopen sale gate")
	})
}

// TestReleaseGateLogOmitsCredentials 用虚构密码验证发布检查日志不含任何连接凭据：
// 日志只说明夹具是否就绪（缺陷 30）。DSN / Redis 地址都可能内嵌密码，一旦进
// -v 或失败日志就等同于把生产凭据写进 CI。
func TestReleaseGateLogOmitsCredentials(t *testing.T) {
	const password = "s3cr3t-pg-pass-9f2c"
	pg := "postgres://tester:" + password + "@db.example.com:5432/dujiao?sslmode=disable&password=" + password
	redis := "redis://:" + password + "@redis.example.com:6379/0"

	logged := releaseFixtureSummary(pg, redis)
	require.NotContains(t, logged, password)
	require.NotContains(t, logged, "db.example.com")
	require.NotContains(t, logged, "redis.example.com")
	require.Contains(t, logged, "postgres: ready")
	require.Contains(t, logged, "redis: ready")
	require.Equal(t, "fixtures ready (postgres: missing, redis: missing)", releaseFixtureSummary("", "   "))
}

// TestReleaseGateLogSiteNeverPrintsRawFixtures 守住调用点本身：发布闸门的 Logf 只能
// 打印就绪摘要，不能把 pgDSN / redisAddr 直接拼进格式串（缺陷 30 的原始写法）。
func TestReleaseGateLogSiteNeverPrintsRawFixtures(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "locate test source")
	source, err := os.ReadFile(thisFile)
	require.NoError(t, err)
	text := string(source)

	require.Contains(t, text, `t.Logf("release gate: %s", releaseFixtureSummary(pgDSN, redisAddr))`,
		"release gate must log the readiness summary only")
	// 断言字符串分片拼接，避免本守卫自身成为被搜索的字面量。
	forbidden := `"release gate: ` + `postgres=%s redis=%s"`
	require.NotContains(t, text, forbidden,
		"release gate must not format raw fixture values into the log")
}

// TestReleaseGateFailsWithoutFixtures 钉住发布闸门的 FAIL 语义：开启发布检查后缺任一
// 夹具必须报错（上游会 t.Fatalf），不得退化成 skip / 放行；未开启时不拦普通测试。
func TestReleaseGateFailsWithoutFixtures(t *testing.T) {
	require.NoError(t, releaseGateError("postgres://tester:pw@db.example.com/db", "redis.example.com:6379", "1"))
	require.Error(t, releaseGateError("", "redis.example.com:6379", "1"), "missing pg dsn must fail the gate")
	require.Error(t, releaseGateError("postgres://tester:pw@db.example.com/db", "", "1"), "missing redis must fail the gate")
	require.Error(t, releaseGateError("", "", "1"), "missing both fixtures must fail the gate")
	require.NoError(t, releaseGateError("", "", ""), "gate off must not block ordinary test runs")
	require.NoError(t, releaseGateError("", "", "0"), "gate off must not block ordinary test runs")
	err := releaseGateError("", "", "1")
	require.NotContains(t, err.Error(), "pw", "gate error must not echo credentials")
}

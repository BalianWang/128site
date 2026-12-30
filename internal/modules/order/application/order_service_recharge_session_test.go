package application

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	promotioncontract "github.com/dujiao-next/internal/modules/promotion/contract"
	promotiondomain "github.com/dujiao-next/internal/modules/promotion/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/dujiao-next/internal/constants"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const wbSessionSecret = "test-guest-credential-secret-with-32-bytes"

type wbRechargeFixture struct {
	db      *gorm.DB
	svc     *OrderService
	queue   *fakeOrderTimeoutQueue
	product productdomain.Product
	skus    map[string]productdomain.ProductSKU
}

func setupWBRechargeFixture(t *testing.T, name string) wbRechargeFixture {
	return setupWBRechargeFixtureWithRechargeStore(t, name, nil)
}

// setupWBRechargeFixtureWithRechargeStore 可替换事务内充值仓储工厂，用于走 CAS 竞争等
// 纯真实仓储难以触发的分支。factory 为 nil 时回落默认 gpt 仓储。
func setupWBRechargeFixtureWithRechargeStore(t *testing.T, name string, rechargeFactory func(*gorm.DB) gptcontract.Store) wbRechargeFixture {
	t.Helper()
	dsn := fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", name, time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&productdomain.Product{},
		&productdomain.ProductSKU{},
		&cardsecretdomain.Batch{},
		&cardsecretdomain.Secret{},
		&fulfillmentdomain.Fulfillment{},
		&gptdomain.Task{},
		&gptdomain.Receipt{},
		&gptdomain.Event{},
		&gptdomain.Session{},
		&paymentdomain.Payment{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}

	product := productdomain.Product{
		CategoryID:      1,
		Slug:            "gpt-recharge-plan",
		TitleJSON:       jsonmap.JSON{"zh-CN": "充值套餐"},
		PriceAmount:     money.FromDecimal(decimal.NewFromInt(100)),
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create recharge product failed: %v", err)
	}

	skus := map[string]productdomain.ProductSKU{}
	for _, code := range []string{"PLUS", "PRO20"} {
		sku := productdomain.ProductSKU{
			ProductID:        product.ID,
			SKUCode:          code,
			PriceAmount:      money.FromDecimal(decimal.NewFromInt(100)),
			CostPriceAmount:  money.FromDecimal(decimal.NewFromInt(50)),
			IsActive:         true,
			ManualStockTotal: constants.ManualStockUnlimited,
			CreatedAt:        time.Now(),
			UpdatedAt:        time.Now(),
		}
		if err := db.Create(&sku).Error; err != nil {
			t.Fatalf("create sk %s failed: %v", code, err)
		}
		skus[code] = sku
	}

	queue := &fakeOrderTimeoutQueue{}
	orderStore := ordergormstore.New(db, wbSessionSecret)
	if rechargeFactory != nil {
		orderStore = orderStore.WithRechargeTxStore(rechargeFactory)
	}
	svc := NewOrderService(OrderServiceOptions{
		OrderStore:        orderStore,
		ProductStore:      productgormstore.NewProductStore(db),
		ProductSKUStore:   productgormstore.NewSKUStore(db),
		PromotionRepo:     noopPromotionRepo{},
		Queue:             queue,
		ExpireMinutes:     15,
		RechargeProductID: product.ID,
	})
	svc.SetRechargeCollectability(allowRechargeCollectability{})
	return wbRechargeFixture{db: db, svc: svc, queue: queue, product: product, skus: skus}
}

func (f wbRechargeFixture) addCard(t *testing.T, skuCode, fingerprint string) {
	t.Helper()
	sku := f.skus[skuCode]
	keyVersion := "v1"
	card := cardsecretdomain.Secret{
		ProductID:   f.product.ID,
		SKUID:       sku.ID,
		Secret:      "sealed-ciphertext-" + fingerprint,
		Status:      cardsecretdomain.StatusAvailable,
		Purpose:     cardsecretdomain.PurposeRecharge,
		Fingerprint: &fingerprint,
		KeyVersion:  &keyVersion,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	if err := f.db.Create(&card).Error; err != nil {
		t.Fatalf("create internal card failed: %v", err)
	}
}

// seedSession 在夹具表预置一条归属当前站点、attached 的会话；expiresAt 覆盖可用于过期用例。
func (f wbRechargeFixture) seedSession(t *testing.T, ref, browserDigest string, expiresAt time.Time) gptdomain.Session {
	t.Helper()
	return f.seedSessionCustom(t, ref, browserDigest, "main.example.test", gptdomain.SessionAttached, expiresAt)
}

// seedSessionCustom 预置一条可指定站点归属与状态的会话，用于覆盖五条件中其余分支。
func (f wbRechargeFixture) seedSessionCustom(t *testing.T, ref, browserDigest, tenantID string, state gptdomain.SessionState, expiresAt time.Time) gptdomain.Session {
	t.Helper()
	store := gptgormstore.New(f.db, wbSessionSecret)
	refDigest, err := store.SessionRefDigest(ref)
	if err != nil {
		t.Fatalf("session ref digest failed: %v", err)
	}
	session := gptdomain.Session{
		TenantID:          tenantID,
		RefDigest:         refDigest,
		BrowserDigest:     browserDigest,
		PayloadCiphertext: "seed-ciphertext",
		EmailIndex:        "seed-index",
		State:             state,
		ExpiresAt:         expiresAt,
		CreatedAt:         time.Now(),
		UpdatedAt:         time.Now(),
	}
	if err := f.db.Create(&session).Error; err != nil {
		t.Fatalf("seed session failed: %v", err)
	}
	return session
}

func (f wbRechargeFixture) checkout(skuCode, requestKey, contact, browserDigest, sessionRef string) gptcontract.CheckoutInput {
	return gptcontract.CheckoutInput{
		SiteID:        "main.example.test",
		SKU:           skuCode,
		Contact:       contact,
		BrowserDigest: browserDigest,
		RequestKey:    requestKey,
		SessionRef:    sessionRef,
	}
}

func (f wbRechargeFixture) countOrders(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.db.Model(&orderdomain.Order{}).Count(&n).Error; err != nil {
		t.Fatalf("count orders failed: %v", err)
	}
	return n
}

func (f wbRechargeFixture) reservedCards(t *testing.T) []cardsecretdomain.Secret {
	t.Helper()
	var cards []cardsecretdomain.Secret
	if err := f.db.Where("status = ?", cardsecretdomain.StatusReserved).Find(&cards).Error; err != nil {
		t.Fatalf("list reserved cards failed: %v", err)
	}
	return cards
}

func (f wbRechargeFixture) sessionByRef(t *testing.T, ref string) *gptdomain.Session {
	t.Helper()
	store := gptgormstore.New(f.db, wbSessionSecret)
	digest, err := store.SessionRefDigest(ref)
	if err != nil {
		t.Fatalf("session ref digest failed: %v", err)
	}
	var session gptdomain.Session
	if err := f.db.Where("ref_digest = ?", digest).First(&session).Error; err != nil {
		t.Fatalf("load session failed: %v", err)
	}
	return &session
}

// TestCreateRechargeOrderBindsSessionOnce 首单成功后，会话在同一事务内绑定到父单（买家可见
// 订单），订单与占卡各一；库里只出现摘要，明文 ref 不落库。
func TestCreateRechargeOrderBindsSessionOnce(t *testing.T) {
	f := setupWBRechargeFixture(t, "bind-once")
	f.addCard(t, "PLUS", "fp-wb-once")
	const sessionRef = "t-ref-once"
	f.seedSession(t, sessionRef, "browser-wb-1", time.Now().Add(gptdomain.SessionTTL))

	order, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-once", "buyer@example.com", "browser-wb-1", sessionRef))
	if err != nil {
		t.Fatalf("first checkout failed: %v", err)
	}
	if len(order.Children) != 1 {
		t.Fatalf("expected one child, got %d", len(order.Children))
	}

	if n := f.countOrders(t); n != 2 {
		t.Fatalf("expected parent+child, orders=%d", n)
	}
	if cards := f.reservedCards(t); len(cards) != 1 {
		t.Fatalf("expected one reserved card, got %d", len(cards))
	}

	session := f.sessionByRef(t, sessionRef)
	if session.OrderID == nil || *session.OrderID != order.ID {
		t.Fatalf("session OrderID = %v, want parent %d", session.OrderID, order.ID)
	}
	if session.State != gptdomain.SessionAttached {
		t.Fatalf("session state = %s, want attached", session.State)
	}
	// 明文 ref 不得落库：持久化的只有带密钥摘要。
	if session.RefDigest == sessionRef || session.RefDigest == "" {
		t.Fatalf("session must persist digest, got refDigest=%q", session.RefDigest)
	}
}

// TestCreateRechargeOrderRejectsReusedSession 同一 session_ref 第二单必须被拒，
// 不产生新订单、不新占卡；首单绑定保持不变。
func TestCreateRechargeOrderRejectsReusedSession(t *testing.T) {
	f := setupWBRechargeFixture(t, "reuse")
	f.addCard(t, "PLUS", "fp-wb-reuse-1")
	f.addCard(t, "PRO20", "fp-wb-reuse-2")
	const sessionRef = "t-ref-reuse"
	f.seedSession(t, sessionRef, "browser-wb-1", time.Now().Add(gptdomain.SessionTTL))

	first, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-reuse-1", "buyer@example.com", "browser-wb-1", sessionRef))
	if err != nil {
		t.Fatalf("first checkout failed: %v", err)
	}
	firstParent := first.ID

	if _, err := f.svc.CreateRechargeOrder(f.checkout("PRO20", "req-wb-reuse-2", "buyer@example.com", "browser-wb-1", sessionRef)); !errors.Is(err, ErrRechargeSessionUnusable) {
		t.Fatalf("reused session must be ErrRechargeSessionUnusable, got %v", err)
	}
	if n := f.countOrders(t); n != 2 {
		t.Fatalf("rejected reuse must not create a second pair, orders=%d", n)
	}
	if cards := f.reservedCards(t); len(cards) != 1 {
		t.Fatalf("rejected reuse must not reserve another card, got %d", len(cards))
	}
	session := f.sessionByRef(t, sessionRef)
	if session.OrderID == nil || *session.OrderID != firstParent {
		t.Fatalf("session binding must stay on first parent %d, got %v", firstParent, session.OrderID)
	}
}

// TestCreateRechargeOrderRejectsExpiredSession 已到期会话落到同一不可用哨兵，不留订单与占卡。
func TestCreateRechargeOrderRejectsExpiredSession(t *testing.T) {
	f := setupWBRechargeFixture(t, "expired")
	f.addCard(t, "PLUS", "fp-wb-expired")
	const sessionRef = "t-ref-expired"
	f.seedSession(t, sessionRef, "browser-wb-1", time.Now().Add(-time.Second))

	if _, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-expired", "buyer@example.com", "browser-wb-1", sessionRef)); !errors.Is(err, ErrRechargeSessionUnusable) {
		t.Fatalf("expired session must be ErrRechargeSessionUnusable, got %v", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("rejected expired session must leave no orders, orders=%d", n)
	}
	if cards := f.reservedCards(t); len(cards) != 0 {
		t.Fatalf("rejected expired session must leave no reserved cards, got %d", len(cards))
	}
}

// TestCreateRechargeOrderRejectsForeignBrowser 浏览器凭证不一致落到同一不可用哨兵。
func TestCreateRechargeOrderRejectsForeignBrowser(t *testing.T) {
	f := setupWBRechargeFixture(t, "foreign")
	f.addCard(t, "PLUS", "fp-wb-foreign")
	const sessionRef = "t-ref-foreign"
	f.seedSession(t, sessionRef, "browser-wb-1", time.Now().Add(gptdomain.SessionTTL))

	if _, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-foreign", "buyer@example.com", "browser-wb-other", sessionRef)); !errors.Is(err, ErrRechargeSessionUnusable) {
		t.Fatalf("foreign browser session must be ErrRechargeSessionUnusable, got %v", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("rejected foreign browser must leave no orders, orders=%d", n)
	}
	if cards := f.reservedCards(t); len(cards) != 0 {
		t.Fatalf("rejected foreign browser must leave no reserved cards, got %d", len(cards))
	}
}

// TestCreateRechargeOrderRejectsForeignTenant 站点归属不一致落到同一不可用哨兵。
func TestCreateRechargeOrderRejectsForeignTenant(t *testing.T) {
	f := setupWBRechargeFixture(t, "foreign-tenant")
	f.addCard(t, "PLUS", "fp-wb-tenant")
	const sessionRef = "t-ref-tenant"
	f.seedSessionCustom(t, sessionRef, "browser-wb-1", "other.example.test", gptdomain.SessionAttached, time.Now().Add(gptdomain.SessionTTL))

	if _, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-tenant", "buyer@example.com", "browser-wb-1", sessionRef)); !errors.Is(err, ErrRechargeSessionUnusable) {
		t.Fatalf("foreign tenant session must be ErrRechargeSessionUnusable, got %v", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("rejected foreign tenant must leave no orders, orders=%d", n)
	}
}

// TestCreateRechargeOrderRejectsConsumedSession 已消费会话落到同一不可用哨兵。
func TestCreateRechargeOrderRejectsConsumedSession(t *testing.T) {
	f := setupWBRechargeFixture(t, "consumed")
	f.addCard(t, "PLUS", "fp-wb-consumed")
	const sessionRef = "t-ref-consumed"
	f.seedSessionCustom(t, sessionRef, "browser-wb-1", "main.example.test", gptdomain.SessionConsumed, time.Now().Add(gptdomain.SessionTTL))

	if _, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-consumed", "buyer@example.com", "browser-wb-1", sessionRef)); !errors.Is(err, ErrRechargeSessionUnusable) {
		t.Fatalf("consumed session must be ErrRechargeSessionUnusable, got %v", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("rejected consumed session must leave no orders, orders=%d", n)
	}
}

// TestCreateRechargeOrderRejectsUnknownSession 不存在的会话与不可用会话对外同一哨兵。
func TestCreateRechargeOrderRejectsUnknownSession(t *testing.T) {
	f := setupWBRechargeFixture(t, "unknown")
	f.addCard(t, "PLUS", "fp-wb-unknown")

	if _, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-unknown", "buyer@example.com", "browser-wb-1", "t-ref-absent")); !errors.Is(err, ErrRechargeSessionUnusable) {
		t.Fatalf("unknown session must be ErrRechargeSessionUnusable, got %v", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("rejected unknown session must leave no orders, orders=%d", n)
	}
}

// TestCreateRechargeOrderRejectsMissingSession 未携带会话引用的新单返回 Required 哨兵。
func TestCreateRechargeOrderRejectsMissingSession(t *testing.T) {
	f := setupWBRechargeFixture(t, "missing")
	f.addCard(t, "PLUS", "fp-wb-missing")

	in := f.checkout("PLUS", "req-wb-missing", "buyer@example.com", "browser-wb-1", "")
	if _, err := f.svc.CreateRechargeOrder(in); !errors.Is(err, ErrRechargeSessionRequired) {
		t.Fatalf("missing session ref must be ErrRechargeSessionRequired, got %v", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("missing session must leave no orders, orders=%d", n)
	}
}

// TestCreateRechargeOrderBindConflictReturnsUnusable 绑定 CAS 未命中（并发竞争 / 被他单抢先
// 绑定）必须映射到对外不可用哨兵，事务整体回滚：不留订单、不留占卡。
func TestCreateRechargeOrderBindConflictReturnsUnusable(t *testing.T) {
	factory := func(tx *gorm.DB) gptcontract.Store {
		return &conflictBindRechargeStore{Store: gptgormstore.New(tx, wbSessionSecret)}
	}
	f := setupWBRechargeFixtureWithRechargeStore(t, "bind-conflict", factory)
	f.addCard(t, "PLUS", "fp-wb-conflict")
	const sessionRef = "t-ref-conflict"
	f.seedSession(t, sessionRef, "browser-wb-1", time.Now().Add(gptdomain.SessionTTL))

	if _, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-conflict", "buyer@example.com", "browser-wb-1", sessionRef)); !errors.Is(err, ErrRechargeSessionUnusable) {
		t.Fatalf("bind CAS conflict must be ErrRechargeSessionUnusable, got %v", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("rolled-back conflict must leave no orders, orders=%d", n)
	}
	if cards := f.reservedCards(t); len(cards) != 0 {
		t.Fatalf("rolled-back conflict must leave no reserved cards, got %d", len(cards))
	}
}

// TestReplayHitIgnoresMissingSessionRef 回放命中（同 request_key）时即使 body 不带
// session_ref 也按原语义返回原单，不校验会话、不产生新订单或新占卡。
func TestReplayHitIgnoresMissingSessionRef(t *testing.T) {
	f := setupWBRechargeFixture(t, "replay-no-ref")
	f.addCard(t, "PLUS", "fp-wb-replay")
	const sessionRef = "t-ref-replay"
	f.seedSession(t, sessionRef, "browser-wb-1", time.Now().Add(gptdomain.SessionTTL))

	first, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-replay", "buyer@example.com", "browser-wb-1", sessionRef))
	if err != nil {
		t.Fatalf("first checkout failed: %v", err)
	}

	replay, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-replay", "buyer@example.com", "browser-wb-1", ""))
	if err != nil {
		t.Fatalf("replay hit without ref must return original order, got %v", err)
	}
	if replay.ID != first.ID {
		t.Fatalf("replay must return original order %d, got %d", first.ID, replay.ID)
	}
	if n := f.countOrders(t); n != 2 {
		t.Fatalf("replay must not create new orders, orders=%d", n)
	}
	if cards := f.reservedCards(t); len(cards) != 1 {
		t.Fatalf("replay must not reserve another card, got %d", len(cards))
	}
}

// TestCancelOrderErasesBoundSession 买家主动取消充值单后，绑定会话立即擦除，原因
// buyer_destroyed；关单结果不受擦除影响（密文清理是尽力而为的善后）。
func TestCancelOrderErasesBoundSession(t *testing.T) {
	f := setupWBRechargeFixture(t, "buyer-cancel-erase")
	f.addCard(t, "PLUS", "fp-wb-cancel-erase")
	const sessionRef = "t-ref-cancel-erase"
	f.seedSession(t, sessionRef, "browser-wb-1", time.Now().Add(gptdomain.SessionTTL))
	f.svc.SetRechargeSessionEraser(gptgormstore.New(f.db, wbSessionSecret))

	order, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-cancel-erase", "buyer@example.com", "browser-wb-1", sessionRef))
	if err != nil {
		t.Fatalf("checkout failed: %v", err)
	}

	canceled, err := f.svc.CancelOrder(order.ID, order.UserID)
	if err != nil {
		t.Fatalf("cancel order failed: %v", err)
	}
	if canceled.Status != constants.OrderStatusCanceled {
		t.Fatalf("order status=%s, want canceled", canceled.Status)
	}

	session := f.sessionByRef(t, sessionRef)
	if session.State != gptdomain.SessionErased {
		t.Fatalf("session state=%s, want erased", session.State)
	}
	if session.EraseReason != gptdomain.EraseReasonBuyerDestroyed {
		t.Fatalf("erase_reason=%s, want %s", session.EraseReason, gptdomain.EraseReasonBuyerDestroyed)
	}
	if session.PayloadCiphertext != "" {
		t.Fatalf("session ciphertext must be cleared after erase")
	}
	if session.ErasedAt == nil {
		t.Fatalf("session erased_at must be recorded")
	}
}

// TestCancelOrderEraseFailureDoesNotBlock 擦除失败只告警，不得阻断买家取消：关单照常成功。
func TestCancelOrderEraseFailureDoesNotBlock(t *testing.T) {
	f := setupWBRechargeFixture(t, "cancel-erase-fail")
	f.addCard(t, "PLUS", "fp-wb-cancel-fail")
	const sessionRef = "t-ref-cancel-fail"
	f.seedSession(t, sessionRef, "browser-wb-1", time.Now().Add(gptdomain.SessionTTL))
	f.svc.SetRechargeSessionEraser(failingSessionEraser{})

	order, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-wb-cancel-fail", "buyer@example.com", "browser-wb-1", sessionRef))
	if err != nil {
		t.Fatalf("checkout failed: %v", err)
	}

	canceled, err := f.svc.CancelOrder(order.ID, order.UserID)
	if err != nil {
		t.Fatalf("cancel must not be blocked by erase failure, got %v", err)
	}
	if canceled.Status != constants.OrderStatusCanceled {
		t.Fatalf("order status=%s, want canceled", canceled.Status)
	}
}

// failingSessionEraser 擦除读取即失败的替身，用于验证善后擦除不阻断关单结果。
type failingSessionEraser struct{}

func (failingSessionEraser) GetSessionByOrderID(uint) (*gptdomain.Session, error) {
	return nil, errors.New("session store unavailable")
}

func (failingSessionEraser) EraseSessionByOrderID(uint, string, time.Time) (bool, error) {
	return false, nil
}

// conflictBindRechargeStore 包装真实 gpt 仓储，仅把绑定方法替换为 CAS 竞争失败，
// 用于走通绑定冲突分支（纯真实仓储单线程下无法制造并发抢先绑定）。
type conflictBindRechargeStore struct {
	gptcontract.Store
}

func (s *conflictBindRechargeStore) BindSessionToOrder(_, _ uint, _ time.Time) (bool, error) {
	return false, gptcontract.ErrSessionOrderConflict
}

// noopPromotionRepo 不下发任何活动规则，避免充值下单测试依赖活动库。
type noopPromotionRepo struct{}

func (noopPromotionRepo) GetByID(id uint) (*promotiondomain.Promotion, error) { return nil, nil }
func (noopPromotionRepo) GetActiveByProduct(productID uint, now time.Time) (*promotiondomain.Promotion, error) {
	return nil, nil
}
func (noopPromotionRepo) GetAllActiveByProduct(productID uint, now time.Time) ([]promotiondomain.Promotion, error) {
	return nil, nil
}
func (noopPromotionRepo) Create(p *promotiondomain.Promotion) error { return nil }
func (noopPromotionRepo) Update(p *promotiondomain.Promotion) error { return nil }
func (noopPromotionRepo) Delete(id uint) error                      { return nil }
func (noopPromotionRepo) List(filter promotioncontract.ListFilter) ([]promotiondomain.Promotion, int64, error) {
	return nil, 0, nil
}

// allowRechargeCollectability 收款资格替身：默认放行且不限金额。
type allowRechargeCollectability struct{}

func (allowRechargeCollectability) RechargeAmountLimits() (decimal.Decimal, decimal.Decimal, error) {
	return decimal.Zero, decimal.Zero, nil
}

// fakeOrderTimeoutQueue 下单异步任务端口替身。
type fakeOrderTimeoutQueue struct {
	enqueued     int
	statusEmails []string
	failErr      error
}

func (q *fakeOrderTimeoutQueue) Enabled() bool { return true }

func (q *fakeOrderTimeoutQueue) EnqueueTimeoutCancel(_ uint, _ time.Duration) error {
	if q.failErr != nil {
		return q.failErr
	}
	q.enqueued++
	return nil
}

func (q *fakeOrderTimeoutQueue) EnqueueStatusEmail(_ uint, status string) error {
	q.statusEmails = append(q.statusEmails, status)
	return nil
}

func TestRechargeTestCandidateDefensiveBranches(t *testing.T) {
	svc := &OrderService{}
	if candidate, err := svc.isRechargeTestCandidate(gptapplication.CheckoutRequest{SKUID: "not-a-number"}); err != nil || candidate {
		t.Fatalf("invalid numeric SKU ID must fall through to transaction validation, candidate=%v err=%v", candidate, err)
	}
	if candidate, err := svc.isRechargeTestCandidate(gptapplication.CheckoutRequest{SKUID: "123"}); err != nil || candidate {
		t.Fatalf("missing product repository must not classify a numeric ID as test SKU, candidate=%v err=%v", candidate, err)
	}

	// 基础设施错误必须向上传播（fail-closed），不能被当成“非测试候选”。
	svc.productSKURepo = failingRechargeSKURepo{err: errors.New("catalog unavailable")}
	if candidate, err := svc.isRechargeTestCandidate(gptapplication.CheckoutRequest{SKUID: "123"}); err == nil || candidate {
		t.Fatalf("catalog lookup failure must fail closed, candidate=%v err=%v", candidate, err)
	}

	// 明确未找到（仓储归一化为 nil,nil）按非候选处理，交由事务内 SKU 校验。
	svc.productSKURepo = failingRechargeSKURepo{sku: nil, err: nil}
	if candidate, err := svc.isRechargeTestCandidate(gptapplication.CheckoutRequest{SKUID: "123"}); err != nil || candidate {
		t.Fatalf("not-found SKU must be a non-candidate without error, candidate=%v err=%v", candidate, err)
	}

	// 数值 ID 命中内部测试编码时识别为测试候选。
	svc.productSKURepo = failingRechargeSKURepo{sku: &productdomain.ProductSKU{SKUCode: gptcontract.TestSKUCode}}
	if candidate, err := svc.isRechargeTestCandidate(gptapplication.CheckoutRequest{SKUID: "123"}); err != nil || !candidate {
		t.Fatalf("numeric id resolving to MOCK001 must be a candidate, candidate=%v err=%v", candidate, err)
	}

	svc.productSKURepo = nil
	svc.rechargeTestChannel = alternateCandidateChannel{}
	if candidate, err := svc.isRechargeTestCandidate(gptapplication.CheckoutRequest{SKU: "custom-test-code"}); err != nil || !candidate {
		t.Fatalf("channel metadata must be able to recognize an alternate test SKU encoding, candidate=%v err=%v", candidate, err)
	}

	var nilService *OrderService
	nilService.SetRechargeTestChannel(nil)
	nilService.SetRechargeTaskLookup(nil)

	svc.rechargeTestChannel = nil
	if err := svc.authorizeNewTestOrder(gptcontract.AccountIdentity{AccountID: "acct"}); !errors.Is(err, ErrRechargeSKUUnsupported) {
		t.Fatalf("nil channel authorization err=%v, want ErrRechargeSKUUnsupported", err)
	}
	reasonCases := []struct {
		err      error
		fallback string
		want     string
	}{
		{nil, "fallback_reason", "fallback_reason"},
		{errors.New("unclassified"), "fallback_reason", "fallback_reason"},
		{errors.New("unclassified"), "", "test_order_rejected"},
		{rechargeReasonError{reason: " controlled_reason "}, "fallback", "controlled_reason"},
		{gptcontract.ErrTestChannelUnavailable, "fallback", "channel_unavailable"},
		{gptcontract.ErrTestAccountNotAllowed, "fallback", "account_not_allowed"},
		{gptcontract.ErrTestDailyLimitExceeded, "fallback", "daily_limit_exceeded"},
		{gptcontract.ErrTestOrderCountUnavailable, "fallback", "order_count_unavailable"},
		{gptcontract.ErrTestAccountVerifyFailed, "fallback", "account_verify_failed"},
		{gptcontract.ErrAccountCheckUnavailable, "fallback", "account_verify_failed"},
	}
	for _, tc := range reasonCases {
		if got := testOrderRejectionReason(tc.err, tc.fallback); got != tc.want {
			t.Fatalf("reason for %v: got %q want %q", tc.err, got, tc.want)
		}
	}

	svc.rechargeTaskLookup = noopRechargeTaskLookup{}
	_, _, err := svc.prepareRechargeTestCandidate(context.Background(), gptapplication.CheckoutRequest{
		SiteID:     "site-1",
		RequestKey: "request-key-1",
	})
	if !errors.Is(err, ErrRechargeSKUUnsupported) {
		t.Fatalf("nil test channel err=%v", err)
	}
}

type noopRechargeTaskLookup struct{}

func (noopRechargeTaskLookup) GetTaskByRequestKey(string, string) (*gptdomain.Task, error) {
	return nil, nil
}

type failingRechargeSKURepo struct {
	productcontract.SKURepository
	err error
	sku *productdomain.ProductSKU
}

type alternateCandidateChannel struct {
	gptcontract.RechargeTestChannel
}

func (alternateCandidateChannel) IsTestSKU(string) bool { return true }

func (r failingRechargeSKURepo) GetByID(uint) (*productdomain.ProductSKU, error) {
	return r.sku, r.err
}

type rechargeReasonError struct {
	reason string
}

func (e rechargeReasonError) Error() string  { return "redacted upstream error" }
func (e rechargeReasonError) Reason() string { return e.reason }

// TestCreateRechargeOrderNumericSKULookupInfraErrorFailClosed 覆盖提交链路对
// isRechargeTestCandidate 基础设施错误的 fail-closed 处理（order_service.go 调用方分支）：
// 数值 SKU ID 解析时目录查询失败，不得回落真实充值/测试幂等预检，必须返回可重试的
// 充值不可用错误且不产生订单。
func TestCreateRechargeOrderNumericSKULookupInfraErrorFailClosed(t *testing.T) {
	f := setupWBRechargeFixture(t, "numeric-sku-lookup-infra")
	f.svc.productSKURepo = failingRechargeSKURepo{err: errors.New("catalog unavailable")}

	req := f.checkout("", "req-numeric-infra", "buyer@example.com", "browser-num-infra", "")
	req.SKUID = "1"

	_, err := f.svc.CreateRechargeOrder(req)
	if !errors.Is(err, ErrRechargeUnavailable) {
		t.Fatalf("catalog infra error must fail closed with ErrRechargeUnavailable, got %v", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("no order may be created on lookup failure, got %d", n)
	}
}

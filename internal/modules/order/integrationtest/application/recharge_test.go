package application_test

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	coupondomain "github.com/dujiao-next/internal/modules/coupon/domain"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	. "github.com/dujiao-next/internal/modules/order/application"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	orderriskcontract "github.com/dujiao-next/internal/modules/orderrisk/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	promotioncontract "github.com/dujiao-next/internal/modules/promotion/contract"
	promotiondomain "github.com/dujiao-next/internal/modules/promotion/domain"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	"github.com/dujiao-next/internal/testkit/memorysettings"

	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func setupRechargeCheckoutDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:recharge_checkout_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&orderdomain.OrderRefundRecord{},
		&fulfillmentdomain.Fulfillment{},
		&productdomain.Product{},
		&productdomain.ProductSKU{},
		&cardsecretdomain.Batch{},
		&cardsecretdomain.Secret{},
		&coupondomain.Coupon{},
		&coupondomain.CouponUsage{},
		&paymentdomain.Payment{},
		&gptdomain.Task{},
		&gptdomain.Receipt{},
		&gptdomain.Event{},
		&gptdomain.Session{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

type rechargeFixture struct {
	db       *gorm.DB
	svc      *OrderService
	queue    *fakeOrderTimeoutQueue
	product  productdomain.Product
	skus     map[string]productdomain.ProductSKU
	recharge uint
}

func newRechargeFixture(t *testing.T, expireMinutes int, risk orderriskcontract.Controller, store ordercontract.Store) rechargeFixture {
	t.Helper()
	return newRechargeFixtureWithSettings(t, expireMinutes, risk, store, nil)
}

// newRechargeFixtureWithSettings 与 newRechargeFixture 相同，但可注入站点设置服务，
// 用于验证"官网币种被改成非 CNY 时整条收款链路停卖"（缺陷 N20）。
// seedSessionRef 是夹具为每张新表预置的有效会话引用；下单链路按其带密钥摘要定位会话行。
const seedSessionRef = "seed-ref-1"

// seedSessionRef2 供同一夹具内第二张独立订单使用的第二条会话引用（1:1，不复用首单会话）。
const seedSessionRef2 = "seed-ref-2"

func newRechargeFixtureWithSettings(t *testing.T, expireMinutes int, risk orderriskcontract.Controller,
	store ordercontract.Store, settings *settingsapp.Service) rechargeFixture {
	t.Helper()
	db := setupRechargeCheckoutDB(t)
	seedFixtureSession(t, db)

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
	for _, code := range []string{"PLUS", "PRO5", "PRO20", "PRO50"} {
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
			t.Fatalf("create sku %s failed: %v", code, err)
		}
		skus[code] = sku
	}

	queue := &fakeOrderTimeoutQueue{}
	if store == nil {
		store = ordergormstore.New(db, "test-guest-credential-secret-with-32-bytes")
	}
	svc := NewOrderService(OrderServiceOptions{
		OrderStore:         store,
		ProductStore:       productgormstore.NewProductStore(db),
		ProductSKUStore:    productgormstore.NewSKUStore(db),
		PromotionRepo:      noopPromotionRepo{},
		Queue:              queue,
		ExpireMinutes:      expireMinutes,
		RechargeProductID:  product.ID,
		RiskControlService: risk,
		SettingService:     settings,
	})
	// 下单现在要求收款资格成立（缺陷 N20）：夹具注入放行替身，接线是否真的接上
	// 由 bootstrap 与 httpserver 的装配测试盯住。
	svc.SetRechargeCollectability(allowRechargeCollectability{})
	return rechargeFixture{
		db:       db,
		svc:      svc,
		queue:    queue,
		product:  product,
		skus:     skus,
		recharge: product.ID,
	}
}

// seedFixtureSession 在新夹具里预置一条有效会话，浏览器/站点与 checkoutInput 默认值对齐；
// 摘要口径与下单事务内的 gpt 仓储一致（同一访客凭据密钥）。
func seedFixtureSession(t *testing.T, db *gorm.DB) {
	t.Helper()
	seedSession(t, db, seedSessionRef, "browser-digest-001")
}

// seedSession 预置一条指定引用与浏览器凭证的有效会话；需要独立会话的用例自行追加。
func seedSession(t *testing.T, db *gorm.DB, ref, browserDigest string) {
	t.Helper()
	store := gptgormstore.New(db, "test-guest-credential-secret-with-32-bytes")
	refDigest, err := store.SessionRefDigest(ref)
	if err != nil {
		t.Fatalf("session ref digest failed: %v", err)
	}
	now := time.Now()
	session := gptdomain.Session{
		TenantID:          "main.example.test",
		RefDigest:         refDigest,
		BrowserDigest:     browserDigest,
		PayloadCiphertext: "seed-ciphertext",
		EmailIndex:        "seed-index",
		State:             gptdomain.SessionAttached,
		ExpiresAt:         now.Add(gptdomain.SessionTTL),
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := db.Create(&session).Error; err != nil {
		t.Fatalf("seed session failed: %v", err)
	}
}

func (f rechargeFixture) addInternalCard(t *testing.T, skuCode string, fingerprint string) {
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

func (f rechargeFixture) checkoutInput(skuCode, requestKey, contact string) gptcontract.CheckoutInput {
	return gptcontract.CheckoutInput{
		SiteID:        "main.example.test",
		SKU:           skuCode,
		Contact:       contact,
		BrowserDigest: "browser-digest-001",
		RequestKey:    requestKey,
		SessionRef:    seedSessionRef,
	}
}

// checkoutInputByID 走前端真实入口：只提交套餐数值 ID，不含编码。
func (f rechargeFixture) checkoutInputByID(skuID uint, requestKey, contact string) gptcontract.CheckoutInput {
	return gptcontract.CheckoutInput{
		SiteID:        "main.example.test",
		SKUID:         strconv.FormatUint(uint64(skuID), 10),
		Contact:       contact,
		BrowserDigest: "browser-digest-001",
		RequestKey:    requestKey,
		SessionRef:    seedSessionRef,
	}
}

func (f rechargeFixture) countOrders(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.db.Model(&orderdomain.Order{}).Count(&n).Error; err != nil {
		t.Fatalf("count orders failed: %v", err)
	}
	return n
}

func (f rechargeFixture) countTasks(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.db.Model(&gptdomain.Task{}).Count(&n).Error; err != nil {
		t.Fatalf("count tasks failed: %v", err)
	}
	return n
}

func (f rechargeFixture) reservedCards(t *testing.T) []cardsecretdomain.Secret {
	t.Helper()
	var cards []cardsecretdomain.Secret
	if err := f.db.Where("status = ?", cardsecretdomain.StatusReserved).Find(&cards).Error; err != nil {
		t.Fatalf("list reserved cards failed: %v", err)
	}
	return cards
}

func TestRechargeCheckout(t *testing.T) {
	t.Run("double_click_reuses_one_order", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-1")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-double-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("first checkout failed: %v", err)
		}
		second, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-double-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("second checkout failed: %v", err)
		}
		if first.ID != second.ID {
			t.Fatalf("replay must return the same order: %d vs %d", first.ID, second.ID)
		}
		if f.countOrders(t) != 2 {
			t.Fatalf("expected 1 parent + 1 child, got %d orders", f.countOrders(t))
		}
		if len(first.Children) != 1 {
			t.Fatalf("expected one child, got %d", len(first.Children))
		}
		cards := f.reservedCards(t)
		if len(cards) != 1 {
			t.Fatalf("expected one reserved card, got %d", len(cards))
		}
		if f.countTasks(t) != 1 {
			t.Fatalf("expected one task, got %d", f.countTasks(t))
		}
		if f.queue.enqueued != 1 {
			t.Fatalf("expected one timeout cancel enqueue, got %d", f.queue.enqueued)
		}
	})

	// 生产链路的真实入口是按套餐数值 ID 下单（前端只提交 sku_id）：同一请求键重试
	// 必须回放原单、只占一次卡，不得因"身份未定就用空编码算槽"被拒（缺陷 23）。
	t.Run("sku_id_replay_reuses_one_order", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-id-replay")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInputByID(f.skus["PLUS"].ID, "req-id-replay-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("first sku_id checkout failed: %v", err)
		}
		second, err := f.svc.CreateRechargeOrder(f.checkoutInputByID(f.skus["PLUS"].ID, "req-id-replay-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("sku_id replay must succeed, got %v", err)
		}
		if first.ID != second.ID {
			t.Fatalf("sku_id replay must return the same order: %d vs %d", first.ID, second.ID)
		}
		if f.countOrders(t) != 2 {
			t.Fatalf("sku_id replay must not create a second pair, orders=%d", f.countOrders(t))
		}
		if f.countTasks(t) != 1 {
			t.Fatalf("sku_id replay must keep one task, tasks=%d", f.countTasks(t))
		}
		if cards := f.reservedCards(t); len(cards) != 1 {
			t.Fatalf("sku_id replay must reserve one card, got %d", len(cards))
		}
		if f.queue.enqueued != 1 {
			t.Fatalf("sku_id replay must enqueue timeout cancel once, got %d", f.queue.enqueued)
		}
	})

	// 同一购买意图的两种入参（先前按 sku_id、重试按编码）必须收敛到同一身份，
	// 不允许因入口不同重复占卡。
	t.Run("sku_id_then_code_replay_same_order", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PRO20", "fp-pro20-id-then-code")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInputByID(f.skus["PRO20"].ID, "req-id-code-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("sku_id checkout failed: %v", err)
		}
		second, err := f.svc.CreateRechargeOrder(f.checkoutInput("PRO20", "req-id-code-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("code replay of sku_id order must succeed, got %v", err)
		}
		if first.ID != second.ID {
			t.Fatalf("code replay must return the same order: %d vs %d", first.ID, second.ID)
		}
		if f.countOrders(t) != 2 || f.countTasks(t) != 1 {
			t.Fatalf("mixed replay must keep one pair, orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
		}
		if cards := f.reservedCards(t); len(cards) != 1 {
			t.Fatalf("mixed replay must reserve one card, got %d", len(cards))
		}
	})

	// 同键换联系方式是另一次购买意图：既不能把原单交出去，也不能新开一张绑新联系方式的单。
	t.Run("same_key_contact_mismatch_rejected", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-contact-1")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-contact-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("first checkout failed: %v", err)
		}
		if _, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-contact-1", "other@example.com")); err == nil {
			t.Fatal("same key with another contact must be rejected")
		}
		if f.countOrders(t) != 2 || f.countTasks(t) != 1 {
			t.Fatalf("contact mismatch must not create a second pair, orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
		}
		// 原单持有人未被改写：原联系方式仍能回放，新联系方式依旧被拒。
		if replay, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-contact-1", "buyer@example.com")); err != nil || replay.ID != first.ID {
			t.Fatalf("original contact must still replay, got order=%v err=%v", replay, err)
		}
		if _, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-contact-1", "other@example.com")); err == nil {
			t.Fatal("contact mismatch must stay rejected after a successful replay")
		}
	})

	// 付款后占位摘要被清空，身份必须仍由请求键 + 持有人 + 套餐判定：同键重试既不能
	// 误判成新单、更不能真的建出第二张单（缺陷 23 第三条验收）。
	t.Run("paid_replay_same_key_never_creates_new_order", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-paid-1")

		order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-paid-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("checkout failed: %v", err)
		}
		// 模拟付款路径的真实结果：父单已付款、任务进入待授权、未付占位摘要已清空。
		if err := f.db.Model(&orderdomain.Order{}).Where("id = ?", order.ID).
			Updates(map[string]any{"status": constants.OrderStatusPaid}).Error; err != nil {
			t.Fatalf("mark parent paid failed: %v", err)
		}
		if err := f.db.Model(&gptdomain.Task{}).Where("parent_order_id = ?", order.ID).
			Updates(map[string]any{"status": string(gptdomain.StatusAwaitingAuth), "pending_slot": nil}).Error; err != nil {
			t.Fatalf("advance task failed: %v", err)
		}

		if _, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-paid-1", "buyer@example.com")); err == nil {
			t.Fatal("paid order must not be replayable as a fresh checkout")
		}
		if f.countOrders(t) != 2 || f.countTasks(t) != 1 {
			t.Fatalf("paid replay must not create a second pair, orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
		}
		if cards := f.reservedCards(t); len(cards) != 1 {
			t.Fatalf("paid replay must not reserve another card, got %d", len(cards))
		}
	})

	// 按 sku_id 下单同样按真实套餐落槽；同联系方式换套餐时旧待付单让位给最新单。
	t.Run("sku_id_new_plan_supersedes_same_contact_pending_order", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-slot-plus")
		f.addInternalCard(t, "PRO20", "fp-slot-pro20")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInputByID(f.skus["PLUS"].ID, "req-slot-id-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("first plan checkout failed: %v", err)
		}
		seedSession(t, f.db, seedSessionRef2, "browser-digest-001")
		second := f.checkoutInputByID(f.skus["PRO20"].ID, "req-slot-id-2", "buyer@example.com")
		second.SessionRef = seedSessionRef2
		latest, err := f.svc.CreateRechargeOrder(second)
		if err != nil {
			t.Fatalf("latest plan checkout failed: %v", err)
		}
		if f.countTasks(t) != 2 {
			t.Fatalf("history + latest need two tasks, got %d", f.countTasks(t))
		}
		if f.loadTask(t, first.ID).Status != gptdomain.StatusClosed {
			t.Fatal("old plan task must be closed")
		}
		if f.loadTask(t, latest.ID).Status != gptdomain.StatusPendingPayment {
			t.Fatal("latest plan task must stay pending")
		}
		if cards := f.reservedCards(t); len(cards) != 1 {
			t.Fatalf("only latest plan may hold a reserved card, got %d", len(cards))
		}
	})

	t.Run("failed_latest_checkout_keeps_old_pending_order", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-rollback")
		seedSession(t, f.db, seedSessionRef2, "browser-digest-001")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-rollback-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("first checkout failed: %v", err)
		}
		secondInput := f.checkoutInput("PRO5", "req-rollback-2", "buyer@example.com")
		secondInput.SessionRef = seedSessionRef2
		if _, err := f.svc.CreateRechargeOrder(secondInput); !errors.Is(err, ErrCardSecretInsufficient) {
			t.Fatalf("second checkout err=%v, want ErrCardSecretInsufficient", err)
		}
		if oldParent := f.reloadOrder(t, first.ID); oldParent.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("failed latest checkout must roll back old cancellation, status=%s", oldParent.Status)
		}
		oldTask := f.loadTask(t, first.ID)
		if oldTask.Status != gptdomain.StatusPendingPayment || oldTask.PendingSlot == nil {
			t.Fatalf("old task must stay pending with slot, status=%s pending_slot=%v", oldTask.Status, oldTask.PendingSlot)
		}
		if f.countOrders(t) != 2 || f.countTasks(t) != 1 {
			t.Fatalf("rollback must leave only old pair, orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
		}
		if cards := f.reservedCards(t); len(cards) != 1 {
			t.Fatalf("old reserved card must stay reserved, got %d", len(cards))
		}
	})

	t.Run("other_browser_same_contact_does_not_cancel_pending_order", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-browser-a")
		f.addInternalCard(t, "PLUS", "fp-browser-b")
		seedSession(t, f.db, seedSessionRef2, "browser-digest-002")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-browser-own-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("first checkout failed: %v", err)
		}
		secondInput := f.checkoutInput("PLUS", "req-browser-own-2", "buyer@example.com")
		secondInput.BrowserDigest = "browser-digest-002"
		secondInput.SessionRef = seedSessionRef2
		second, err := f.svc.CreateRechargeOrder(secondInput)
		if err != nil {
			t.Fatalf("second browser checkout failed: %v", err)
		}
		if reloaded := f.reloadOrder(t, first.ID); reloaded.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("other browser must not cancel pending order, status=%s", reloaded.Status)
		}
		if reloaded := f.reloadOrder(t, second.ID); reloaded.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("second browser order status=%s, want pending_payment", reloaded.Status)
		}
		if f.countTasks(t) != 2 {
			t.Fatalf("each browser keeps its own pending task, tasks=%d", f.countTasks(t))
		}
		if cards := f.reservedCards(t); len(cards) != 2 {
			t.Fatalf("each browser keeps its reserved card, got %d", len(cards))
		}
	})

	// 同键换套餐是另一次购买意图：不能把原套餐的单当成这次的结果返回。
	t.Run("same_key_plan_switch_rejected", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plan-switch-plus")
		f.addInternalCard(t, "PRO50", "fp-plan-switch-pro50")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-plan-switch-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("first checkout failed: %v", err)
		}
		replay, err := f.svc.CreateRechargeOrder(f.checkoutInput("PRO50", "req-plan-switch-1", "buyer@example.com"))
		if err == nil {
			t.Fatalf("plan switch with same key must be rejected, got order %d (original %d)", replay.ID, first.ID)
		}
		if f.countOrders(t) != 2 || f.countTasks(t) != 1 {
			t.Fatalf("plan switch must not create a second pair, orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
		}
	})

	// 请求键只在原始设备上有意义：换一个浏览器凭证摘要不算"重试"，不得回放别人的未付单。
	t.Run("same_key_other_browser_rejected", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-browser-2")

		if _, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-browser-1", "buyer@example.com")); err != nil {
			t.Fatalf("first checkout failed: %v", err)
		}
		otherBrowser := f.checkoutInput("PLUS", "req-browser-1", "buyer@example.com")
		otherBrowser.BrowserDigest = "browser-digest-002"
		if _, err := f.svc.CreateRechargeOrder(otherBrowser); err == nil {
			t.Fatal("same key from another browser must not replay the original order")
		}
		if f.countOrders(t) != 2 || f.countTasks(t) != 1 {
			t.Fatalf("cross-browser replay must not create a second pair, orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
		}
	})

	t.Run("enqueue_failure_compensates_order_and_card", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-enqueue-fail")
		f.queue.failErr = errors.New("queue down")

		_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-enqueue-fail", "buyer@example.com"))
		if !errors.Is(err, ErrQueueUnavailable) {
			t.Fatalf("want ErrQueueUnavailable, got %v", err)
		}

		var orders []orderdomain.Order
		if err := f.db.Find(&orders).Error; err != nil {
			t.Fatalf("load orders failed: %v", err)
		}
		if len(orders) != 2 {
			t.Fatalf("expected parent+child preserved for compensation, got %d", len(orders))
		}
		for _, order := range orders {
			if order.Status != constants.OrderStatusCanceled {
				t.Fatalf("compensated order %d status = %s, want canceled", order.ID, order.Status)
			}
		}

		cards := f.reservedCards(t)
		if len(cards) != 0 {
			t.Fatalf("compensation must release reserved card, got %d reserved", len(cards))
		}
		var available int64
		if err := f.db.Model(&cardsecretdomain.Secret{}).
			Where("status = ?", cardsecretdomain.StatusAvailable).Count(&available).Error; err != nil {
			t.Fatalf("count available cards failed: %v", err)
		}
		if available != 1 {
			t.Fatalf("released card must be available, got %d", available)
		}

		var task gptdomain.Task
		if err := f.db.First(&task).Error; err != nil {
			t.Fatalf("load task failed: %v", err)
		}
		if task.Status != gptdomain.StatusClosed {
			t.Fatalf("compensated task status = %s, want closed", task.Status)
		}
	})

	t.Run("new_checkout_supersedes_pending_order_same_contact", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-1")
		f.addInternalCard(t, "PLUS", "fp-plus-2")
		seedSession(t, f.db, seedSessionRef2, "browser-digest-001")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-slot-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("first checkout failed: %v", err)
		}
		secondInput := f.checkoutInput("PLUS", "req-slot-2", "buyer@example.com")
		secondInput.SessionRef = seedSessionRef2
		second, err := f.svc.CreateRechargeOrder(secondInput)
		if err != nil {
			t.Fatalf("latest checkout should supersede pending order: %v", err)
		}
		if first.ID == second.ID || second.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("second order not active: first=%d second=%d status=%s", first.ID, second.ID, second.Status)
		}
		oldParent := f.reloadOrder(t, first.ID)
		if oldParent.Status != constants.OrderStatusCanceled {
			t.Fatalf("old parent status = %s, want canceled", oldParent.Status)
		}
		oldTask := f.loadTask(t, first.ID)
		if oldTask.Status != gptdomain.StatusClosed || oldTask.PendingSlot != nil {
			t.Fatalf("old task not released: status=%s pending_slot=%v", oldTask.Status, oldTask.PendingSlot)
		}
		newTask := f.loadTask(t, second.ID)
		if newTask.Status != gptdomain.StatusPendingPayment || newTask.PendingSlot == nil {
			t.Fatalf("new task not active: status=%s pending_slot=%v", newTask.Status, newTask.PendingSlot)
		}
		if f.countOrders(t) != 4 || f.countTasks(t) != 2 {
			t.Fatalf("history + latest must coexist, orders=%d tasks=%d", f.countOrders(t), f.countTasks(t))
		}
		cards := f.reservedCards(t)
		var oldChild orderdomain.Order
		if err := f.db.Where("parent_id = ?", first.ID).First(&oldChild).Error; err != nil {
			t.Fatalf("load old child failed: %v", err)
		}
		if len(cards) != 1 || cards[0].OrderID == nil || *cards[0].OrderID == oldChild.ID {
			t.Fatalf("exactly the new order's card must stay reserved: %+v", cards)
		}
		var available int64
		if err := f.db.Model(&cardsecretdomain.Secret{}).
			Where("status = ?", cardsecretdomain.StatusAvailable).Count(&available).Error; err != nil {
			t.Fatalf("count available cards failed: %v", err)
		}
		if available != 1 {
			t.Fatalf("old reserved card must be released, available=%d", available)
		}
	})

	t.Run("new_checkout_supersedes_pending_order_same_contact_other_sku", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-other-sku")
		f.addInternalCard(t, "PRO5", "fp-pro5-other-sku")
		seedSession(t, f.db, seedSessionRef2, "browser-digest-001")

		first, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-other-sku-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("first checkout failed: %v", err)
		}
		secondInput := f.checkoutInput("PRO5", "req-other-sku-2", "buyer@example.com")
		secondInput.SessionRef = seedSessionRef2
		second, err := f.svc.CreateRechargeOrder(secondInput)
		if err != nil {
			t.Fatalf("latest checkout should supersede other-sku pending order: %v", err)
		}
		if oldParent := f.reloadOrder(t, first.ID); oldParent.Status != constants.OrderStatusCanceled {
			t.Fatalf("old parent status = %s, want canceled", oldParent.Status)
		}
		if latest := f.reloadOrder(t, second.ID); latest.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("new parent status = %s, want pending_payment", latest.Status)
		}
		if f.loadTask(t, first.ID).Status != gptdomain.StatusClosed {
			t.Fatal("old task must be closed after supersede")
		}
	})

	t.Run("quantity_two_rejected_on_normal_entry", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-1")

		_, err := f.svc.CreateOrder(CreateOrderInput{
			UserID: 0,
			Items: []CreateOrderItem{{
				ProductID: f.product.ID,
				SKUID:     f.skus["PLUS"].ID,
				Quantity:  2,
			}},
		})
		if err == nil {
			t.Fatal("normal entry with recharge product quantity 2 must be rejected")
		}
		if f.countOrders(t) != 0 {
			t.Fatalf("rejected normal entry must leave no orders, got %d", f.countOrders(t))
		}
	})

	t.Run("mixed_purchase_rejected_on_normal_entry", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		ordinary := productdomain.Product{
			CategoryID:      1,
			Slug:            "ordinary-product",
			TitleJSON:       jsonmap.JSON{"zh-CN": "普通商品"},
			PriceAmount:     money.FromDecimal(decimal.NewFromInt(50)),
			PurchaseType:    constants.ProductPurchaseGuest,
			FulfillmentType: constants.FulfillmentTypeManual,
			IsActive:        true,
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		}
		if err := f.db.Create(&ordinary).Error; err != nil {
			t.Fatalf("create ordinary product failed: %v", err)
		}
		ordinarySKU := productdomain.ProductSKU{
			ProductID:        ordinary.ID,
			SKUCode:          productdomain.DefaultSKUCode,
			PriceAmount:      money.FromDecimal(decimal.NewFromInt(50)),
			IsActive:         true,
			ManualStockTotal: constants.ManualStockUnlimited,
			CreatedAt:        time.Now(),
			UpdatedAt:        time.Now(),
		}
		if err := f.db.Create(&ordinarySKU).Error; err != nil {
			t.Fatalf("create ordinary sku failed: %v", err)
		}

		_, err := f.svc.CreateGuestOrder(CreateGuestOrderInput{
			Email:         "buyer@example.com",
			OrderPassword: "guest-pass-1",
			Items: []CreateOrderItem{
				{ProductID: f.product.ID, SKUID: f.skus["PLUS"].ID, Quantity: 1},
				{ProductID: ordinary.ID, SKUID: ordinarySKU.ID, Quantity: 1},
			},
		})
		if err == nil {
			t.Fatal("mixed purchase with recharge product must be rejected")
		}
		if f.countOrders(t) != 0 {
			t.Fatalf("rejected mixed purchase must leave no orders, got %d", f.countOrders(t))
		}
	})

	t.Run("ordinary_entry_rejected", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-1")

		_, err := f.svc.CreateGuestOrder(CreateGuestOrderInput{
			Email:         "buyer@example.com",
			OrderPassword: "guest-pass-1",
			Items: []CreateOrderItem{{
				ProductID: f.product.ID,
				SKUID:     f.skus["PLUS"].ID,
				Quantity:  1,
			}},
		})
		if err == nil {
			t.Fatal("ordinary guest entry must reject recharge product")
		}
		if f.countOrders(t) != 0 {
			t.Fatalf("rejected ordinary entry must leave no orders, got %d", f.countOrders(t))
		}
	})

	t.Run("empty_stock_rejected_and_rolls_back", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)

		var cardsBefore int64
		if err := f.db.Model(&cardsecretdomain.Secret{}).Count(&cardsBefore).Error; err != nil {
			t.Fatalf("count cards before failed: %v", err)
		}
		_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-nostock-1", "buyer@example.com"))
		if !errors.Is(err, ErrCardSecretInsufficient) {
			t.Fatalf("expected ErrCardSecretInsufficient, got %v", err)
		}
		if f.countOrders(t) != 0 {
			t.Fatalf("empty stock must leave no orders, got %d", f.countOrders(t))
		}
		if f.countTasks(t) != 0 {
			t.Fatalf("empty stock must leave no tasks, got %d", f.countTasks(t))
		}
		var cardsAfter int64
		if err := f.db.Model(&cardsecretdomain.Secret{}).Count(&cardsAfter).Error; err != nil {
			t.Fatalf("count cards after failed: %v", err)
		}
		if cardsAfter != cardsBefore {
			t.Fatalf("empty stock must not insert cards: before=%d after=%d", cardsBefore, cardsAfter)
		}
		var cards []cardsecretdomain.Secret
		if err := f.db.Where("purpose = ?", cardsecretdomain.PurposeRecharge).Find(&cards).Error; err != nil {
			t.Fatalf("list cards failed: %v", err)
		}
		for _, card := range cards {
			if card.Status != cardsecretdomain.StatusAvailable {
				t.Fatalf("rolled back reserve must leave card available: %+v", card)
			}
		}
	})

	// 并发争最后一张卡：恰好一单成功，其余全部被拒（库存不足或占位冲突）；
	// reserved 卡不超过一张，不留孤儿父子单 / 任务。
	t.Run("concurrent_last_card_single_winner", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-race")

		// 单连接串行化事务：SQLite 写锁竞争不应把业务拒绝伪装成数据库错误；
		// 胜者由事务内条件更新裁决，败者在占卡或占位环节被拒。
		if sqlDB, err := f.db.DB(); err == nil {
			sqlDB.SetMaxOpenConns(1)
		}

		const contenders = 6
		var wg sync.WaitGroup
		errs := make(chan error, contenders)
		start := make(chan struct{})
		for i := 0; i < contenders; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", fmt.Sprintf("req-race-%d", i), "buyer@example.com"))
				errs <- err
			}()
		}
		close(start)
		wg.Wait()

		var winners, rejected int
		for i := 0; i < contenders; i++ {
			switch err := <-errs; {
			case err == nil:
				winners++
			case errors.Is(err, ErrCardSecretInsufficient), errors.Is(err, ErrRechargeSlotConflict),
				errors.Is(err, ErrRechargeSessionUnusable):
				rejected++
			default:
				t.Fatalf("unexpected checkout error: %v", err)
			}
		}
		if winners != 1 {
			t.Fatalf("winners=%d, want exactly 1", winners)
		}
		if rejected != contenders-1 {
			t.Fatalf("rejected=%d, want %d", rejected, contenders-1)
		}
		if f.countOrders(t) != 2 {
			t.Fatalf("orders=%d, want 1 parent + 1 child (no orphan)", f.countOrders(t))
		}
		if f.countTasks(t) != 1 {
			t.Fatalf("tasks=%d, want 1", f.countTasks(t))
		}
		if cards := f.reservedCards(t); len(cards) > 1 {
			t.Fatalf("reserved cards=%d, want <= 1", len(cards))
		}
	})

	t.Run("risk_shorter_expiry_reuses_actual_expires_at", func(t *testing.T) {
		f := newRechargeFixture(t, 15, &fakeRechargeRiskController{expireMinutes: 5}, nil)
		f.addInternalCard(t, "PRO5", "fp-pro5-1")

		before := time.Now()
		order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PRO5", "req-risk-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("checkout failed: %v", err)
		}
		if order.ExpiresAt == nil {
			t.Fatal("order must carry ExpiresAt")
		}
		want := before.Add(5 * time.Minute)
		if order.ExpiresAt.Sub(want) > 2*time.Second || order.ExpiresAt.Sub(want) < -2*time.Second {
			t.Fatalf("ExpiresAt = %v, want around %v", order.ExpiresAt, want)
		}
		child := order.Children[0]
		if child.ExpiresAt == nil || !child.ExpiresAt.Equal(*order.ExpiresAt) {
			t.Fatalf("child ExpiresAt = %v, parent = %v", child.ExpiresAt, order.ExpiresAt)
		}
	})

	t.Run("task_write_failure_rolls_back_all", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PRO20", "fp-pro20-1")

		if err := f.db.Exec(
			"CREATE TRIGGER reject_gpt_task_insert BEFORE INSERT ON gpt_recharge_tasks " +
				"BEGIN SELECT RAISE(ABORT, 'injected task write failure'); END",
		).Error; err != nil {
			t.Fatalf("create failure trigger: %v", err)
		}

		_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PRO20", "req-rollback-1", "buyer@example.com"))
		if err == nil {
			t.Fatal("injected task write failure must propagate")
		}
		if f.countOrders(t) != 0 {
			t.Fatalf("rolled back checkout must leave no orders, got %d", f.countOrders(t))
		}
		if f.countTasks(t) != 0 {
			t.Fatalf("rolled back checkout must leave no tasks, got %d", f.countTasks(t))
		}
		cards := f.reservedCards(t)
		if len(cards) != 0 {
			t.Fatalf("rolled back reserve must leave no reserved cards, got %d", len(cards))
		}
	})

	t.Run("closed_replay_same_key_does_not_return_original", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PRO50", "fp-pro50-1")

		order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PRO50", "req-closed-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("checkout failed: %v", err)
		}
		if _, err := f.svc.CancelOrder(order.ID, 0); err != nil {
			t.Fatalf("cancel order failed: %v", err)
		}

		_, err = f.svc.CreateRechargeOrder(f.checkoutInput("PRO50", "req-closed-1", "buyer@example.com"))
		if err == nil {
			t.Fatal("closed order must not be returned by same-key replay")
		}
		if f.countOrders(t) != 2 {
			t.Fatalf("replay after close must not create a new pair, orders=%d", f.countOrders(t))
		}
	})

	t.Run("biz_type_immutable_guards", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-1")

		order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-biztype-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("checkout failed: %v", err)
		}
		if order.BizType != constants.FulfillmentTypeGPTRecharge {
			t.Fatalf("parent BizType = %q, want gpt_recharge", order.BizType)
		}
		child := order.Children[0]
		if child.BizType != constants.FulfillmentTypeGPTRecharge {
			t.Fatalf("child BizType = %q, want gpt_recharge", child.BizType)
		}
		if len(child.Items) != 1 || child.Items[0].FulfillmentType != constants.FulfillmentTypeGPTRecharge {
			t.Fatalf("child item fulfillment mismatch: %+v", child.Items)
		}

		store := ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes")
		if err := store.UpdateFields(order.ID, map[string]interface{}{"biz_type": ""}); err == nil {
			t.Fatal("UpdateFields must reject biz_type change")
		}
		if err := store.UpdateStatus(order.ID, constants.OrderStatusPendingPayment, map[string]interface{}{"biz_type": ""}); err == nil {
			t.Fatal("UpdateStatus must reject biz_type change")
		}
		if _, err := store.UpdateFieldsWhereWalletPaid(order.ID, map[string]interface{}{"biz_type": ""}); err == nil {
			t.Fatal("UpdateFieldsWhereWalletPaid must reject biz_type change")
		}

		var reloaded orderdomain.Order
		if err := f.db.First(&reloaded, order.ID).Error; err != nil {
			t.Fatalf("reload order failed: %v", err)
		}
		if reloaded.BizType != constants.FulfillmentTypeGPTRecharge {
			t.Fatalf("biz_type must stay immutable, got %q", reloaded.BizType)
		}
	})

	t.Run("inconsistent_fulfillment_freezes_cancel", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-1")

		order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-freeze-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("checkout failed: %v", err)
		}
		child := order.Children[0]

		// 篡改：子单订单项用途与订单用途不一致，关单必须冻结拒绝。
		if err := f.db.Model(&orderdomain.OrderItem{}).
			Where("order_id = ?", child.ID).
			Update("fulfillment_type", constants.FulfillmentTypeAuto).Error; err != nil {
			t.Fatalf("tamper item failed: %v", err)
		}

		_, err = f.svc.CancelOrder(order.ID, 0)
		if !errors.Is(err, ErrRechargeFrozen) {
			t.Fatalf("expected ErrRechargeFrozen, got %v", err)
		}
		var reloaded orderdomain.Order
		if err := f.db.First(&reloaded, order.ID).Error; err != nil {
			t.Fatalf("reload order failed: %v", err)
		}
		if reloaded.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("frozen order must stay pending, got %s", reloaded.Status)
		}
		cards := f.reservedCards(t)
		if len(cards) != 1 {
			t.Fatalf("frozen order must keep reserved card, got %d", len(cards))
		}
	})

	t.Run("child_biz_type_tamper_freezes_cancel", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-plus-2")

		order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-freeze-biztype", "buyer@example.com"))
		if err != nil {
			t.Fatalf("checkout failed: %v", err)
		}
		child := order.Children[0]

		// 仓储写路径已拒绝 biz_type 变更；这里绕过仓储直接改库，模拟结构层外的用途篡改，
		// 关单锁内复核必须冻结。
		if err := f.db.Model(&orderdomain.Order{}).
			Where("id = ?", child.ID).
			Update("biz_type", "").Error; err != nil {
			t.Fatalf("tamper child biz_type failed: %v", err)
		}

		_, err = f.svc.CancelOrder(order.ID, 0)
		if !errors.Is(err, ErrRechargeFrozen) {
			t.Fatalf("expected ErrRechargeFrozen, got %v", err)
		}
		var reloaded orderdomain.Order
		if err := f.db.First(&reloaded, order.ID).Error; err != nil {
			t.Fatalf("reload order failed: %v", err)
		}
		if reloaded.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("frozen order must stay pending, got %s", reloaded.Status)
		}
	})

	t.Run("legacy_orders_unchanged", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		ordinary := productdomain.Product{
			CategoryID:      1,
			Slug:            "legacy-product",
			TitleJSON:       jsonmap.JSON{"zh-CN": "历史商品"},
			PriceAmount:     money.FromDecimal(decimal.NewFromInt(80)),
			PurchaseType:    constants.ProductPurchaseGuest,
			FulfillmentType: constants.FulfillmentTypeManual,
			IsActive:        true,
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		}
		if err := f.db.Create(&ordinary).Error; err != nil {
			t.Fatalf("create legacy product failed: %v", err)
		}
		legacySKU := productdomain.ProductSKU{
			ProductID:        ordinary.ID,
			SKUCode:          productdomain.DefaultSKUCode,
			PriceAmount:      money.FromDecimal(decimal.NewFromInt(80)),
			IsActive:         true,
			ManualStockTotal: constants.ManualStockUnlimited,
			CreatedAt:        time.Now(),
			UpdatedAt:        time.Now(),
		}
		if err := f.db.Create(&legacySKU).Error; err != nil {
			t.Fatalf("create legacy sku failed: %v", err)
		}

		legacy, err := f.svc.CreateGuestOrder(CreateGuestOrderInput{
			Email:         "legacy@example.com",
			OrderPassword: "guest-pass-1",
			Items: []CreateOrderItem{{
				ProductID: ordinary.ID,
				SKUID:     legacySKU.ID,
				Quantity:  1,
			}},
		})
		if err != nil {
			t.Fatalf("legacy order failed: %v", err)
		}
		if legacy.BizType != "" {
			t.Fatalf("legacy order BizType = %q, want empty", legacy.BizType)
		}
		store := ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes")
		if err := store.UpdateFields(legacy.ID, map[string]interface{}{"client_ip": "127.0.0.1"}); err != nil {
			t.Fatalf("legacy UpdateFields must still work: %v", err)
		}
		if _, err := f.svc.CancelOrder(legacy.ID, 0); err != nil {
			t.Fatalf("legacy cancel failed: %v", err)
		}
	})

	t.Run("slot_cleared_and_card_released_after_close", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PRO20", "fp-pro20-1")

		order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PRO20", "req-close-1", "buyer@example.com"))
		if err != nil {
			t.Fatalf("checkout failed: %v", err)
		}
		child := order.Children[0]

		var taskBefore gptdomain.Task
		if err := f.db.Where("child_order_id = ?", child.ID).First(&taskBefore).Error; err != nil {
			t.Fatalf("load task failed: %v", err)
		}
		if taskBefore.PendingSlot == nil || *taskBefore.PendingSlot == "" {
			t.Fatal("task must carry pending slot before close")
		}

		if _, err := f.svc.CancelOrder(order.ID, 0); err != nil {
			t.Fatalf("cancel order failed: %v", err)
		}

		var taskAfter gptdomain.Task
		if err := f.db.Where("child_order_id = ?", child.ID).First(&taskAfter).Error; err != nil {
			t.Fatalf("reload task failed: %v", err)
		}
		if taskAfter.Status != gptdomain.StatusClosed {
			t.Fatalf("task Status = %s, want closed", taskAfter.Status)
		}
		if taskAfter.PendingSlot != nil {
			t.Fatalf("pending slot must be cleared after close, got %q", *taskAfter.PendingSlot)
		}
		var cards []cardsecretdomain.Secret
		if err := f.db.Where("fingerprint = ?", "fp-pro20-1").Find(&cards).Error; err != nil {
			t.Fatalf("list cards by fingerprint failed: %v", err)
		}
		if len(cards) != 1 || cards[0].Status != cardsecretdomain.StatusAvailable || cards[0].OrderID != nil {
			t.Fatalf("card must be released to available: %+v", cards)
		}
	})

	t.Run("missing_recharge_tx_adapter_rejected", func(t *testing.T) {
		base := newRechargeFixture(t, 15, nil, nil)
		noAdapter := &noRechargeTxStore{Store: ordergormstore.New(base.db, "test-guest-credential-secret-with-32-bytes")}
		svc := NewOrderService(OrderServiceOptions{
			OrderStore:        noAdapter,
			ProductStore:      productgormstore.NewProductStore(base.db),
			ProductSKUStore:   productgormstore.NewSKUStore(base.db),
			Queue:             base.queue,
			RechargeProductID: base.product.ID,
		})
		svc.SetRechargeCollectability(allowRechargeCollectability{})
		base.addInternalCard(t, "PLUS", "fp-plus-1")

		_, err := svc.CreateRechargeOrder(base.checkoutInput("PLUS", "req-noadapter-1", "buyer@example.com"))
		if !errors.Is(err, ErrRechargeTxAdapterMissing) {
			t.Fatalf("expected ErrRechargeTxAdapterMissing, got %v", err)
		}
		if base.countOrders(t) != 0 {
			t.Fatalf("missing adapter must roll back, orders=%d", base.countOrders(t))
		}
	})
}

func TestRechargeOrderSnapshotVisibility(t *testing.T) {
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-plus-snapshot")

	order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-snapshot-1", "buyer@example.com"))
	if err != nil {
		t.Fatalf("checkout failed: %v", err)
	}

	snapshot, err := f.svc.GetRechargeOrderSnapshot(order.ID)
	if err != nil {
		t.Fatalf("recharge snapshot failed: %v", err)
	}
	if snapshot.OrderNo != order.OrderNo || snapshot.BizType != constants.FulfillmentTypeGPTRecharge {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	if snapshot.SKUCode != "PLUS" || snapshot.Currency == "" || snapshot.Amount == "" {
		t.Fatalf("snapshot missing safe display fields: %+v", snapshot)
	}
	// 未知订单不走充值快照端口。
	if _, err := f.svc.GetRechargeOrderSnapshot(999999); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("unknown order must be rejected, got %v", err)
	}
}

// TestRechargeCheckoutSKUIdentity 校验下单套餐身份口径统一为编码：编码入参与数值 ID
// 入参都能落到本商户商品下同一 SKU；跨商品 ID、不存在 ID、非数值 ID、不在白名单的
// 编码一律拒绝，且不留订单。
func TestRechargeCheckoutSKUIdentity(t *testing.T) {
	t.Run("sku_id resolves to same plan", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PRO5", "fp-id-pro5")
		target := f.skus["PRO5"]

		in := gptcontract.CheckoutInput{
			SiteID:        "main.example.test",
			SKUID:         strconv.FormatUint(uint64(target.ID), 10),
			Contact:       "buyer@example.com",
			BrowserDigest: "browser-digest-001",
			RequestKey:    "req-id-1",
			SessionRef:    seedSessionRef,
		}
		order, err := f.svc.CreateRechargeOrder(in)
		if err != nil {
			t.Fatalf("sku_id checkout failed: %v", err)
		}
		if len(order.Children) != 1 {
			t.Fatalf("expected one child, got %d", len(order.Children))
		}
		item := f.childItem(t, order.Children[0].ID)
		if item.SKUID != target.ID {
			t.Fatalf("item SKUID=%d, want %d (resolved by sku_id)", item.SKUID, target.ID)
		}
		if code, _ := item.SKUSnapshotJSON["sku_code"].(string); code != "PRO5" {
			t.Fatalf("snapshot sku_code=%q, want PRO5", code)
		}
		if f.countTasks(t) != 1 {
			t.Fatalf("expected one task, got %d", f.countTasks(t))
		}
	})

	t.Run("cross-product sku_id rejected", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-xprod-plus")
		ordinary := productdomain.Product{
			CategoryID:      1,
			Slug:            "ordinary-product-id",
			TitleJSON:       jsonmap.JSON{"zh-CN": "普通商品"},
			PriceAmount:     money.FromDecimal(decimal.NewFromInt(50)),
			PurchaseType:    constants.ProductPurchaseGuest,
			FulfillmentType: constants.FulfillmentTypeManual,
			IsActive:        true,
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		}
		if err := f.db.Create(&ordinary).Error; err != nil {
			t.Fatalf("create ordinary product failed: %v", err)
		}
		ordinarySKU := productdomain.ProductSKU{
			ProductID:        ordinary.ID,
			SKUCode:          productdomain.DefaultSKUCode,
			PriceAmount:      money.FromDecimal(decimal.NewFromInt(50)),
			IsActive:         true,
			ManualStockTotal: constants.ManualStockUnlimited,
			CreatedAt:        time.Now(),
			UpdatedAt:        time.Now(),
		}
		if err := f.db.Create(&ordinarySKU).Error; err != nil {
			t.Fatalf("create ordinary sku failed: %v", err)
		}

		in := gptcontract.CheckoutInput{
			SiteID:        "main.example.test",
			SKUID:         strconv.FormatUint(uint64(ordinarySKU.ID), 10),
			Contact:       "buyer@example.com",
			BrowserDigest: "browser-digest-id-2",
			RequestKey:    "req-id-2",
			SessionRef:    seedSessionRef,
		}
		if _, err := f.svc.CreateRechargeOrder(in); !errors.Is(err, ErrProductSKUInvalid) {
			t.Fatalf("cross-product sku_id must be ErrProductSKUInvalid, got %v", err)
		}
		if f.countOrders(t) != 0 {
			t.Fatalf("rejected cross-product checkout must leave no orders, got %d", f.countOrders(t))
		}
	})

	t.Run("unknown numeric sku_id rejected", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-unknown-id")
		in := gptcontract.CheckoutInput{
			SiteID:        "main.example.test",
			SKUID:         "999999",
			Contact:       "buyer@example.com",
			BrowserDigest: "browser-digest-id-3",
			RequestKey:    "req-id-3",
			SessionRef:    seedSessionRef,
		}
		if _, err := f.svc.CreateRechargeOrder(in); !errors.Is(err, ErrProductSKUInvalid) {
			t.Fatalf("unknown sku_id must be ErrProductSKUInvalid, got %v", err)
		}
		if f.countOrders(t) != 0 {
			t.Fatalf("rejected checkout must leave no orders, got %d", f.countOrders(t))
		}
	})

	t.Run("non-numeric sku_id rejected", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-nonnumeric-id")
		in := gptcontract.CheckoutInput{
			SiteID:        "main.example.test",
			SKUID:         "abc-not-a-number",
			Contact:       "buyer@example.com",
			BrowserDigest: "browser-digest-id-4",
			RequestKey:    "req-id-4",
			SessionRef:    seedSessionRef,
		}
		if _, err := f.svc.CreateRechargeOrder(in); !errors.Is(err, ErrRechargeSKUUnsupported) {
			t.Fatalf("non-numeric sku_id must be ErrRechargeSKUUnsupported, got %v", err)
		}
		if f.countOrders(t) != 0 {
			t.Fatalf("rejected checkout must leave no orders, got %d", f.countOrders(t))
		}
	})

	t.Run("unsupported code rejected", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-bad-code")
		in := gptcontract.CheckoutInput{
			SiteID:        "main.example.test",
			SKU:           "NOPE",
			Contact:       "buyer@example.com",
			BrowserDigest: "browser-digest-id-5",
			RequestKey:    "req-id-5",
			SessionRef:    seedSessionRef,
		}
		if _, err := f.svc.CreateRechargeOrder(in); !errors.Is(err, ErrRechargeSKUUnsupported) {
			t.Fatalf("unsupported code must be ErrRechargeSKUUnsupported, got %v", err)
		}
		if f.countOrders(t) != 0 {
			t.Fatalf("rejected checkout must leave no orders, got %d", f.countOrders(t))
		}
	})
}

func (f rechargeFixture) childItem(t *testing.T, childID uint) orderdomain.OrderItem {
	t.Helper()
	var items []orderdomain.OrderItem
	if err := f.db.Where("order_id = ?", childID).Find(&items).Error; err != nil {
		t.Fatalf("list child items failed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected one child item, got %d", len(items))
	}
	return items[0]
}

type fakeRechargeRiskController struct {
	expireMinutes int
}

func (r *fakeRechargeRiskController) CheckOrderAllowed(in orderriskcontract.CheckInput) (orderriskcontract.CheckResult, error) {
	return orderriskcontract.CheckResult{RiskIP: "127.0.0.1", PaymentExpireMinutes: r.expireMinutes}, nil
}

func (r *fakeRechargeRiskController) CheckPendingOrderAllowed(in orderriskcontract.CheckInput, prepared orderriskcontract.CheckResult, gate orderriskcontract.PendingOrderGate) error {
	return nil
}

// noRechargeTxStore 包裹真实订单仓储，但事务工作单元不暴露充值任务/卡密适配器，
// 用于验证缺能力时显式报错而不是静默降级。
type noRechargeTxStore struct {
	ordercontract.Store
}

func (s *noRechargeTxStore) WithinTransaction(fn func(ordercontract.Transaction) error) error {
	return s.Store.WithinTransaction(func(tx ordercontract.Transaction) error {
		return fn(&noRechargeTx{Transaction: tx})
	})
}

type noRechargeTx struct {
	ordercontract.Transaction
}

// noopPromotionRepo 不下发任何活动规则，避免专用下单测试依赖活动库。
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

// allowRechargeCollectability 收款资格替身：默认放行且不限金额，用例可按需换实现验证拒绝分支。
type allowRechargeCollectability struct{}

// RechargeAmountLimits 报告可收款且不限金额。
func (allowRechargeCollectability) RechargeAmountLimits() (decimal.Decimal, decimal.Decimal, error) {
	return decimal.Zero, decimal.Zero, nil
}

// rejectRechargeCollectability 模拟支付渠道停用 / 配置不全。
type rejectRechargeCollectability struct{}

// RechargeAmountLimits 永远报告收不到钱。
func (rejectRechargeCollectability) RechargeAmountLimits() (decimal.Decimal, decimal.Decimal, error) {
	return decimal.Zero, decimal.Zero, errors.New("channel disabled")
}

// TestRechargeCheckoutStopsWhenNotCollectable 缺陷 N20：收款资格不成立时必须在下单前
// 停卖——不能先占卡落单，再让买家在付款时才发现收不到钱。
func TestRechargeCheckoutStopsWhenNotCollectable(t *testing.T) {
	t.Run("channel_not_collectable", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-n20-channel")
		f.svc.SetRechargeCollectability(rejectRechargeCollectability{})
		_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-n20-channel", "buyer@example.com"))
		if !errors.Is(err, ErrRechargeUnavailable) {
			t.Fatalf("err=%v, want ErrRechargeUnavailable", err)
		}
		if n := f.countOrders(t); n != 0 {
			t.Fatalf("uncollectable checkout must not create orders, got %d", n)
		}
		if cards := f.reservedCards(t); len(cards) != 0 {
			t.Fatalf("uncollectable checkout must not reserve cards, got %d", len(cards))
		}
	})

	t.Run("missing_collectability_port", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-n20-port")
		f.svc.SetRechargeCollectability(nil)
		_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-n20-port", "buyer@example.com"))
		if !errors.Is(err, ErrRechargeUnavailable) {
			t.Fatalf("err=%v, want ErrRechargeUnavailable (port missing must fail closed)", err)
		}
		if n := f.countOrders(t); n != 0 {
			t.Fatalf("uncollectable checkout must not create orders, got %d", n)
		}
	})

	t.Run("site_currency_not_cny", func(t *testing.T) {
		repo := memorysettings.New()
		repo.Values[constants.SettingKeySiteConfig] = jsonmap.JSON{"currency": "USD"}
		f := newRechargeFixtureWithSettings(t, 15, nil, nil, settingsapp.NewService(repo))
		f.addInternalCard(t, "PLUS", "fp-n20-currency")
		_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-n20-currency", "buyer@example.com"))
		if !errors.Is(err, ErrRechargeUnavailable) {
			t.Fatalf("err=%v, want ErrRechargeUnavailable (site currency USD)", err)
		}
		if n := f.countOrders(t); n != 0 {
			t.Fatalf("non-CNY checkout must not create orders, got %d", n)
		}
		if cards := f.reservedCards(t); len(cards) != 0 {
			t.Fatalf("non-CNY checkout must not reserve cards, got %d", len(cards))
		}
	})
}

// limitRechargeCollectability 复现支付侧 RechargeAmountLimits 的真实语义：静态资格成立
// （返回上下限，零值表示不限），或整体不可收款（返回错误）。
type limitRechargeCollectability struct {
	minAmount decimal.Decimal
	maxAmount decimal.Decimal
	err       error
}

// RechargeAmountLimits 返回配置的上下限或不可收款错误。
func (l limitRechargeCollectability) RechargeAmountLimits() (decimal.Decimal, decimal.Decimal, error) {
	return l.minAmount, l.maxAmount, l.err
}

// TestRechargeCheckoutEnforcesChannelLimitOnFinalPrice 缺陷 N20 残留：
// 下单只按零值判静态资格，等于跳过限额——旧页面（价 100）在渠道上限调到 50 之后仍能占卡
// 落单，买家付款时才被 payment 侧拦下。限额必须按事务内最终价判，失败不留父子单与占位。
func TestRechargeCheckoutEnforcesChannelLimitOnFinalPrice(t *testing.T) {
	t.Run("above_limit_leaves_no_order_and_no_reserved_card", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-r08-limit")
		f.svc.SetRechargeCollectability(limitRechargeCollectability{maxAmount: decimal.NewFromInt(50)})

		_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-r08-limit", "buyer@example.com"))
		if !errors.Is(err, ErrRechargeUnavailable) {
			t.Fatalf("err=%v, want ErrRechargeUnavailable", err)
		}
		if n := f.countOrders(t); n != 0 {
			t.Fatalf("orders=%d, want 0", n)
		}
		if n := f.countTasks(t); n != 0 {
			t.Fatalf("tasks=%d, want 0", n)
		}
		if cards := f.reservedCards(t); len(cards) != 0 {
			t.Fatalf("reserved cards=%d, want 0", len(cards))
		}
	})

	t.Run("below_channel_minimum_also_rejected", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-r08-min")
		f.svc.SetRechargeCollectability(limitRechargeCollectability{minAmount: decimal.NewFromInt(500)})

		_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-r08-min", "buyer@example.com"))
		if !errors.Is(err, ErrRechargeUnavailable) {
			t.Fatalf("err=%v, want ErrRechargeUnavailable", err)
		}
		if cards := f.reservedCards(t); len(cards) != 0 {
			t.Fatalf("reserved cards=%d, want 0", len(cards))
		}
	})

	t.Run("within_limit_still_creates_order", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-r08-ok")
		f.svc.SetRechargeCollectability(limitRechargeCollectability{maxAmount: decimal.NewFromInt(200)})

		order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-r08-ok", "buyer@example.com"))
		if err != nil {
			t.Fatalf("create order failed: %v", err)
		}
		if order == nil {
			t.Fatal("order is nil")
		}
		if cards := f.reservedCards(t); len(cards) != 1 {
			t.Fatalf("reserved cards=%d, want 1", len(cards))
		}
	})

	t.Run("limits_unavailable_stops_before_reserving", func(t *testing.T) {
		f := newRechargeFixture(t, 15, nil, nil)
		f.addInternalCard(t, "PLUS", "fp-r08-nolimits")
		f.svc.SetRechargeCollectability(limitRechargeCollectability{err: errors.New("channel read failed")})

		_, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-r08-nolimits", "buyer@example.com"))
		if !errors.Is(err, ErrRechargeUnavailable) {
			t.Fatalf("err=%v, want ErrRechargeUnavailable", err)
		}
		if cards := f.reservedCards(t); len(cards) != 0 {
			t.Fatalf("reserved cards=%d, want 0", len(cards))
		}
	})
}

// TestRechargeCheckoutChecksLimitAgainstLockedPrice 缺陷 N20 残留（与 N13 的交集）：
// 限额必须按事务内锁后重读的最终价判。锁外读到 100（在 200 上限内），并发改价把锁后价
// 抬到 250 时仍按 100 放行，就是同一处"占卡后付款才被拦"的漏。
func TestRechargeCheckoutChecksLimitAgainstLockedPrice(t *testing.T) {
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-r08-locked")
	store := interleavedStore{
		Store: ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes"),
		skus: func(repo productcontract.SKURepository) productcontract.SKURepository {
			return &hookSKURepository{SKURepository: repo, afterLookup: func() {
				bound := f.skus["PLUS"]
				bound.PriceAmount = money.FromDecimal(decimal.NewFromInt(250))
				if err := repo.Update(&bound); err != nil {
					t.Fatalf("concurrent repricing failed: %v", err)
				}
			}}
		},
	}
	svc := NewOrderService(OrderServiceOptions{
		OrderStore:        store,
		ProductStore:      productgormstore.NewProductStore(f.db),
		ProductSKUStore:   productgormstore.NewSKUStore(f.db),
		PromotionRepo:     noopPromotionRepo{},
		Queue:             f.queue,
		ExpireMinutes:     15,
		RechargeProductID: f.product.ID,
	})
	svc.SetRechargeCollectability(limitRechargeCollectability{maxAmount: decimal.NewFromInt(200)})
	input := f.checkoutInput("", "req-r08-locked", "buyer@example.com")
	input.SKUID = strconv.FormatUint(uint64(f.skus["PLUS"].ID), 10)

	if _, err := svc.CreateRechargeOrder(input); !errors.Is(err, ErrRechargeUnavailable) {
		t.Fatalf("err=%v, want ErrRechargeUnavailable (locked price 250 above limit 200)", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("orders=%d, want 0", n)
	}
	if cards := f.reservedCards(t); len(cards) != 0 {
		t.Fatalf("reserved cards=%d, want 0", len(cards))
	}
}

// injectSecondTxStore 在订单服务的第 2 次事务（真正建单事务）开始前注入一笔并发待付单，
// 用来确定性复现"准备阶段快照之后又出现同联系方式新单"的竞态。
type injectSecondTxStore struct {
	ordercontract.Store
	calls    int
	onSecond func()
}

func (s *injectSecondTxStore) WithinTransaction(fn func(ordercontract.Transaction) error) error {
	s.calls++
	if s.calls == 2 && s.onSecond != nil {
		cb := s.onSecond
		s.onSecond = nil
		cb()
	}
	return s.Store.WithinTransaction(fn)
}

// TestRechargeCheckoutRetriesWhenConcurrentPendingOrderAppears 守住联系方式级替代的并发收敛：
// 准备阶段之后若另一请求抢先写入同联系方式+同浏览器的待付单，本请求必须回滚重读、
// 重新查证并取消该并发待付单，最终只保留最新一笔活动单与一张预占卡。
func TestRechargeCheckoutRetriesWhenConcurrentPendingOrderAppears(t *testing.T) {
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-race-plus")
	f.addInternalCard(t, "PRO5", "fp-race-pro5")
	seedSession(t, f.db, seedSessionRef2, "browser-digest-001")

	otherSvc := recheckTestService(t, f, nil, nil, 5)
	store := &injectSecondTxStore{Store: ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes")}
	store.onSecond = func() {
		input := f.checkoutInput("PRO5", "req-race-other", "buyer@example.com")
		input.SessionRef = seedSessionRef2
		if _, err := otherSvc.CreateRechargeOrder(input); err != nil {
			t.Fatalf("concurrent checkout failed: %v", err)
		}
	}
	svc := NewOrderService(OrderServiceOptions{
		OrderStore:          store,
		ProductStore:        productgormstore.NewProductStore(f.db),
		ProductSKUStore:     productgormstore.NewSKUStore(f.db),
		PromotionRepo:       noopPromotionRepo{},
		Queue:               f.queue,
		ExpireMinutes:       15,
		RechargeProductID:   f.product.ID,
		RecheckFailureLimit: 5,
	})
	svc.SetRechargeCollectability(allowRechargeCollectability{})

	latest, err := svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-race-mine", "buyer@example.com"))
	if err != nil {
		t.Fatalf("checkout should converge after retry, got %v", err)
	}
	var tasks []gptdomain.Task
	if err := f.db.Where("status = ?", gptdomain.StatusPendingPayment).Find(&tasks).Error; err != nil {
		t.Fatalf("list pending tasks failed: %v", err)
	}
	if len(tasks) != 1 || tasks[0].ParentOrderID == nil || *tasks[0].ParentOrderID != latest.ID {
		t.Fatalf("want exactly latest pending task, got %+v", tasks)
	}
	var parents []orderdomain.Order
	if err := f.db.Where("parent_id IS NULL AND status = ?", constants.OrderStatusPendingPayment).Find(&parents).Error; err != nil {
		t.Fatalf("list pending parents failed: %v", err)
	}
	if len(parents) != 1 || parents[0].ID != latest.ID {
		t.Fatalf("want exactly latest pending parent, got %+v", parents)
	}
	if cards := f.reservedCards(t); len(cards) != 1 {
		t.Fatalf("want one reserved card, got %d", len(cards))
	}
	if store.calls < 4 {
		t.Fatalf("expected retry (prepare + create twice), transaction calls=%d", store.calls)
	}
}

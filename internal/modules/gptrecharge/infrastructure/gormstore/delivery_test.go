package gormstore_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func setupDeliveryDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_delivery_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{},
		&orderdomain.Order{}, &orderdomain.OrderItem{},
		&fulfillmentdomain.Fulfillment{},
		&cardsecretdomain.Secret{},
	); err != nil {
		t.Fatalf("auto migrate delivery schema failed: %v", err)
	}
	return db
}

type deliveryFixture struct {
	parentID uint
	childID  uint
	skuID    uint
	task     *gptdomain.Task
	card     cardsecretdomain.Secret
}

func seedDeliveryScenario(t *testing.T, db *gorm.DB, upstreamUUID string, taskStatus gptdomain.Status, taskFrozen string) deliveryFixture {
	t.Helper()
	now := time.Now().UTC()
	skuID := uint(7001)

	parent := orderdomain.Order{
		OrderNo:          "P1001",
		UserID:           1,
		Status:           "paid",
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		BizType:          "gpt_recharge",
		PaidAt:           &now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(&parent).Error; err != nil {
		t.Fatalf("seed parent order failed: %v", err)
	}
	parentID := parent.ID

	child := orderdomain.Order{
		OrderNo:          "C1001",
		ParentID:         &parentID,
		UserID:           1,
		Status:           "paid",
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		BizType:          "gpt_recharge",
		PaidAt:           &now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(&child).Error; err != nil {
		t.Fatalf("seed child order failed: %v", err)
	}
	childID := child.ID

	item := orderdomain.OrderItem{
		OrderID:         childID,
		ProductID:       9001,
		SKUID:           skuID,
		TitleJSON:       jsonmap.JSON{"zh": "PLUS 会员"},
		Quantity:        1,
		UnitPrice:       money.FromDecimal(decimal.NewFromInt(100)),
		TotalPrice:      money.FromDecimal(decimal.NewFromInt(100)),
		FulfillmentType: "gpt_recharge",
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(&item).Error; err != nil {
		t.Fatalf("seed order item failed: %v", err)
	}

	card := cardsecretdomain.Secret{
		ProductID:   9001,
		SKUID:       skuID,
		Secret:      "sealed-ciphertext",
		Status:      cardsecretdomain.StatusReserved,
		OrderID:     &childID,
		Purpose:     cardsecretdomain.PurposeRecharge,
		Fingerprint: ptr("FP-1"),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := db.Create(&card).Error; err != nil {
		t.Fatalf("seed card failed: %v", err)
	}

	receipt := gptdomain.Receipt{
		Provider:           "epay",
		MerchantAccount:    "M-1",
		ChannelTradeNo:     "TRADE-1",
		GatewayOrderNo:     "GATE-1",
		OrderID:            &parentID,
		FulfillmentOrderID: &parentID,
		Amount:             money.FromDecimal(decimal.NewFromInt(100)),
		Currency:           "CNY",
		EvidenceSource:     "query_key_authenticated",
		ProofKind:          "query_key_authenticated",
		Disposition:        gptdomain.ReceiptDispositionAttributed,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := db.Create(&receipt).Error; err != nil {
		t.Fatalf("seed receipt failed: %v", err)
	}

	task := &gptdomain.Task{
		TenantID:      "test",
		RequestKey:    "RK-1",
		ChildOrderID:  childID,
		ParentOrderID: &parentID,
		Status:        taskStatus,
		AttemptNo:     0,
		UpstreamUUID:  ptr(upstreamUUID),
		BrowserDigest: "digest-1",
		FrozenReason:  taskFrozen,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	return deliveryFixture{
		parentID: parentID,
		childID:  childID,
		skuID:    skuID,
		task:     task,
		card:     card,
	}
}

func countFulfillments(t *testing.T, db *gorm.DB, orderID uint) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&fulfillmentdomain.Fulfillment{}).Where("order_id = ?", orderID).Count(&count).Error; err != nil {
		t.Fatalf("count fulfillments failed: %v", err)
	}
	return count
}

func reloadCard(t *testing.T, db *gorm.DB, cardID uint) cardsecretdomain.Secret {
	t.Helper()
	var card cardsecretdomain.Secret
	if err := db.First(&card, cardID).Error; err != nil {
		t.Fatalf("reload card failed: %v", err)
	}
	return card
}

func reloadTask(t *testing.T, db *gorm.DB, taskID uint) gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	if err := db.First(&task, taskID).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	return task
}

func TestRechargeDelivery(t *testing.T) {
	t.Run("settle_success_consumes_card_once_and_writes_single_delivery", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		store := gptgormstore.New(db, "")
		now := time.Now().UTC()
		result := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true, CardKey: "PLUS-1"}

		ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
		if err != nil || !ok {
			t.Fatalf("settle must succeed: ok=%v err=%v", ok, err)
		}

		task := reloadTask(t, db, fx.task.ID)
		if task.Status != gptdomain.StatusSucceeded {
			t.Fatalf("task status = %q, want succeeded", task.Status)
		}
		if countFulfillments(t, db, fx.childID) != 1 {
			t.Fatalf("fulfillment count must be exactly 1")
		}
		card := reloadCard(t, db, fx.card.ID)
		if card.Status != cardsecretdomain.StatusUsed {
			t.Fatalf("card status = %q, want used", card.Status)
		}

		var child, parent orderdomain.Order
		if err := db.First(&child, fx.childID).Error; err != nil {
			t.Fatalf("reload child failed: %v", err)
		}
		if err := db.First(&parent, fx.parentID).Error; err != nil {
			t.Fatalf("reload parent failed: %v", err)
		}
		if child.Status != "completed" {
			t.Fatalf("child status = %q, want completed", child.Status)
		}
		if parent.Status != "completed" {
			t.Fatalf("parent status = %q, want completed", parent.Status)
		}

		var events int64
		db.Model(&gptdomain.Event{}).Where("task_id = ?", fx.task.ID).Count(&events)
		if events != 1 {
			t.Fatalf("event count = %d, want 1", events)
		}
	})

	t.Run("repeat_settle_after_local_retry_consumes_and_delivers_once", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		store := gptgormstore.New(db, "")
		now := time.Now().UTC()
		result := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true, CardKey: "PLUS-1"}

		first, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
		if err != nil || !first {
			t.Fatalf("first settle must succeed: ok=%v err=%v", first, err)
		}

		// 本地提交故障后重查：上游再次返回成功，重复落账不得二次核销 / 二次交付。
		second, err := store.Settle(fx.task.ID, reloadTask(t, db, fx.task.ID).Version, fx.task.AttemptNo, result, now)
		if err != nil {
			t.Fatalf("repeat settle returned error: %v", err)
		}
		if second {
			t.Fatalf("repeat settle must be idempotent, second call returned true")
		}

		if countFulfillments(t, db, fx.childID) != 1 {
			t.Fatalf("fulfillment count must stay 1, got %d", countFulfillments(t, db, fx.childID))
		}
		card := reloadCard(t, db, fx.card.ID)
		if card.Status != cardsecretdomain.StatusUsed {
			t.Fatalf("card status = %q, want used", card.Status)
		}
	})

	t.Run("mismatched_upstream_uuid_is_rejected_without_release", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		store := gptgormstore.New(db, "")
		now := time.Now().UTC()
		// 未知 / 错配 UUID：绝不串单，证据不全不得落账。
		result := gptcontract.Result{UpstreamUUID: "UP-B", Status: "success", PaymentConfirmed: true}

		ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
		if err != nil || ok {
			t.Fatalf("mismatched uuid must be rejected: ok=%v err=%v", ok, err)
		}

		if countFulfillments(t, db, fx.childID) != 0 {
			t.Fatalf("no fulfillment must be written for mismatched uuid")
		}
		card := reloadCard(t, db, fx.card.ID)
		if card.Status != cardsecretdomain.StatusReserved {
			t.Fatalf("card status = %q, want reserved", card.Status)
		}
		task := reloadTask(t, db, fx.task.ID)
		if task.Status != gptdomain.StatusProcessing {
			t.Fatalf("task status = %q, want processing", task.Status)
		}
	})

	t.Run("needs_attention_moves_to_manual_review", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		store := gptgormstore.New(db, "")
		now := time.Now().UTC()

		ok, err := store.MarkReviewAfterQuery(fx.task.ID, fx.task.Version, fx.task.AttemptNo,
			"needs_attention", "merchant_query:UP-A", now)
		if err != nil || !ok {
			t.Fatalf("mark review must succeed: ok=%v err=%v", ok, err)
		}

		task := reloadTask(t, db, fx.task.ID)
		if task.Status != gptdomain.StatusManualReview {
			t.Fatalf("task status = %q, want manual_review", task.Status)
		}
		if task.FrozenReason == "" {
			t.Fatalf("manual review must record frozen reason")
		}
		if countFulfillments(t, db, fx.childID) != 0 {
			t.Fatalf("manual review must not write fulfillment")
		}
		card := reloadCard(t, db, fx.card.ID)
		if card.Status != cardsecretdomain.StatusReserved {
			t.Fatalf("card status = %q, want reserved", card.Status)
		}
	})

	t.Run("rebound_device_still_allows_settlement", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		// 安全换号后访问版本与浏览器摘要已变更；落账不绑定旧设备持有态。
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", fx.task.ID).
			Updates(map[string]any{"access_version": 3, "browser_digest": "digest-rebound"}).Error; err != nil {
			t.Fatalf("rebound task update failed: %v", err)
		}
		store := gptgormstore.New(db, "")
		now := time.Now().UTC()
		result := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true, CardKey: "PLUS-1"}

		ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
		if err != nil || !ok {
			t.Fatalf("settle after rebound must succeed: ok=%v err=%v", ok, err)
		}
		if countFulfillments(t, db, fx.childID) != 1 {
			t.Fatalf("fulfillment count must be 1")
		}
		if reloadCard(t, db, fx.card.ID).Status != cardsecretdomain.StatusUsed {
			t.Fatalf("card must be consumed")
		}
	})

	t.Run("refund_conflict_does_not_release_card", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusRefundPending, "")
		store := gptgormstore.New(db, "")
		now := time.Now().UTC()
		result := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true}

		ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
		if err != nil || ok {
			t.Fatalf("refund pending task must not settle: ok=%v err=%v", ok, err)
		}

		if countFulfillments(t, db, fx.childID) != 0 {
			t.Fatalf("refund conflict must not write fulfillment")
		}
		card := reloadCard(t, db, fx.card.ID)
		if card.Status != cardsecretdomain.StatusReserved {
			t.Fatalf("card status = %q, want reserved", card.Status)
		}
	})

	t.Run("refunded_parent_blocks_settlement_without_release", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		// 父单已退款而任务仍在途：退款互斥防线，拒绝落账、零交付、卡保持 reserved。
		if err := db.Model(&orderdomain.Order{}).Where("id = ?", fx.parentID).
			Update("status", constants.OrderStatusRefunded).Error; err != nil {
			t.Fatalf("refund parent order failed: %v", err)
		}
		store := gptgormstore.New(db, "")
		now := time.Now().UTC()
		result := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true, CardKey: "PLUS-1"}

		ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
		if err != nil || ok {
			t.Fatalf("refunded parent must not settle: ok=%v err=%v", ok, err)
		}
		if countFulfillments(t, db, fx.childID) != 0 {
			t.Fatalf("refunded parent must not write fulfillment")
		}
		if reloadCard(t, db, fx.card.ID).Status != cardsecretdomain.StatusReserved {
			t.Fatalf("card must stay reserved")
		}
	})

	t.Run("mark_review_rejects_stale_attempt", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		store := gptgormstore.New(db, "")
		now := time.Now().UTC()

		// 代次不符：CAS 不命中，任务保持在途、不写交付、卡保持 reserved。
		ok, err := store.MarkReviewAfterQuery(fx.task.ID, fx.task.Version, fx.task.AttemptNo+1,
			"stale", "merchant_query:UP-A", now)
		if err != nil || ok {
			t.Fatalf("stale attempt must not mark review: ok=%v err=%v", ok, err)
		}
		if got := reloadTask(t, db, fx.task.ID); got.Status != gptdomain.StatusProcessing {
			t.Fatalf("status = %q, want processing", got.Status)
		}
		if countFulfillments(t, db, fx.childID) != 0 {
			t.Fatalf("stale review must not write fulfillment")
		}
		if reloadCard(t, db, fx.card.ID).Status != cardsecretdomain.StatusReserved {
			t.Fatalf("card must stay reserved")
		}
	})

	t.Run("missing_attributed_receipt_is_rejected", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		// 实收为异常款（迟到 / 重复 / 金额差异），不得按成功落账。
		if err := db.Model(&gptdomain.Receipt{}).Where("order_id = ?", fx.parentID).
			Update("disposition", gptdomain.ReceiptDispositionException).Error; err != nil {
			t.Fatalf("flip receipt disposition failed: %v", err)
		}
		store := gptgormstore.New(db, "")
		now := time.Now().UTC()
		result := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true}

		ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
		if err != nil || ok {
			t.Fatalf("exception receipt must be rejected: ok=%v err=%v", ok, err)
		}
		if countFulfillments(t, db, fx.childID) != 0 {
			t.Fatalf("no fulfillment for exception receipt")
		}
		if reloadCard(t, db, fx.card.ID).Status != cardsecretdomain.StatusReserved {
			t.Fatalf("card must stay reserved")
		}
	})

	t.Run("existing_fulfillment_blocks_second_settlement", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		now := time.Now().UTC()
		existing := fulfillmentdomain.Fulfillment{
			OrderID:     fx.childID,
			Type:        "gpt_recharge",
			Status:      "delivered",
			DeliveredAt: &now,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := db.Create(&existing).Error; err != nil {
			t.Fatalf("seed existing fulfillment failed: %v", err)
		}

		store := gptgormstore.New(db, "")
		result := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true}
		ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
		if err != nil || ok {
			t.Fatalf("existing fulfillment must block settle: ok=%v err=%v", ok, err)
		}
		if countFulfillments(t, db, fx.childID) != 1 {
			t.Fatalf("fulfillment count must stay 1")
		}
		if reloadCard(t, db, fx.card.ID).Status != cardsecretdomain.StatusReserved {
			t.Fatalf("card must stay reserved")
		}
	})
}

func TestReviewSettlementAtomicity(t *testing.T) {
	db := setupDeliveryDB(t)
	fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
	store := gptgormstore.New(db, "")
	now := time.Now().UTC()
	result := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true, CardKey: "PLUS-1"}

	// Simulate a lost final compare-and-swap without relying on scheduling.
	if err := db.Exec("CREATE TRIGGER ignore_settle BEFORE UPDATE OF status ON gpt_recharge_tasks WHEN NEW.status = 'succeeded' BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
		t.Fatal(err)
	}
	ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
	task := reloadTask(t, db, fx.task.ID)
	card := reloadCard(t, db, fx.card.ID)
	n := countFulfillments(t, db, fx.childID)
	var parent orderdomain.Order
	if e := db.First(&parent, fx.parentID).Error; e != nil {
		t.Fatal(e)
	}
	if ok || n != 0 || card.Status == cardsecretdomain.StatusUsed || parent.Status == "completed" {
		t.Errorf("ok=%v err=%v task=%s card=%s deliveries=%d parent=%s", ok, err, task.Status, card.Status, n, parent.Status)
	}
}

// 隔离卡不得被交付核销：交付读卡必须用"可发"视角，占卡被隔离时既不写 fulfillment、
// 也不把卡核销成 used，卡保持 reserved 交人处置（缺陷 N14）。
func TestSettlementSkipsQuarantinedCard(t *testing.T) {
	db := setupDeliveryDB(t)
	fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
	if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", fx.card.ID).
		Update("quarantined_at", time.Now().UTC()).Error; err != nil {
		t.Fatalf("quarantine reserved card failed: %v", err)
	}
	store := gptgormstore.New(db, "")
	now := time.Now().UTC()
	result := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true}

	ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
	if err != nil {
		t.Fatalf("settle with quarantined card must not error: %v", err)
	}
	if ok {
		t.Fatal("quarantined card must not be settled as delivered")
	}
	if countFulfillments(t, db, fx.childID) != 0 {
		t.Fatal("quarantined card must not write fulfillment")
	}
	card := reloadCard(t, db, fx.card.ID)
	if card.Status != cardsecretdomain.StatusReserved {
		t.Fatalf("quarantined card status = %s, want reserved", card.Status)
	}
	if card.QuarantinedAt == nil {
		t.Fatal("quarantine marker must be preserved")
	}
}

// TestSettleRequiresAllSixConditions 钉住成功核销六条件：基线全满足才落账；逐条破坏
// 任一条件都必须不核销、不落交付、卡保持预占。⑤ 预留卡与交付卡一致由应用层
// poll.Settle 的卡密钥比对兜底（见 application/poll_test.go 的 card_key_mismatch 用例）。
func TestSettleRequiresAllSixConditions(t *testing.T) {
	now := time.Now().UTC()
	baseline := gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: true, CardKey: "PLUS-1"}

	t.Run("baseline_all_conditions_met", func(t *testing.T) {
		db := setupDeliveryDB(t)
		fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, "")
		store := gptgormstore.New(db, "")

		ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, baseline, now)
		if err != nil || !ok {
			t.Fatalf("settle must succeed: ok=%v err=%v", ok, err)
		}
		if got := reloadTask(t, db, fx.task.ID); got.Status != gptdomain.StatusSucceeded {
			t.Fatalf("task status = %q, want succeeded", got.Status)
		}
		if countFulfillments(t, db, fx.childID) != 1 {
			t.Fatal("baseline must write exactly one fulfillment")
		}
		if card := reloadCard(t, db, fx.card.ID); card.Status != cardsecretdomain.StatusUsed {
			t.Fatalf("card status = %q, want used", card.Status)
		}
	})

	mustNotSettle := func(name string, taskFrozen string, existingFulfillment bool, mutate func(t *testing.T, db *gorm.DB, fx deliveryFixture), result gptcontract.Result) {
		t.Run(name, func(t *testing.T) {
			db := setupDeliveryDB(t)
			fx := seedDeliveryScenario(t, db, "UP-A", gptdomain.StatusProcessing, taskFrozen)
			if mutate != nil {
				mutate(t, db, fx)
			}
			store := gptgormstore.New(db, "")

			ok, err := store.Settle(fx.task.ID, fx.task.Version, fx.task.AttemptNo, result, now)
			if err != nil {
				t.Fatalf("broken condition must not error: %v", err)
			}
			if ok {
				t.Fatal("condition broken must not settle")
			}
			var wantFulfillments int64
			if existingFulfillment {
				wantFulfillments = 1
			}
			if countFulfillments(t, db, fx.childID) != wantFulfillments {
				t.Fatalf("fulfillment count = %d, want %d", countFulfillments(t, db, fx.childID), wantFulfillments)
			}
			if card := reloadCard(t, db, fx.card.ID); card.Status != cardsecretdomain.StatusReserved {
				t.Fatalf("card status = %q, want reserved", card.Status)
			}
			if got := reloadTask(t, db, fx.task.ID); got.Status != gptdomain.StatusProcessing {
				t.Fatalf("task status = %q, want processing", got.Status)
			}
		})
	}

	// ① 收款未归属（异常款 / 迟到款不算实收）。
	mustNotSettle("receipt_not_attributed", "", false, func(t *testing.T, db *gorm.DB, fx deliveryFixture) {
		if err := db.Model(&gptdomain.Receipt{}).Where("fulfillment_order_id = ?", fx.parentID).
			Updates(map[string]any{"disposition": gptdomain.ReceiptDispositionException}).Error; err != nil {
			t.Fatalf("mutate receipt: %v", err)
		}
	}, baseline)

	// ② 上游订单归属与本次尝试不一致。
	mustNotSettle("upstream_uuid_mismatch", "", false, nil,
		gptcontract.Result{UpstreamUUID: "UP-B", Status: "success", PaymentConfirmed: true})

	// ③ 上游状态不是 success。
	mustNotSettle("status_not_success", "", false, nil,
		gptcontract.Result{UpstreamUUID: "UP-A", Status: "failed", PaymentConfirmed: true})

	// ④ 上游支付未确认。
	mustNotSettle("payment_not_confirmed", "", false, nil,
		gptcontract.Result{UpstreamUUID: "UP-A", Status: "success", PaymentConfirmed: false})

	// ⑥a 父单已退款。
	mustNotSettle("parent_refunded", "", false, func(t *testing.T, db *gorm.DB, fx deliveryFixture) {
		if err := db.Model(&orderdomain.Order{}).Where("id = ?", fx.parentID).
			Updates(map[string]any{"status": constants.OrderStatusRefunded}).Error; err != nil {
			t.Fatalf("mutate parent: %v", err)
		}
	}, baseline)

	// ⑥b 任务已冻结。
	mustNotSettle("task_frozen", "result_conflict", false, nil, baseline)

	// ⑥c 已存在重复交付记录。
	mustNotSettle("duplicate_fulfillment", "", true, func(t *testing.T, db *gorm.DB, fx deliveryFixture) {
		existing := fulfillmentdomain.Fulfillment{
			OrderID:     fx.childID,
			Type:        constants.FulfillmentTypeGPTRecharge,
			Status:      constants.FulfillmentStatusDelivered,
			Payload:     "prior delivery",
			DeliveredAt: &now,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := db.Create(&existing).Error; err != nil {
			t.Fatalf("seed existing fulfillment: %v", err)
		}
	}, baseline)

	// ⑤ 预留卡与本子单不一致：子单上挂了两张可发预留卡，身份不唯一，不得核销。
	mustNotSettle("reserved_card_not_unique", "", false, func(t *testing.T, db *gorm.DB, fx deliveryFixture) {
		second := cardsecretdomain.Secret{
			ProductID:   9001,
			SKUID:       fx.skuID,
			Secret:      "sealed-ciphertext-2",
			Status:      cardsecretdomain.StatusReserved,
			OrderID:     &fx.childID,
			Purpose:     cardsecretdomain.PurposeRecharge,
			Fingerprint: ptr("FP-2"),
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := db.Create(&second).Error; err != nil {
			t.Fatalf("seed second reserved card: %v", err)
		}
	}, baseline)

	// ⑤ 预留卡绑在别的子单上（SKU 一致但身份不符），不得核销。
	mustNotSettle("reserved_card_bound_other_order", "", false, func(t *testing.T, db *gorm.DB, fx deliveryFixture) {
		if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", fx.card.ID).
			Update("order_id", fx.parentID).Error; err != nil {
			t.Fatalf("rebind reserved card to parent: %v", err)
		}
	}, baseline)

	// ⑥d 收款行存在在途退款认领（refund_pending），退款互斥，不得核销。
	mustNotSettle("receipt_inflight_refund", "", false, func(t *testing.T, db *gorm.DB, fx deliveryFixture) {
		requestNo := "RFD-1"
		if err := db.Model(&gptdomain.Receipt{}).Where("fulfillment_order_id = ?", fx.parentID).
			Update("refund_request_no", requestNo).Error; err != nil {
			t.Fatalf("mark receipt inflight refund: %v", err)
		}
	}, baseline)
}

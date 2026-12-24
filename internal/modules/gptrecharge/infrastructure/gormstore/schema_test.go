package gormstore_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func setupRechargeSchemaDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_recharge_schema_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&domain.Task{}, &domain.Receipt{}, &domain.Event{}); err != nil {
		t.Fatalf("auto migrate recharge schema failed: %v", err)
	}
	return db
}

func ptr[T any](v T) *T { return &v }

func TestRechargeSchema(t *testing.T) {
	db := setupRechargeSchemaDB(t)

	t.Run("migration_idempotent_and_tables_readable", func(t *testing.T) {
		if err := db.AutoMigrate(&domain.Task{}, &domain.Receipt{}, &domain.Event{}); err != nil {
			t.Fatalf("first AutoMigrate failed: %v", err)
		}
		if err := db.AutoMigrate(&domain.Task{}, &domain.Receipt{}, &domain.Event{}); err != nil {
			t.Fatalf("second AutoMigrate must be idempotent: %v", err)
		}
		for _, table := range []string{"gpt_recharge_tasks", "gpt_recharge_receipts", "gpt_recharge_events"} {
			if !db.Migrator().HasTable(table) {
				t.Fatalf("expected table %s to exist after migration", table)
			}
			var count int64
			if err := db.Table(table).Count(&count).Error; err != nil {
				t.Fatalf("read table %s failed: %v", table, err)
			}
			if count != 0 {
				t.Fatalf("table %s should start empty, got %d rows", table, count)
			}
		}
	})

	t.Run("receipt_provider_merchant_trade_unique_payment_id_reusable", func(t *testing.T) {
		first := domain.Receipt{
			Provider:           "epay",
			MerchantAccount:    "merchant-001",
			ChannelTradeNo:     "trade-001",
			GatewayOrderNo:     "gw-001",
			PaymentID:          ptr[uint](1001),
			FulfillmentOrderID: ptr[uint](901),
			Amount:             money.FromDecimal(decimal.NewFromInt(100)),
			Currency:           "CNY",
			EvidenceSource:     "callback",
			Disposition:        "attributed",
		}
		if err := db.Create(&first).Error; err != nil {
			t.Fatalf("create first receipt failed: %v", err)
		}

		duplicate := first
		duplicate.ID = 0
		if err := db.Create(&duplicate).Error; err == nil {
			t.Fatal("duplicate provider/merchant/trade_no must violate the unique constraint")
		}

		// 不同交易号指向同一 payment_id 允许保留两行，互不覆盖。
		second := domain.Receipt{
			Provider:        "epay",
			MerchantAccount: "merchant-001",
			ChannelTradeNo:  "trade-002",
			PaymentID:       ptr[uint](1001),
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
		}
		if err := db.Create(&second).Error; err != nil {
			t.Fatalf("second receipt with another trade_no on same payment_id must be allowed: %v", err)
		}
		var paymentReceipts int64
		if err := db.Model(&domain.Receipt{}).Where("payment_id = ?", 1001).Count(&paymentReceipts).Error; err != nil {
			t.Fatalf("count receipts by payment_id failed: %v", err)
		}
		if paymentReceipts != 2 {
			t.Fatalf("expected 2 receipts for payment_id 1001, got %d", paymentReceipts)
		}

		// 同一父单第二次归属必须冲突；未归属（NULL）的收款行可多行并存。
		reassign := domain.Receipt{
			Provider:           "epay",
			MerchantAccount:    "merchant-001",
			ChannelTradeNo:     "trade-003",
			FulfillmentOrderID: ptr[uint](901),
			Amount:             money.FromDecimal(decimal.NewFromInt(100)),
			Currency:           "CNY",
		}
		if err := db.Create(&reassign).Error; err == nil {
			t.Fatal("second receipt attributed to the same parent order must violate fulfillment_order_id unique constraint")
		}
		unattached := domain.Receipt{
			Provider:        "epay",
			MerchantAccount: "merchant-001",
			ChannelTradeNo:  "trade-004",
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
		}
		if err := db.Create(&unattached).Error; err != nil {
			t.Fatalf("receipt without fulfillment_order_id (NULL) must be allowed: %v", err)
		}
	})

	t.Run("task_unique_child_order_request_key_upstream_uuid_pending_slot", func(t *testing.T) {
		first := domain.Task{
			TenantID:     "main",
			ChildOrderID: 2001,
			RequestKey:   "req-001",
			Status:       domain.StatusPendingPayment,
			AttemptNo:    0,
			PendingSlot:  ptr("slot-001"),
			UpstreamUUID: ptr("uuid-001"),
			Version:      0,
		}
		if err := db.Create(&first).Error; err != nil {
			t.Fatalf("create first task failed: %v", err)
		}

		dupChild := first
		dupChild.ID = 0
		dupChild.RequestKey = "req-002"
		if err := db.Create(&dupChild).Error; err == nil {
			t.Fatal("duplicate child_order_id must violate the unique constraint")
		}

		dupRequest := domain.Task{
			TenantID:     "main",
			ChildOrderID: 2002,
			RequestKey:   "req-001",
			Status:       domain.StatusPendingPayment,
			Version:      0,
		}
		if err := db.Create(&dupRequest).Error; err == nil {
			t.Fatal("same tenant + request_key must violate the unique constraint")
		}

		dupUUID := domain.Task{
			TenantID:     "main",
			ChildOrderID: 2003,
			RequestKey:   "req-003",
			Status:       domain.StatusPendingPayment,
			UpstreamUUID: ptr("uuid-001"),
			Version:      0,
		}
		if err := db.Create(&dupUUID).Error; err == nil {
			t.Fatal("duplicate non-null upstream_uuid must violate the unique constraint")
		}

		dupSlot := domain.Task{
			TenantID:     "main",
			ChildOrderID: 2004,
			RequestKey:   "req-004",
			Status:       domain.StatusPendingPayment,
			PendingSlot:  ptr("slot-001"),
			Version:      0,
		}
		if err := db.Create(&dupSlot).Error; err == nil {
			t.Fatal("duplicate pending_slot must violate the unique constraint")
		}

		nullSlot := domain.Task{
			TenantID:     "main",
			ChildOrderID: 2005,
			RequestKey:   "req-005",
			Status:       domain.StatusPendingPayment,
			Version:      0,
		}
		if err := db.Create(&nullSlot).Error; err != nil {
			t.Fatalf("task without pending_slot (NULL) must be allowed: %v", err)
		}
	})

	t.Run("state_machine_allows_only_design_transitions", func(t *testing.T) {
		allowed := []struct{ from, to domain.Status }{
			{domain.StatusPendingPayment, domain.StatusAwaitingAuth},
			{domain.StatusPendingPayment, domain.StatusClosed},
			{domain.StatusAwaitingAuth, domain.StatusQueued},
			{domain.StatusAwaitingAuth, domain.StatusRefundPending},
			{domain.StatusQueued, domain.StatusSubmitting},
			{domain.StatusQueued, domain.StatusAwaitingAuth},
			{domain.StatusSubmitting, domain.StatusProcessing},
			{domain.StatusProcessing, domain.StatusVerification},
			{domain.StatusVerification, domain.StatusSucceeded},
			{domain.StatusRefundPending, domain.StatusClosed},
		}
		for _, tc := range allowed {
			if !domain.CanTransition(tc.from, tc.to) {
				t.Errorf("expected transition %s -> %s to be allowed", tc.from, tc.to)
			}
		}

		rejected := []struct{ from, to domain.Status }{
			{domain.StatusClosed, domain.StatusQueued},
			{domain.StatusSucceeded, domain.StatusQueued},
			{domain.StatusQueued, domain.StatusSucceeded},
			{domain.StatusAwaitingAuth, domain.StatusProcessing},
			{domain.StatusClosed, domain.StatusAwaitingAuth},
			{domain.StatusSucceeded, domain.StatusClosed},
		}
		for _, tc := range rejected {
			if domain.CanTransition(tc.from, tc.to) {
				t.Errorf("transition %s -> %s must be rejected", tc.from, tc.to)
			}
		}
	})

	t.Run("claim_version_conditional_updates_and_appends_event_in_tx", func(t *testing.T) {
		task := domain.Task{
			TenantID:     "main",
			ChildOrderID: 2101,
			RequestKey:   "req-claim-001",
			Status:       domain.StatusPendingPayment,
			AttemptNo:    0,
			Version:      0,
		}
		if err := db.Create(&task).Error; err != nil {
			t.Fatalf("create claim source task failed: %v", err)
		}

		store := gormstore.New(db)
		now := time.Now().UTC()

		ok, err := store.Claim(task.ID, 0, domain.StatusPendingPayment, domain.StatusAwaitingAuth, now)
		if err != nil {
			t.Fatalf("claim valid transition returned error: %v", err)
		}
		if !ok {
			t.Fatal("claim must win the version-conditional update")
		}

		var reloaded domain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload claimed task failed: %v", err)
		}
		if reloaded.Status != domain.StatusAwaitingAuth {
			t.Fatalf("status = %s, want %s", reloaded.Status, domain.StatusAwaitingAuth)
		}
		if reloaded.Version != 1 {
			t.Fatalf("version = %d, want 1", reloaded.Version)
		}

		var events []domain.Event
		if err := db.Where("task_id = ?", task.ID).Order("id ASC").Find(&events).Error; err != nil {
			t.Fatalf("load claim events failed: %v", err)
		}
		if len(events) != 1 {
			t.Fatalf("expected 1 event appended in the claim transaction, got %d", len(events))
		}
		if events[0].FromStatus != domain.StatusPendingPayment || events[0].ToStatus != domain.StatusAwaitingAuth {
			t.Fatalf("event statuses = %s -> %s, want pending_payment -> awaiting_auth", events[0].FromStatus, events[0].ToStatus)
		}
		if !events[0].At.Equal(now) {
			t.Fatalf("event time = %v, want %v", events[0].At, now)
		}

		// 旧版本号竞争失败：不更新状态、不追加事件。
		stale, err := store.Claim(task.ID, 0, domain.StatusAwaitingAuth, domain.StatusQueued, now)
		if err != nil {
			t.Fatalf("stale version claim returned error: %v", err)
		}
		if stale {
			t.Fatal("stale version must lose the conditional update")
		}
		var staleEvents int64
		if err := db.Model(&domain.Event{}).Where("task_id = ?", task.ID).Count(&staleEvents).Error; err != nil {
			t.Fatalf("count events after stale claim failed: %v", err)
		}
		if staleEvents != 1 {
			t.Fatalf("stale claim must not append an event, total events = %d", staleEvents)
		}

		// 当前状态不匹配：条件更新失败。
		wrongFrom, err := store.Claim(task.ID, 1, domain.StatusPendingPayment, domain.StatusQueued, now)
		if err != nil {
			t.Fatalf("wrong from-status claim returned error: %v", err)
		}
		if wrongFrom {
			t.Fatal("mismatched from-status must lose the conditional update")
		}

		// 状态机未允许的迁移直接拒绝，不触碰数据库。
		invalid, err := store.Claim(task.ID, 1, domain.StatusAwaitingAuth, domain.StatusSucceeded, now)
		if err != nil {
			t.Fatalf("invalid transition claim returned error: %v", err)
		}
		if invalid {
			t.Fatal("invalid transition must be rejected by the state machine")
		}

		// 持有正确版本后继续推进。
		next, err := store.Claim(task.ID, 1, domain.StatusAwaitingAuth, domain.StatusQueued, now)
		if err != nil {
			t.Fatalf("second valid claim returned error: %v", err)
		}
		if !next {
			t.Fatal("second valid claim must win")
		}
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload after second claim failed: %v", err)
		}
		if reloaded.Status != domain.StatusQueued || reloaded.Version != 2 {
			t.Fatalf("status = %s version = %d, want queued/2", reloaded.Status, reloaded.Version)
		}
	})
}

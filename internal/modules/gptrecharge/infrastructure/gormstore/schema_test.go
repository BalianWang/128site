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

		// 渠道退款流水号唯一；未登记退款号（NULL）的收款行可多行并存。
		refunded := domain.Receipt{
			Provider:        "epay",
			MerchantAccount: "merchant-001",
			ChannelTradeNo:  "trade-005",
			ChannelRefundNo: ptr("refund-001"),
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
		}
		if err := db.Create(&refunded).Error; err != nil {
			t.Fatalf("create refunded receipt failed: %v", err)
		}
		dupRefund := domain.Receipt{
			Provider:        "epay",
			MerchantAccount: "merchant-001",
			ChannelTradeNo:  "trade-006",
			ChannelRefundNo: ptr("refund-001"),
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
		}
		if err := db.Create(&dupRefund).Error; err == nil {
			t.Fatal("duplicate channel_refund_no must violate the unique constraint")
		}
		noRefundNo := domain.Receipt{
			Provider:        "epay",
			MerchantAccount: "merchant-001",
			ChannelTradeNo:  "trade-007",
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
		}
		if err := db.Create(&noRefundNo).Error; err != nil {
			t.Fatalf("receipt without channel_refund_no (NULL) must be allowed: %v", err)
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

		// 商户内幂等键组合唯一；不同商户或不同键允许并存，两个 NULL 幂等键也可并存。
		idemTask := domain.Task{
			TenantID:       "main",
			ChildOrderID:   2006,
			RequestKey:     "req-006",
			Status:         domain.StatusPendingPayment,
			MerchantID:     ptr[uint](7),
			IdempotencyKey: ptr("idem-001"),
			Version:        0,
		}
		if err := db.Create(&idemTask).Error; err != nil {
			t.Fatalf("create idempotent task failed: %v", err)
		}
		dupIdem := domain.Task{
			TenantID:       "main",
			ChildOrderID:   2007,
			RequestKey:     "req-007",
			Status:         domain.StatusPendingPayment,
			MerchantID:     ptr[uint](7),
			IdempotencyKey: ptr("idem-001"),
			Version:        0,
		}
		if err := db.Create(&dupIdem).Error; err == nil {
			t.Fatal("same merchant_id + idempotency_key must violate the composite unique constraint")
		}
		otherMerchant := domain.Task{
			TenantID:       "main",
			ChildOrderID:   2008,
			RequestKey:     "req-008",
			Status:         domain.StatusPendingPayment,
			MerchantID:     ptr[uint](8),
			IdempotencyKey: ptr("idem-001"),
			Version:        0,
		}
		if err := db.Create(&otherMerchant).Error; err != nil {
			t.Fatalf("same idempotency_key on another merchant must be allowed: %v", err)
		}
		otherKey := domain.Task{
			TenantID:       "main",
			ChildOrderID:   2009,
			RequestKey:     "req-009",
			Status:         domain.StatusPendingPayment,
			MerchantID:     ptr[uint](7),
			IdempotencyKey: ptr("idem-002"),
			Version:        0,
		}
		if err := db.Create(&otherKey).Error; err != nil {
			t.Fatalf("another idempotency_key on the same merchant must be allowed: %v", err)
		}
		nullIdemOne := domain.Task{
			TenantID:     "main",
			ChildOrderID: 2010,
			RequestKey:   "req-010",
			Status:       domain.StatusPendingPayment,
			Version:      0,
		}
		if err := db.Create(&nullIdemOne).Error; err != nil {
			t.Fatalf("task without idempotency_key (NULL) must be allowed: %v", err)
		}
		nullIdemTwo := domain.Task{
			TenantID:     "main",
			ChildOrderID: 2011,
			RequestKey:   "req-011",
			Status:       domain.StatusPendingPayment,
			Version:      0,
		}
		if err := db.Create(&nullIdemTwo).Error; err != nil {
			t.Fatalf("second task without idempotency_key (NULL) must coexist: %v", err)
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
			{domain.StatusAwaitingAuth, domain.StatusAwaitingAuth},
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
			{domain.StatusQueued, domain.StatusManualReview},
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

	t.Run("claim_event_write_failure_rolls_back_whole_transaction", func(t *testing.T) {
		task := domain.Task{
			TenantID:     "main",
			ChildOrderID: 2201,
			RequestKey:   "req-rollback-001",
			Status:       domain.StatusPendingPayment,
			AttemptNo:    0,
			Version:      0,
		}
		if err := db.Create(&task).Error; err != nil {
			t.Fatalf("create rollback source task failed: %v", err)
		}

		// 触发器拒绝事件表写入，模拟事件追加必然失败的会话。
		if err := db.Exec(
			"CREATE TRIGGER reject_gpt_event_insert BEFORE INSERT ON gpt_recharge_events " +
				"BEGIN SELECT RAISE(ABORT, 'injected event write failure'); END",
		).Error; err != nil {
			t.Fatalf("create failure-injection trigger: %v", err)
		}

		store := gormstore.New(db)
		now := time.Now().UTC()
		ok, err := store.Claim(task.ID, 0, domain.StatusPendingPayment, domain.StatusAwaitingAuth, now)
		if err == nil {
			t.Fatal("expected event write failure to propagate as an error")
		}
		if ok {
			t.Fatal("failed claim must not report winner")
		}

		var reloaded domain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload rollback task failed: %v", err)
		}
		if reloaded.Status != domain.StatusPendingPayment || reloaded.Version != 0 {
			t.Fatalf("task must roll back to pending_payment/0, got %s/%d", reloaded.Status, reloaded.Version)
		}
		var eventCount int64
		if err := db.Model(&domain.Event{}).Where("task_id = ?", task.ID).Count(&eventCount).Error; err != nil {
			t.Fatalf("count events after failed claim failed: %v", err)
		}
		if eventCount != 0 {
			t.Fatalf("failed claim must not persist an event, got %d", eventCount)
		}
	})

	t.Run("claim_missing_task_returns_false_without_error", func(t *testing.T) {
		store := gormstore.New(db)
		now := time.Now().UTC()
		ok, err := store.Claim(999999, 0, domain.StatusPendingPayment, domain.StatusAwaitingAuth, now)
		if err != nil {
			t.Fatalf("missing task claim must not return error: %v", err)
		}
		if ok {
			t.Fatal("missing task claim must not report winner")
		}
	})

	t.Run("consume_challenge_queue_race_lost_rolls_back_challenge", func(t *testing.T) {
		now := time.Now().UTC()
		expires := now.Add(10 * time.Minute)
		digest := "challenge-digest-race-001"
		targetDigest := "target-digest-race-001"
		task := domain.Task{
			TenantID:           "main",
			ChildOrderID:       2301,
			RequestKey:         "req-challenge-race-001",
			Status:             domain.StatusAwaitingAuth,
			AttemptNo:          0,
			Version:            0,
			BrowserDigest:      "browser-race-A",
			ChallengeDigest:    ptr(digest),
			ChallengeExpiresAt: &expires,
			TargetDigest:       ptr(targetDigest),
			TargetAccountID:    ptr("account-A"),
			GrantExpiresAt:     &expires,
		}
		if err := db.Create(&task).Error; err != nil {
			t.Fatalf("create challenge source task failed: %v", err)
		}

		// 模拟并发竞争：领取步骤把状态改为 queued 的 CAS 未命中（触发器在该步中止写库，
		// 等价于第二语句影响行数为 0），事务必须整体回滚，挑战保留可用。
		if err := db.Exec(
			"CREATE TRIGGER reject_gpt_queue_update BEFORE UPDATE ON gpt_recharge_tasks " +
				"WHEN NEW.status = 'queued' BEGIN SELECT RAISE(ABORT, 'injected queue race lost'); END",
		).Error; err != nil {
			t.Fatalf("create race-lost injection trigger: %v", err)
		}

		store := gormstore.New(db)
		ok, err := store.ConsumeChallengeAndQueue(task.ID, 0, digest, targetDigest, now)
		if err == nil {
			t.Fatal("expected race-lost error when queue CAS misses")
		}
		if ok {
			t.Fatal("lost CAS must not report winner")
		}

		var reloaded domain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload rollback task failed: %v", err)
		}
		if reloaded.Status != domain.StatusAwaitingAuth {
			t.Fatalf("status = %s, want awaiting_auth", reloaded.Status)
		}
		if reloaded.Version != 0 {
			t.Fatalf("version = %d, want 0", reloaded.Version)
		}
		if reloaded.ChallengeDigest == nil || *reloaded.ChallengeDigest != digest {
			t.Fatalf("challenge digest must survive rollback: %+v", reloaded.ChallengeDigest)
		}
		if reloaded.ChallengeExpiresAt == nil {
			t.Fatal("challenge expiry must survive rollback")
		}
		var eventCount int64
		if err := db.Model(&domain.Event{}).Where("task_id = ?", task.ID).Count(&eventCount).Error; err != nil {
			t.Fatalf("count events after race lost failed: %v", err)
		}
		if eventCount != 0 {
			t.Fatalf("rolled-back claim must not append an event, got %d", eventCount)
		}
	})
}

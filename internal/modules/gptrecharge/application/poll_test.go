package application_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupPollDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_poll_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sqlDB failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

type fakePollMerchant struct {
	results []gptcontract.Result
	err     error
	queried []string
}

func (f *fakePollMerchant) VerifyGrant(_ context.Context, _ string) (gptcontract.Grant, error) {
	return gptcontract.Grant{}, gptcontract.ErrMerchantGrantNotConfigured
}

func (f *fakePollMerchant) Create(_ context.Context, _ gptcontract.CreateInput) (gptcontract.Accepted, error) {
	return gptcontract.Accepted{}, nil
}

func (f *fakePollMerchant) Query(_ context.Context, ids []string) ([]gptcontract.Result, error) {
	f.queried = ids
	return f.results, f.err
}

type fakePollCards struct {
	card gptcontract.ReservedCard
	err  error
}

func (f *fakePollCards) ReservedRechargeCard(uint) (gptcontract.ReservedCard, error) {
	return f.card, f.err
}

type fakePollGate struct {
	enabled bool
	slot    bool
	takeN   int
}

func (g *fakePollGate) SubmissionAllowed() bool { return g.enabled }

func (g *fakePollGate) TakeMerchantSlot(_ context.Context, _ string) (bool, error) {
	g.takeN++
	return g.slot, nil
}

func (g *fakePollGate) ReleaseMerchantSlot(_ context.Context) {}

type fakePollAlerts struct {
	kinds []string
}

func (f *fakePollAlerts) AlertRecharge(kind string, _ uint, _ int, _ string) {
	f.kinds = append(f.kinds, kind)
}

// has 判断是否上报过指定类型；批级异常（无任务归属）也走同一告警通道。
func (f *fakePollAlerts) has(kind string) bool {
	for _, k := range f.kinds {
		if k == kind {
			return true
		}
	}
	return false
}

func seedPollTask(t *testing.T, db *gorm.DB, status gptdomain.Status, upstreamUUID string) *gptdomain.Task {
	t.Helper()
	task := &gptdomain.Task{
		TenantID:      "test",
		RequestKey:    "RK-POLL-1",
		ChildOrderID:  1,
		Status:        status,
		AttemptNo:     0,
		BrowserDigest: "digest-1",
	}
	if upstreamUUID != "" {
		task.UpstreamUUID = &upstreamUUID
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	return task
}

func newPollService(db *gorm.DB, merchant gptcontract.Merchant, cards gptcontract.RechargeCardSource) *gptapplication.PollService {
	alerts := &fakePollAlerts{}
	return gptapplication.NewPollService(gptapplication.PollOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: merchant,
		Cards:    cards,
		Gate:     &fakePollGate{enabled: true, slot: true},
		Alerts:   alerts,
	})
}

func reloadPollTask(t *testing.T, db *gorm.DB, id uint) gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	if err := db.First(&task, id).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	return task
}

func TestRechargePollDispatch(t *testing.T) {
	t.Run("pending_verification_needs_attention_marks_review", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:      "UP-A",
			Status:            gptcontract.MerchantStatusPendingVerification,
			VerificationState: "needs_attention",
		}}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusManualReview {
			t.Fatalf("status = %q, want manual_review", got.Status)
		}
		if len(merchant.queried) != 1 || merchant.queried[0] != "UP-A" {
			t.Fatalf("queried uuids = %v", merchant.queried)
		}
	})

	t.Run("failed_result_marks_review", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusVerification, "UP-A")
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:  "UP-A",
			Status:        gptcontract.MerchantStatusFailed,
			FailureReason: "provider rejected",
		}}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		if got := reloadPollTask(t, db, task.ID); got.Status != gptdomain.StatusManualReview {
			t.Fatalf("status = %q, want manual_review", got.Status)
		}
	})

	t.Run("unknown_status_marks_review", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID: "UP-A",
			Status:       "teleported",
		}}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		if got := reloadPollTask(t, db, task.ID); got.Status != gptdomain.StatusManualReview {
			t.Fatalf("status = %q, want manual_review", got.Status)
		}
	})

	t.Run("pending_result_keeps_polling", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID: "UP-A",
			Status:       gptcontract.MerchantStatusProcessing,
		}}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusProcessing {
			t.Fatalf("status = %q, want processing", got.Status)
		}
	})

	t.Run("missing_result_is_noop", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{results: nil}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		if got := reloadPollTask(t, db, task.ID); got.Status != gptdomain.StatusProcessing {
			t.Fatalf("status = %q, want processing", got.Status)
		}
	})

	t.Run("stale_attempt_rejected", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{}
		svc := newPollService(db, merchant, &fakePollCards{})

		err := svc.Poll(context.Background(), task.ID, 1)
		if !errors.Is(err, gptapplication.ErrStaleAttempt) {
			t.Fatalf("err = %v, want ErrStaleAttempt", err)
		}
	})

	t.Run("mismatched_uuid_result_is_ignored", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		// 未知 / 他人 UUID 回包不得匹配到本任务。
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:     "UP-B",
			Status:           gptcontract.MerchantStatusSuccess,
			PaymentConfirmed: true,
		}}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		if got := reloadPollTask(t, db, task.ID); got.Status != gptdomain.StatusProcessing {
			t.Fatalf("status = %q, want processing", got.Status)
		}
	})

	t.Run("card_key_mismatch_marks_review", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:     "UP-A",
			Status:           gptcontract.MerchantStatusSuccess,
			PaymentConfirmed: true,
			CardKey:          "OTHER-KEY",
		}}}
		cards := &fakePollCards{card: gptcontract.ReservedCard{CardID: 9, SKUID: 7, CardKey: "RESERVED-KEY"}}
		svc := newPollService(db, merchant, cards)

		err := svc.Poll(context.Background(), task.ID, 0)
		if !errors.Is(err, gptapplication.ErrSettleEvidenceMismatch) {
			t.Fatalf("err = %v, want ErrSettleEvidenceMismatch", err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusManualReview {
			t.Fatalf("status = %q, want manual_review", got.Status)
		}
	})

	t.Run("success_unconfirmed_marks_review", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		// success 但支付未确认：不得落账、不退款、不重复充值，转人工。
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:     "UP-A",
			Status:           gptcontract.MerchantStatusSuccess,
			PaymentConfirmed: false,
		}}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusManualReview {
			t.Fatalf("status = %q, want manual_review", got.Status)
		}
		if got.Reason == "" {
			t.Fatal("manual review must record reason success_unconfirmed")
		}
	})

	t.Run("checking_result_keeps_polling", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		// checking 属后台持续核验，延迟继续查询，不转人工。
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID: "UP-A",
			Status:       gptcontract.MerchantStatusChecking,
		}}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusProcessing {
			t.Fatalf("status = %q, want processing (continue polling)", got.Status)
		}
	})

	t.Run("card_key_missing_marks_review", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		// 回包缺卡密钥：证据不足，转人工，不落账。
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:     "UP-A",
			Status:           gptcontract.MerchantStatusSuccess,
			PaymentConfirmed: true,
			CardKey:          "",
		}}}
		cards := &fakePollCards{card: gptcontract.ReservedCard{CardID: 9, SKUID: 7, CardKey: "RESERVED-KEY"}}
		svc := newPollService(db, merchant, cards)

		err := svc.Poll(context.Background(), task.ID, 0)
		if !errors.Is(err, gptapplication.ErrSettleEvidenceMismatch) {
			t.Fatalf("err = %v, want ErrSettleEvidenceMismatch", err)
		}
		if got := reloadPollTask(t, db, task.ID); got.Status != gptdomain.StatusManualReview {
			t.Fatalf("status = %q, want manual_review", got.Status)
		}
	})

	t.Run("missing_gate_rejects_outbound_fail_closed", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{}
		// 闸门缺失按 fail-closed 拒绝外呼，与 Submit 口径一致；不得回退到无额度查询。
		svc := gptapplication.NewPollService(gptapplication.PollOptions{
			Store:    gptgormstore.New(db, testSubmitSecret),
			Merchant: merchant,
			Cards:    &fakePollCards{},
			Gate:     nil,
		})

		err := svc.Poll(context.Background(), task.ID, 0)
		if !errors.Is(err, gptapplication.ErrPollNotReady) {
			t.Fatalf("err = %v, want ErrPollNotReady", err)
		}
		if len(merchant.queried) != 0 {
			t.Fatalf("missing gate must not call merchant query, queried=%v", merchant.queried)
		}
	})

	t.Run("reserved_card_missing_marks_review", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:     "UP-A",
			Status:           gptcontract.MerchantStatusSuccess,
			PaymentConfirmed: true,
			CardKey:          "RESERVED-KEY",
		}}}
		// 无预留卡：登记人工复核原因，不重复轮询。
		svc := newPollService(db, merchant, &fakePollCards{})

		err := svc.Poll(context.Background(), task.ID, 0)
		if !errors.Is(err, gptapplication.ErrSettleNoCard) {
			t.Fatalf("err = %v, want ErrSettleNoCard", err)
		}
		if got := reloadPollTask(t, db, task.ID); got.Status != gptdomain.StatusManualReview {
			t.Fatalf("status = %q, want manual_review", got.Status)
		}
	})
}

// TestReviewSinglePollConflictingDuplicates 单笔查询同样不得按到达顺序择一核销（缺陷 21）：
// 同 UUID 结论冲突转人工，完全一致时正常分流一次。
func TestReviewSinglePollConflictingDuplicates(t *testing.T) {
	t.Run("conflict_goes_to_review", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{results: []gptcontract.Result{
			{UpstreamUUID: "UP-A", Status: gptcontract.MerchantStatusFailed, FailureReason: "provider rejected"},
			{UpstreamUUID: "UP-A", Status: gptcontract.MerchantStatusPendingVerification},
		}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusManualReview || got.FrozenReason != "result_conflict" {
			t.Fatalf("conflicting duplicates must go to review, got status=%q frozen=%q", got.Status, got.FrozenReason)
		}
		if len(merchant.queried) != 1 || merchant.queried[0] != "UP-A" {
			t.Fatalf("queried uuids = %v", merchant.queried)
		}
	})

	t.Run("identical_duplicates_dispatch_once", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		dup := gptcontract.Result{UpstreamUUID: "UP-A", Status: gptcontract.MerchantStatusFailed, FailureReason: "provider rejected"}
		merchant := &fakePollMerchant{results: []gptcontract.Result{dup, dup}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusManualReview || got.FrozenReason != "failed:provider rejected" {
			t.Fatalf("identical duplicates must dispatch normally, got status=%q frozen=%q", got.Status, got.FrozenReason)
		}
	})
}

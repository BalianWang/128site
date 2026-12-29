package application_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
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
	if err := db.AutoMigrate(
		&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}, &gptdomain.Session{},
		&orderdomain.Order{}, &orderdomain.OrderItem{}, &fulfillmentdomain.Fulfillment{},
		&cardsecretdomain.Secret{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

type fakePollMerchant struct {
	results []gptcontract.Result
	err     error
	queried []string
}

func (f *fakePollMerchant) Create(_ context.Context, _ gptcontract.CreateInput) (gptcontract.Accepted, error) {
	return gptcontract.Accepted{}, nil
}

func (f *fakePollMerchant) Query(_ context.Context, ids []string) ([]gptcontract.Result, error) {
	f.queried = ids
	return f.results, f.err
}

type fakePollCards struct {
	card     gptcontract.ReservedCard
	err      error
	isolated []isolatedPollCard
}

type isolatedPollCard struct {
	childID uint
	cardID  uint
}

func (f *fakePollCards) ReservedRechargeCard(uint) (gptcontract.ReservedCard, error) {
	return f.card, f.err
}

func (f *fakePollCards) IsolateReservedCard(childID, cardID uint) error {
	f.isolated = append(f.isolated, isolatedPollCard{childID: childID, cardID: cardID})
	return nil
}

// isolatedCount 返回记录到的隔离次数；含指定子单 / 卡的隔离返回 true。
func (f *fakePollCards) isolatedFor(childID, cardID uint) bool {
	for _, v := range f.isolated {
		if v.childID == childID && v.cardID == cardID {
			return true
		}
	}
	return false
}

// fakePollSessions 记录兜底擦除调用；未注入 PollService 时走 Store 降级路径。
type fakePollSessions struct {
	erased []fakePollSessionErase
}

type fakePollSessionErase struct {
	sessionID uint
	reason    string
}

func (f *fakePollSessions) LoadForSubmit(_ context.Context, _ uint) (gptcontract.Credential, uint, error) {
	return gptcontract.Credential{}, 0, nil
}

func (f *fakePollSessions) EraseAfterSubmit(_ context.Context, sessionID uint, reason string) error {
	f.erased = append(f.erased, fakePollSessionErase{sessionID: sessionID, reason: reason})
	return nil
}

type fakePollGate struct {
	enabled bool
	slot    bool
	takeN   int
	mu      sync.Mutex
	egress  []string
}

func (g *fakePollGate) SubmissionAllowed() bool { return g.enabled }

func (g *fakePollGate) TakeMerchantSlot(_ context.Context, egress string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.takeN++
	g.egress = append(g.egress, egress)
	return g.slot, nil
}

func (g *fakePollGate) egressKeys() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.egress...)
}

func (g *fakePollGate) ReleaseMerchantSlot(_ context.Context) {}

type fakePollAlerts struct {
	kinds   []string
	details []string
}

func (f *fakePollAlerts) AlertRecharge(kind string, _ uint, _ int, detail string) {
	f.kinds = append(f.kinds, kind)
	f.details = append(f.details, detail)
}

// mentions 告警描述里是否出现过某段文本；用于证明上游原文没被带进告警通道。
func (f *fakePollAlerts) mentions(text string) bool {
	for _, detail := range f.details {
		if strings.Contains(detail, text) {
			return true
		}
	}
	return false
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
	svc, _ := newPollServiceWithAlerts(db, merchant, cards)
	return svc
}

// newPollServiceWithAlerts 同上，额外回传告警收集器，供"上游原文不进告警"类断言使用。
func newPollServiceWithAlerts(db *gorm.DB, merchant gptcontract.Merchant, cards gptcontract.RechargeCardSource) (*gptapplication.PollService, *fakePollAlerts) {
	alerts := &fakePollAlerts{}
	return gptapplication.NewPollService(gptapplication.PollOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: merchant,
		Cards:    cards,
		Gate:     &fakePollGate{enabled: true, slot: true},
		Alerts:   alerts,
	}), alerts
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
		if got.Reason != "verification_ambiguous" {
			t.Fatalf("manual review reason = %q, want verification_ambiguous", got.Reason)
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
		if got.Status != gptdomain.StatusManualReview || !strings.HasPrefix(got.FrozenReason, "upstream_failed:unclassified:") {
			t.Fatalf("identical duplicates must dispatch normally, got status=%q frozen=%q", got.Status, got.FrozenReason)
		}
		if strings.Contains(got.FrozenReason, "provider rejected") {
			t.Fatalf("upstream failure text must not be persisted: %q", got.FrozenReason)
		}
	})
}

// TestReviewRequeryManualReviewOnlyCollectsEvidence 转人工 / 冻结任务的补查只查原请求、
// 只留证据：不落账、不换卡、不退款、不放卡，状态与版本保持不变（缺陷 22）。
func TestReviewRequeryManualReviewOnlyCollectsEvidence(t *testing.T) {
	build := func(t *testing.T, results []gptcontract.Result) (*gorm.DB, gptdomain.Task, *fakePollMerchant) {
		t.Helper()
		db := setupPollDB(t)
		uuid := "UP-MR"
		task := &gptdomain.Task{
			TenantID:      "test",
			RequestKey:    "RK-REQUERY-1",
			ChildOrderID:  9101,
			Status:        gptdomain.StatusManualReview,
			FrozenReason:  "result_conflict",
			AttemptNo:     2,
			Version:       7,
			BrowserDigest: "digest-1",
			UpstreamUUID:  &uuid,
		}
		if err := db.Create(task).Error; err != nil {
			t.Fatalf("seed manual review task failed: %v", err)
		}
		return db, *task, &fakePollMerchant{results: results}
	}

	t.Run("success_is_evidence_only", func(t *testing.T) {
		db, task, merchant := build(t, []gptcontract.Result{{
			UpstreamUUID:     "UP-MR",
			Status:           gptcontract.MerchantStatusSuccess,
			PaymentConfirmed: true,
			CardKey:          "PLUS-CDK-1",
			OrderType:        "plus",
			PlanType:         "plus",
			Email:            "buyer@example.com",
		}})
		svc := newPollService(db, merchant, &fakePollCards{})

		if _, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo)); err != nil {
			t.Fatalf("requery returned error: %v", err)
		}
		if len(merchant.queried) != 1 || merchant.queried[0] != "UP-MR" {
			t.Fatalf("requery must query only the original request, got %v", merchant.queried)
		}
		after := reloadPollTask(t, db, task.ID)
		if after.Status != gptdomain.StatusManualReview || after.FrozenReason != "result_conflict" ||
			after.Version != task.Version || after.AttemptNo != task.AttemptNo {
			t.Fatalf("requery must not change task facts, got %+v", after)
		}
		var event gptdomain.Event
		if err := db.Where("task_id = ? AND event = ?", task.ID, "manual_requery").First(&event).Error; err != nil {
			t.Fatalf("requery evidence missing: %v", err)
		}
		if event.EvidenceRef != "manual_requery:success:deliverable" {
			t.Fatalf("evidence ref=%q, want manual_requery:success:deliverable", event.EvidenceRef)
		}
	})

	t.Run("conflict_is_recorded", func(t *testing.T) {
		db, task, merchant := build(t, []gptcontract.Result{
			{UpstreamUUID: "UP-MR", Status: gptcontract.MerchantStatusFailed, FailureReason: "boom"},
			{UpstreamUUID: "UP-MR", Status: gptcontract.MerchantStatusPendingVerification},
		})
		svc := newPollService(db, merchant, &fakePollCards{})

		if _, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo)); err != nil {
			t.Fatalf("requery returned error: %v", err)
		}
		var event gptdomain.Event
		if err := db.Where("task_id = ? AND event = ?", task.ID, "manual_requery").First(&event).Error; err != nil {
			t.Fatalf("requery evidence missing: %v", err)
		}
		if event.EvidenceRef != "manual_requery:conflict" {
			t.Fatalf("evidence ref=%q, want manual_requery:conflict", event.EvidenceRef)
		}
		after := reloadPollTask(t, db, task.ID)
		if after.Status != gptdomain.StatusManualReview {
			t.Fatalf("conflict requery must keep manual_review, got %s", after.Status)
		}
	})

	t.Run("unknown_status_is_redacted", func(t *testing.T) {
		const secretStatus = "SECRET-REQUERY-7c1"
		db, task, merchant := build(t, []gptcontract.Result{{
			UpstreamUUID: "UP-MR",
			Status:       secretStatus,
		}})
		svc, alerts := newPollServiceWithAlerts(db, merchant, &fakePollCards{})

		if _, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo)); err != nil {
			t.Fatalf("requery returned error: %v", err)
		}
		var event gptdomain.Event
		if err := db.Where("task_id = ? AND event = ?", task.ID, "manual_requery").First(&event).Error; err != nil {
			t.Fatalf("requery evidence missing: %v", err)
		}
		if event.EvidenceRef != "manual_requery:unrecognized" {
			t.Fatalf("evidence ref=%q, want manual_requery:unrecognized", event.EvidenceRef)
		}
		assertNoUpstreamText(t, db, task.ID, alerts, secretStatus)
	})

	t.Run("missing_result_recorded", func(t *testing.T) {
		db, task, merchant := build(t, nil)
		svc := newPollService(db, merchant, &fakePollCards{})

		if _, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo)); err != nil {
			t.Fatalf("requery returned error: %v", err)
		}
		var event gptdomain.Event
		if err := db.Where("task_id = ? AND event = ?", task.ID, "manual_requery").First(&event).Error; err != nil {
			t.Fatalf("requery evidence missing: %v", err)
		}
		if event.EvidenceRef != "manual_requery:missing" {
			t.Fatalf("evidence ref=%q, want manual_requery:missing", event.EvidenceRef)
		}
	})

	t.Run("attempt_mismatch_rejected", func(t *testing.T) {
		db, task, merchant := build(t, nil)
		svc := newPollService(db, merchant, &fakePollCards{})

		if _, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo)+1); !errors.Is(err, gptapplication.ErrStaleAttempt) {
			t.Fatalf("err=%v, want ErrStaleAttempt", err)
		}
		if len(merchant.queried) != 0 {
			t.Fatalf("stale attempt must not query, got %v", merchant.queried)
		}
	})

	// 冻结的在途任务（processing / verification）也必须可补查：后台拿"上游到底建没建单"
	// 的证据只能来自这里，冻结不能被当成拒绝理由（缺陷 22 验收）。
	t.Run("frozen_in_progress_is_evidence_only", func(t *testing.T) {
		for _, status := range []gptdomain.Status{gptdomain.StatusProcessing, gptdomain.StatusVerification} {
			db, task, merchant := build(t, []gptcontract.Result{{
				UpstreamUUID:     "UP-MR",
				Status:           gptcontract.MerchantStatusSuccess,
				PaymentConfirmed: true,
				CardKey:          "PLUS-CDK-1",
				OrderType:        "plus",
				PlanType:         "plus",
				Email:            "buyer@example.com",
			}})
			if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
				Updates(map[string]any{"status": string(status), "frozen_reason": "late_evidence"}).Error; err != nil {
				t.Fatalf("seed %s failed: %v", status, err)
			}
			svc := newPollService(db, merchant, &fakePollCards{})

			if _, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo)); err != nil {
				t.Fatalf("%s requery returned error: %v", status, err)
			}
			if len(merchant.queried) != 1 || merchant.queried[0] != "UP-MR" {
				t.Fatalf("%s requery must query only the original request, got %v", status, merchant.queried)
			}
			after := reloadPollTask(t, db, task.ID)
			if after.Status != status || after.FrozenReason != "late_evidence" ||
				after.Version != task.Version || after.AttemptNo != task.AttemptNo {
				t.Fatalf("%s requery must not change task facts, got %+v", status, after)
			}
			var event gptdomain.Event
			if err := db.Where("task_id = ? AND event = ?", task.ID, "manual_requery").First(&event).Error; err != nil {
				t.Fatalf("%s requery evidence missing: %v", status, err)
			}
			if event.EvidenceRef != "manual_requery:success:deliverable" {
				t.Fatalf("%s evidence ref=%q, want manual_requery:success:deliverable", status, event.EvidenceRef)
			}
		}
	})

	t.Run("no_upstream_uuid_rejected", func(t *testing.T) {
		db := setupPollDB(t)
		task := &gptdomain.Task{
			TenantID:      "test",
			RequestKey:    "RK-REQUERY-2",
			ChildOrderID:  9102,
			Status:        gptdomain.StatusManualReview,
			FrozenReason:  "result_conflict",
			Version:       1,
			BrowserDigest: "digest-1",
		}
		if err := db.Create(task).Error; err != nil {
			t.Fatalf("seed task failed: %v", err)
		}
		merchant := &fakePollMerchant{}
		svc := newPollService(db, merchant, &fakePollCards{})

		if _, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo)); !errors.Is(err, gptapplication.ErrRequeryNotAllowed) {
			t.Fatalf("err=%v, want ErrRequeryNotAllowed", err)
		}
		if len(merchant.queried) != 0 {
			t.Fatalf("unexported task must not query, got %v", merchant.queried)
		}
	})
}

// fakeReconcileCoordinator 补偿扫描用的共享协调器替身：额度恒可用、心跳恒新鲜。
type fakeReconcileCoordinator struct {
	submitted []uint
}

func (f *fakeReconcileCoordinator) EnqueueSubmit(id uint, _ int, _ time.Duration) error {
	f.submitted = append(f.submitted, id)
	return nil
}
func (f *fakeReconcileCoordinator) EnqueueQuery(uint, int, time.Duration) error { return nil }
func (f *fakeReconcileCoordinator) EnqueueReconcile() error                     { return nil }
func (f *fakeReconcileCoordinator) SubmissionAllowed() bool                     { return true }
func (f *fakeReconcileCoordinator) TakeMerchantSlot(context.Context, string) (bool, error) {
	return true, nil
}
func (f *fakeReconcileCoordinator) ReleaseMerchantSlot(context.Context) {}
func (f *fakeReconcileCoordinator) MarkAlive(context.Context) error     { return nil }
func (f *fakeReconcileCoordinator) LastAlive(context.Context) (time.Time, error) {
	return time.Now().UTC(), nil
}
func (f *fakeReconcileCoordinator) QueueEnabled() bool { return true }
func (f *fakeReconcileCoordinator) RateLimiterAvailable(context.Context) (bool, error) {
	return true, nil
}

// fakeReconcileSubmitter 建单编排替身：本用例不应发生建单。
type fakeReconcileSubmitter struct{ submitted int }

func (f *fakeReconcileSubmitter) Submit(context.Context, uint, uint64) error {
	f.submitted++
	return nil
}
func (f *fakeReconcileSubmitter) ResolveUnknown(context.Context, uint, uint64, string) error {
	return nil
}

// fakeReconcilePoller 查询编排替身：本用例不应发生落账。
type fakeReconcilePoller struct{ applied int }

func (f *fakeReconcilePoller) Poll(context.Context, uint, uint64) error { return nil }
func (f *fakeReconcilePoller) ApplyResults(context.Context, []gptcontract.QueryExpectation, []gptcontract.Result) error {
	f.applied++
	return nil
}

// fakeReconcileVersions 商户版本解析替身。
type fakeReconcileVersions struct{}

func (fakeReconcileVersions) RechargeMerchantVersion(uint) (string, error) {
	return gptcontract.RechargeVersionV1, nil
}

// TestReviewReconcileReleasesExpiredQueued 缺陷 22：授权过期且未外发的排队单在补偿扫描里
// 被原子回收为 awaiting_auth（可重新授权），不会永久卡住、也不会被当新单重发。
func TestReviewReconcileReleasesExpiredQueued(t *testing.T) {
	db := setupPollDB(t)
	now := time.Now().UTC()
	expired := now.Add(-time.Minute)
	parentID := uint(8801)
	grantRef := "grant-ct"
	targetDigest := "target-digest"
	targetAccount := "acct-1"
	task := &gptdomain.Task{
		TenantID:              "test",
		ParentOrderID:         &parentID,
		ChildOrderID:          8801,
		RequestKey:            "RK-REL-8801",
		Status:                gptdomain.StatusQueued,
		AttemptNo:             1,
		Version:               4,
		BrowserDigest:         "digest-1",
		TargetDigest:          &targetDigest,
		TargetAccountID:       &targetAccount,
		TargetEmailCiphertext: "email-ct",
		GrantRefCiphertext:    grantRef,
		GrantExpiresAt:        &expired,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed queued task failed: %v", err)
	}

	coordinator := &fakeReconcileCoordinator{}
	submitter := &fakeReconcileSubmitter{}
	poller := &fakeReconcilePoller{}
	svc := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		SaleSwitch:  saleSwitchOpen{},
		Store:       gptgormstore.New(db, testSubmitSecret),
		Submitter:   submitter,
		Poller:      poller,
		Merchant:    &fakePollMerchant{},
		Coordinator: coordinator,
		Versions:    fakeReconcileVersions{},
		Alerts:      &fakePollAlerts{},
	})
	if err := svc.Reconcile(context.Background(), now); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	after := reloadPollTask(t, db, task.ID)
	if after.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("expired queued must be released to awaiting_auth, got %s", after.Status)
	}
	if after.AttemptNo != task.AttemptNo+1 || after.Version != task.Version+1 {
		t.Fatalf("release must advance attempt/version, got attempt=%d version=%d", after.AttemptNo, after.Version)
	}
	if after.GrantRefCiphertext != "" || after.GrantExpiresAt != nil || after.TargetAccountID != nil {
		t.Fatalf("release must clear grant/target, got %+v", after)
	}
	if submitter.submitted != 0 || poller.applied != 0 {
		t.Fatalf("release must not submit or settle, got submit=%d apply=%d", submitter.submitted, poller.applied)
	}
	if len(coordinator.submitted) != 0 {
		t.Fatalf("released task must not be enqueued for submit, got %v", coordinator.submitted)
	}
}

// TestReAuditRequeryUsesLateAcceptedEvidence 缺陷 N08：冲正 / 收款冲突抢先冻结时，受理
// 回执只落成迟到证据、任务 upstream_uuid 恒为空；补查必须能按本代次找回原请求做只读
// 核查，且绝不落账、绝不推进状态。
func TestReAuditRequeryUsesLateAcceptedEvidence(t *testing.T) {
	db := setupPollDB(t)
	task := &gptdomain.Task{
		TenantID:      "test",
		RequestKey:    "RK-REQUERY-LATE",
		ChildOrderID:  9201,
		Status:        gptdomain.StatusManualReview,
		FrozenReason:  "channel_reversal",
		Version:       2,
		BrowserDigest: "digest-1",
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	if err := db.Create(&gptdomain.Event{
		TaskID:      task.ID,
		AttemptNo:   task.AttemptNo,
		Event:       "late_evidence",
		EvidenceRef: "UP-LATE-1",
		Operator:    "worker",
		At:          time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed late evidence failed: %v", err)
	}
	merchant := &fakePollMerchant{results: []gptcontract.Result{{
		UpstreamUUID: "UP-LATE-1",
		Status:       gptcontract.MerchantStatusSuccess,
	}}}
	svc := newPollService(db, merchant, &fakePollCards{})

	if _, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo)); err != nil {
		t.Fatalf("requery over late evidence returned error: %v", err)
	}
	if len(merchant.queried) != 1 || merchant.queried[0] != "UP-LATE-1" {
		t.Fatalf("requery must query the late accepted request, got %v", merchant.queried)
	}
	after := reloadPollTask(t, db, task.ID)
	if after.Status != gptdomain.StatusManualReview || after.FrozenReason != "channel_reversal" {
		t.Fatalf("requery must not advance frozen task: %s / %s", after.Status, after.FrozenReason)
	}
	if after.UpstreamUUID != nil || after.AttributedAttemptNo != 0 {
		t.Fatalf("requery must not adopt late uuid or attribution: %+v", after)
	}
	if after.AttemptNo != task.AttemptNo {
		t.Fatalf("attempt_no changed by requery: %d", after.AttemptNo)
	}
}

// TestUpstreamFreeTextStaysOutOfPersistedFacts 上游自由文本只允许以受控码形式落进
// 任务冻结原因、事件与告警：未知状态收敛成 unrecognized，失败原因只留类别与不可逆
// 指纹，模拟的敏感原文不得在任何一处出现（缺陷 N18）。
func TestUpstreamFreeTextStaysOutOfPersistedFacts(t *testing.T) {
	const secretStatus = "SECRET-STATUS-9f3a"
	const secretReason = "card 4111-1111-1111-1111 owner buyer@example.com"

	t.Run("unknown_status", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID: "UP-A",
			Status:       secretStatus,
		}}}
		svc, alerts := newPollServiceWithAlerts(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusManualReview || got.FrozenReason != "unknown:unrecognized" {
			t.Fatalf("unknown status must be stored as a controlled code, got status=%q frozen=%q", got.Status, got.FrozenReason)
		}
		assertNoUpstreamText(t, db, task.ID, alerts, secretStatus)
	})

	t.Run("failed_reason", func(t *testing.T) {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:  "UP-A",
			Status:        gptcontract.MerchantStatusFailed,
			FailureReason: secretReason,
		}}}
		cards := &fakePollCards{card: gptcontract.ReservedCard{CardID: 7}}
		svc, alerts := newPollServiceWithAlerts(db, merchant, cards)

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, task.ID)
		const prefix = "upstream_failed:unclassified:"
		if got.Status != gptdomain.StatusManualReview || !strings.HasPrefix(got.FrozenReason, prefix) ||
			len(got.FrozenReason) != len(prefix)+12 {
			t.Fatalf("failure reason must keep only a controlled code plus fingerprint, got status=%q frozen=%q", got.Status, got.FrozenReason)
		}
		if len(cards.isolated) != 0 {
			t.Fatalf("unclassified failure must not isolate the reserved card; isolated=%+v", cards.isolated)
		}
		for _, fragment := range []string{"4111", "buyer@example.com", "card"} {
			if strings.Contains(got.FrozenReason, fragment) {
				t.Fatalf("upstream reason fragment %q leaked into frozen reason: %q", fragment, got.FrozenReason)
			}
			assertNoUpstreamText(t, db, task.ID, alerts, fragment)
		}
	})
}

// assertNoUpstreamText 断言任务原因 / 冻结原因、事件证据与告警描述都不含上游原文。
func assertNoUpstreamText(t *testing.T, db *gorm.DB, taskID uint, alerts *fakePollAlerts, text string) {
	t.Helper()
	// 大小写不敏感地比对：把原文小写化后写出去同样是泄露。
	needle := strings.ToLower(text)
	contains := func(field string) bool { return strings.Contains(strings.ToLower(field), needle) }
	task := reloadPollTask(t, db, taskID)
	if contains(task.Reason) || contains(task.FrozenReason) {
		t.Fatalf("upstream text %q leaked into task: reason=%q frozen=%q", text, task.Reason, task.FrozenReason)
	}
	var events []gptdomain.Event
	if err := db.Where("task_id = ?", taskID).Find(&events).Error; err != nil {
		t.Fatalf("load events failed: %v", err)
	}
	for _, event := range events {
		if contains(event.EvidenceRef) {
			t.Fatalf("upstream text %q leaked into event evidence: %q", text, event.EvidenceRef)
		}
	}
	for _, detail := range alerts.details {
		if contains(detail) {
			t.Fatalf("upstream text %q leaked into alerts: %v", text, alerts.details)
		}
	}
}

// seedRequeryTask 造一条"转人工待补查"的任务：只读补查的唯一合法入口。
func seedRequeryTask(t *testing.T, db *gorm.DB, uuid string) gptdomain.Task {
	t.Helper()
	task := &gptdomain.Task{
		TenantID:     "test",
		RequestKey:   "RK-S04-" + uuid,
		ChildOrderID: 9301,
		Status:       gptdomain.StatusManualReview,
		FrozenReason: "result_conflict",
		AttemptNo:    1,
		Version:      3,
		UpstreamUUID: &uuid,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed requery task failed: %v", err)
	}
	return *task
}

// TestReviewS04RequeryConclusionIsReturnedAndReadable 缺陷 5 / S04：补查必须把脱敏结论
// 直接交回后台，而且刷新详情后还能回读（结论落在任务事件上，不只是一次性响应）。
// 同时钉住"只读"：任务状态 / 冻结原因 / 版本 / 代次一律不动。
func TestReviewS04RequeryConclusionIsReturnedAndReadable(t *testing.T) {
	uuid := "UP-S04"
	db := setupPollDB(t)
	task := seedRequeryTask(t, db, uuid)
	merchant := &fakePollMerchant{results: []gptcontract.Result{{
		UpstreamUUID:     uuid,
		Status:           gptcontract.MerchantStatusSuccess,
		PaymentConfirmed: true,
		CardKey:          "PLUS-CDK-1",
		OrderType:        "card_key",
		PlanType:         "plus",
		Email:            "buyer@example.com",
	}}}
	svc := newPollService(db, merchant, &fakePollCards{card: gptcontract.ReservedCard{CardID: 1, SKUID: 2, CardKey: "PLUS-CDK-1"}})

	conclusion, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo))
	if err != nil {
		t.Fatalf("requery failed: %v", err)
	}
	if conclusion.Outcome != gptcontract.RequeryOutcomeUpstreamSucceeded {
		t.Fatalf("outcome=%q, want upstream_succeeded", conclusion.Outcome)
	}
	if conclusion.AttemptNo != task.AttemptNo || conclusion.At.IsZero() {
		t.Fatalf("conclusion must carry attempt and time: %+v", conclusion)
	}
	// 脱敏：结论里不得出现上游自由文本或卡密。
	blob := fmt.Sprintf("%+v", conclusion)
	if strings.Contains(blob, "buyer@example.com") || strings.Contains(blob, "PLUS-CDK-1") {
		t.Fatalf("conclusion leaked upstream free text / card key: %s", blob)
	}

	// 刷新详情回读：新服务实例（等价进程重启）仍能读出同一条结论。
	read, ok, err := newPollService(db, merchant, &fakePollCards{}).LatestRequery(task.ID)
	if err != nil || !ok {
		t.Fatalf("latest requery missing: ok=%v err=%v", ok, err)
	}
	if read.Outcome != conclusion.Outcome || read.Status != conclusion.Status {
		t.Fatalf("read back=%+v, want %+v", read, conclusion)
	}
	after := reloadPollTask(t, db, task.ID)
	if after.Status != task.Status || after.FrozenReason != task.FrozenReason ||
		after.Version != task.Version || after.AttemptNo != task.AttemptNo {
		t.Fatalf("read-only requery changed task: %+v", after)
	}
}

// TestReviewS04RequeryConclusionDistinguishesMissingAndConflict：未查到与结果冲突必须能分开，
// 否则后台看到的仍是"查过了"这一个布尔。
func TestReviewS04RequeryConclusionDistinguishesMissingAndConflict(t *testing.T) {
	cases := []struct {
		name    string
		results []gptcontract.Result
		want    string
	}{
		{"missing", nil, gptcontract.RequeryOutcomeNotFound},
		{"conflict", []gptcontract.Result{
			{UpstreamUUID: "UP-S04B", Status: gptcontract.MerchantStatusSuccess, PaymentConfirmed: true, CardKey: "PLUS-CDK-1"},
			{UpstreamUUID: "UP-S04B", Status: gptcontract.MerchantStatusFailed, PaymentConfirmed: false},
		}, gptcontract.RequeryOutcomeConflict},
	}
	for _, tc := range cases {
		db := setupPollDB(t)
		task := seedRequeryTask(t, db, "UP-S04B")
		merchant := &fakePollMerchant{results: tc.results}
		svc := newPollService(db, merchant, &fakePollCards{})
		conclusion, err := svc.Requery(context.Background(), task.ID, uint64(task.AttemptNo))
		if err != nil {
			t.Fatalf("%s: requery failed: %v", tc.name, err)
		}
		if conclusion.Outcome != tc.want {
			t.Fatalf("%s: outcome=%q, want %q", tc.name, conclusion.Outcome, tc.want)
		}
		if read, ok, err := svc.LatestRequery(task.ID); err != nil || !ok || read.Outcome != tc.want {
			t.Fatalf("%s: read back=%+v ok=%v err=%v", tc.name, read, ok, err)
		}
	}
}

// TestRecordRefundDecisionRejectsIneligibleReason 裁决登记白名单：仅业务拒绝 / 卡不可用 /
// 协议错误等明确失败冻结可受理裁决；未知结果、归属待核、冲突、冲正等非白名单冻结一律拒绝，
// 任务状态 / 版本 / 代次不变，也不产生裁决事件。
func TestRecordRefundDecisionRejectsIneligibleReason(t *testing.T) {
	ineligible := []string{
		gptapplication.UnknownOutcomeReason,
		"submit_attribution_mismatch",
		"result_conflict",
		"card_key_mismatch",
		"channel_reversal",
	}
	for _, reason := range ineligible {
		db := setupPollDB(t)
		parentID := uint(8701)
		task := &gptdomain.Task{
			TenantID:      "test",
			ParentOrderID: &parentID,
			RequestKey:    "RK-DEC-" + reason,
			ChildOrderID:  8701,
			Status:        gptdomain.StatusManualReview,
			FrozenReason:  reason,
			AttemptNo:     1,
			Version:       2,
			BrowserDigest: "digest-1",
		}
		if err := db.Create(task).Error; err != nil {
			t.Fatalf("seed task failed: %v", err)
		}
		receipt := &gptdomain.Receipt{
			Provider:        "epay",
			MerchantAccount: "merchant-001",
			ChannelTradeNo:  "DEC-TRADE-" + reason,
			GatewayOrderNo:  "DEC-GW-1",
			Currency:        "CNY",
			OrderID:         &parentID,
			Disposition:     gptdomain.ReceiptDispositionAttributed,
		}
		if err := db.Create(receipt).Error; err != nil {
			t.Fatalf("seed receipt failed: %v", err)
		}
		svc := newPollService(db, &fakePollMerchant{}, &fakePollCards{})

		err := svc.RecordRefundDecision(task.ID, receipt.ID, "ev-decision", "admin:7")
		if !errors.Is(err, gptapplication.ErrDecisionInvalid) {
			t.Fatalf("%s: err=%v, want ErrDecisionInvalid", reason, err)
		}
		after := reloadPollTask(t, db, task.ID)
		if after.Status != gptdomain.StatusManualReview || after.FrozenReason != reason ||
			after.Version != task.Version || after.AttemptNo != task.AttemptNo {
			t.Fatalf("%s: task changed: %+v", reason, after)
		}
		var verdictCount int64
		db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", task.ID, "refund_decision").Count(&verdictCount)
		if verdictCount != 0 {
			t.Fatalf("%s: verdict events=%d, want 0", reason, verdictCount)
		}
	}
}

// B05：failure_upstream 凭同尝试 4xx + 受控业务码 {40022, 40012} 证据可登记裁决；
// 无证 / 其它码 / 其它代次证据一律拒绝，任务与版本代次不变。
func TestRecordRefundDecisionUpstreamControlledEvidence(t *testing.T) {
	seedUpstream := func(reason string, attemptNo, httpStatus, code int, evidence bool) (*gptdomain.Task, *gptdomain.Receipt, *gorm.DB) {
		db := setupPollDB(t)
		parentID := uint(8703)
		task := &gptdomain.Task{
			TenantID:      "test",
			ParentOrderID: &parentID,
			RequestKey:    "RK-DEC-UP",
			ChildOrderID:  8703,
			Status:        gptdomain.StatusManualReview,
			FrozenReason:  reason,
			AttemptNo:     1,
			Version:       2,
			BrowserDigest: "digest-1",
		}
		if err := db.Create(task).Error; err != nil {
			t.Fatalf("seed task failed: %v", err)
		}
		receipt := &gptdomain.Receipt{
			Provider:        "epay",
			MerchantAccount: "merchant-001",
			ChannelTradeNo:  "DEC-TRADE-UP",
			GatewayOrderNo:  "DEC-GW-3",
			Currency:        "CNY",
			OrderID:         &parentID,
			Disposition:     gptdomain.ReceiptDispositionAttributed,
		}
		if err := db.Create(receipt).Error; err != nil {
			t.Fatalf("seed receipt failed: %v", err)
		}
		if evidence {
			event := &gptdomain.Event{
				TaskID:            task.ID,
				AttemptNo:         attemptNo,
				Event:             string(gptdomain.StatusManualReview),
				EvidenceRef:       "merchant: status=400 code=40022",
				FailureHTTPStatus: httpStatus,
				FailureCode:       code,
			}
			if err := db.Create(event).Error; err != nil {
				t.Fatalf("seed evidence event failed: %v", err)
			}
		}
		return task, receipt, db
	}

	t.Run("40022_and_40012_eligible", func(t *testing.T) {
		for _, code := range []int{40022, 40012} {
			task, receipt, db := seedUpstream("failure_upstream", 1, 400, code, true)
			svc := newPollService(db, &fakePollMerchant{}, &fakePollCards{})
			if err := svc.RecordRefundDecision(task.ID, receipt.ID, "independent-verification:ticket-7", "admin:7"); err != nil {
				t.Fatalf("code %d decision register failed: %v", code, err)
			}
		}
	})

	t.Run("no_evidence_rejected", func(t *testing.T) {
		task, receipt, db := seedUpstream("failure_upstream", 1, 0, 0, false)
		svc := newPollService(db, &fakePollMerchant{}, &fakePollCards{})
		err := svc.RecordRefundDecision(task.ID, receipt.ID, "ev", "admin:7")
		if !errors.Is(err, gptapplication.ErrDecisionInvalid) {
			t.Fatalf("no-evidence failure_upstream err=%v, want ErrDecisionInvalid", err)
		}
	})

	t.Run("other_code_rejected", func(t *testing.T) {
		task, receipt, db := seedUpstream("failure_upstream", 1, 400, 40099, true)
		svc := newPollService(db, &fakePollMerchant{}, &fakePollCards{})
		err := svc.RecordRefundDecision(task.ID, receipt.ID, "ev", "admin:7")
		if !errors.Is(err, gptapplication.ErrDecisionInvalid) {
			t.Fatalf("other-code failure_upstream err=%v, want ErrDecisionInvalid", err)
		}
	})

	t.Run("other_attempt_evidence_rejected", func(t *testing.T) {
		task, receipt, db := seedUpstream("failure_upstream", 0, 400, 40022, true)
		svc := newPollService(db, &fakePollMerchant{}, &fakePollCards{})
		err := svc.RecordRefundDecision(task.ID, receipt.ID, "ev", "admin:7")
		if !errors.Is(err, gptapplication.ErrDecisionInvalid) {
			t.Fatalf("other-attempt evidence err=%v, want ErrDecisionInvalid", err)
		}
	})
}

// TestRecordRefundDecisionAcceptsEligibleReason 白名单内的明确失败冻结可登记裁决；登记只落
// 事件，不把任务推进到 refund_pending。
func TestRecordRefundDecisionAcceptsEligibleReason(t *testing.T) {
	db := setupPollDB(t)
	parentID := uint(8702)
	task := &gptdomain.Task{
		TenantID:      "test",
		ParentOrderID: &parentID,
		RequestKey:    "RK-DEC-OK",
		ChildOrderID:  8702,
		Status:        gptdomain.StatusManualReview,
		FrozenReason:  "failure_business_rejected",
		AttemptNo:     1,
		Version:       2,
		BrowserDigest: "digest-1",
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	receipt := &gptdomain.Receipt{
		Provider:        "epay",
		MerchantAccount: "merchant-001",
		ChannelTradeNo:  "DEC-TRADE-OK",
		GatewayOrderNo:  "DEC-GW-2",
		Currency:        "CNY",
		OrderID:         &parentID,
		Disposition:     gptdomain.ReceiptDispositionAttributed,
	}
	if err := db.Create(receipt).Error; err != nil {
		t.Fatalf("seed receipt failed: %v", err)
	}
	svc := newPollService(db, &fakePollMerchant{}, &fakePollCards{})

	if err := svc.RecordRefundDecision(task.ID, receipt.ID, "ev-decision", "admin:7"); err != nil {
		t.Fatalf("eligible decision register failed: %v", err)
	}
	after := reloadPollTask(t, db, task.ID)
	if after.Status != gptdomain.StatusManualReview {
		t.Fatalf("registration must not advance task: %s", after.Status)
	}
	var verdict gptdomain.Event
	if err := db.Where("task_id = ? AND event = ?", task.ID, "refund_decision").First(&verdict).Error; err != nil {
		t.Fatalf("verdict event missing: %v", err)
	}
}

// TestQueryFailureFreezeReasonAlignsRefundWhitelist B03：查询回执的自由文本失败说明不参与
// 分类，任意数字（含业务拒绝 / 卡不可用 / 协议 / 会话过期码）都只能落 upstream_failed:*，
// 保持卡预占，且裁决登记被拒。三条路径都走真实任务 / 收款行事务。
func TestQueryFailureFreezeReasonAlignsRefundWhitelist(t *testing.T) {
	cases := []struct {
		name          string
		failureReason string
	}{
		{name: "business_rejected", failureReason: "40020"},
		{name: "card_unusable", failureReason: "40902"},
		{name: "idempotency_conflict", failureReason: "40904"},
		{name: "protocol", failureReason: "42200"},
		{name: "session_expired", failureReason: "40005"},
		{name: "unknown", failureReason: "42902"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupPollDB(t)
			parentID := uint(9200 + len(tc.name))
			childID := uint(9300 + len(tc.name))
			upstream := "UP-" + tc.name
			task := &gptdomain.Task{
				TenantID:      "test",
				ParentOrderID: &parentID,
				RequestKey:    "RK-" + tc.name,
				ChildOrderID:  childID,
				Status:        gptdomain.StatusProcessing,
				AttemptNo:     0,
				BrowserDigest: "digest-1",
				UpstreamUUID:  &upstream,
			}
			if err := db.Create(task).Error; err != nil {
				t.Fatalf("seed task: %v", err)
			}
			receipt := &gptdomain.Receipt{
				Provider:        "epay",
				MerchantAccount: "merchant-001",
				ChannelTradeNo:  "DEC-" + tc.name,
				GatewayOrderNo:  "DEC-GW-" + tc.name,
				Currency:        "CNY",
				OrderID:         &parentID,
				Disposition:     gptdomain.ReceiptDispositionAttributed,
			}
			if err := db.Create(receipt).Error; err != nil {
				t.Fatalf("seed receipt: %v", err)
			}
			cards := &fakePollCards{card: gptcontract.ReservedCard{CardID: 21, SKUID: 7, CardKey: "PLUS-CDK-1"}}
			merchant := &fakePollMerchant{results: []gptcontract.Result{{
				UpstreamUUID:  upstream,
				Status:        gptcontract.MerchantStatusFailed,
				FailureReason: tc.failureReason,
			}}}
			svc := newPollService(db, merchant, cards)

			if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
				t.Fatalf("poll returned error: %v", err)
			}
			got := reloadPollTask(t, db, task.ID)
			if got.Status != gptdomain.StatusManualReview {
				t.Fatalf("status = %q, want manual_review", got.Status)
			}
			if !strings.HasPrefix(got.FrozenReason, "upstream_failed:") {
				t.Fatalf("frozen reason = %q, want upstream_failed:*", got.FrozenReason)
			}
			if gptdomain.RefundDecisionEligibleReason(got.FrozenReason) {
				t.Fatalf("free-text failure must not be refund-eligible: %q", got.FrozenReason)
			}
			if cards.isolatedFor(childID, 21) {
				t.Fatal("free-text failure must keep card hold")
			}

			err := svc.RecordRefundDecision(task.ID, receipt.ID, "ev-decision", "admin:7")
			if !errors.Is(err, gptapplication.ErrDecisionInvalid) {
				t.Fatalf("ineligible decision err = %v, want ErrDecisionInvalid", err)
			}
			var decisions int64
			if err := db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", task.ID, "refund_decision").Count(&decisions).Error; err != nil {
				t.Fatalf("count decisions: %v", err)
			}
			if decisions != 0 {
				t.Fatal("ineligible decision must not write verdict event")
			}
		})
	}
}

// --- Task 14：查询结果分级处理 + 核销六条件 + 残留密文兜底擦除 ---

type pollSettleFixture struct {
	parentID uint
	childID  uint
	skuID    uint
	task     *gptdomain.Task
	card     cardsecretdomain.Secret
	cardKey  string
	email    string
}

// seedPollSettleScenario 造一套满足核销六条件的本地事实：父子单、单 item、预留内部卡、
// 已归属实收、带受理归属快照的任务。供"成功交付一次"类用例复用。
func seedPollSettleScenario(t *testing.T, db *gorm.DB, status gptdomain.Status) pollSettleFixture {
	t.Helper()
	now := time.Now().UTC()
	skuID := uint(7001)
	cardKey := "PLUS-CDK-1"
	email := "buyer@example.com"

	parent := orderdomain.Order{
		OrderNo: "P-POLL-1", UserID: 1, Status: constants.OrderStatusPaid, Currency: "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		BizType:          constants.FulfillmentTypeGPTRecharge, PaidAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&parent).Error; err != nil {
		t.Fatalf("seed parent order: %v", err)
	}
	child := orderdomain.Order{
		OrderNo: "C-POLL-1", ParentID: &parent.ID, UserID: 1, Status: constants.OrderStatusPaid, Currency: "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		BizType:          constants.FulfillmentTypeGPTRecharge, PaidAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&child).Error; err != nil {
		t.Fatalf("seed child order: %v", err)
	}
	item := orderdomain.OrderItem{
		OrderID: child.ID, ProductID: 9001, SKUID: skuID, TitleJSON: jsonmap.JSON{"zh": "PLUS 会员"}, Quantity: 1,
		UnitPrice: money.FromDecimal(decimal.NewFromInt(100)), TotalPrice: money.FromDecimal(decimal.NewFromInt(100)),
		FulfillmentType: constants.FulfillmentTypeGPTRecharge, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&item).Error; err != nil {
		t.Fatalf("seed order item: %v", err)
	}
	fp := "FP-POLL-1"
	card := cardsecretdomain.Secret{
		ProductID: 9001, SKUID: skuID, Secret: "sealed-ciphertext", Status: cardsecretdomain.StatusReserved,
		OrderID: &child.ID, Purpose: cardsecretdomain.PurposeRecharge, Fingerprint: &fp, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&card).Error; err != nil {
		t.Fatalf("seed card: %v", err)
	}
	receipt := gptdomain.Receipt{
		Provider: "epay", MerchantAccount: "M-1", ChannelTradeNo: "TRADE-POLL-1", GatewayOrderNo: "GATE-1",
		OrderID: &parent.ID, FulfillmentOrderID: &parent.ID,
		Amount: money.FromDecimal(decimal.NewFromInt(100)), Currency: "CNY",
		EvidenceSource: "query_key_authenticated", ProofKind: "query_key_authenticated",
		Disposition: gptdomain.ReceiptDispositionAttributed, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&receipt).Error; err != nil {
		t.Fatalf("seed receipt: %v", err)
	}
	upstream := "UP-A"
	task := &gptdomain.Task{
		TenantID: "test", RequestKey: "RK-POLL-SETTLE", ChildOrderID: child.ID, ParentOrderID: &parent.ID,
		Status: status, AttemptNo: 0, BrowserDigest: "digest-1", UpstreamUUID: &upstream,
		AttributedOrderType:   "card_key",
		AttributedPlanType:    "plus",
		AttributedCardDigest:  gptcontract.EvidenceFingerprint(cardKey),
		AttributedEmailDigest: gptcontract.EvidenceFingerprint(email),
		AttributedAttemptNo:   0, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task: %v", err)
	}
	return pollSettleFixture{parentID: parent.ID, childID: child.ID, skuID: skuID, task: task, card: card, cardKey: cardKey, email: email}
}

func seedPollSession(t *testing.T, db *gorm.DB, orderID uint, ciphertext string) *gptdomain.Session {
	t.Helper()
	now := time.Now().UTC()
	session := &gptdomain.Session{
		TenantID: "test", RefDigest: fmt.Sprintf("ref-%d", orderID), BrowserDigest: "digest-1",
		PayloadCiphertext: ciphertext, EmailIndex: "idx-1", State: gptdomain.SessionAttached,
		OrderID: &orderID, ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(session).Error; err != nil {
		t.Fatalf("seed session: %v", err)
	}
	return session
}

func countPollReceipts(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&gptdomain.Receipt{}).Count(&n).Error; err != nil {
		t.Fatalf("count receipts: %v", err)
	}
	return n
}

func countPollFulfillments(t *testing.T, db *gorm.DB, orderID uint) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&fulfillmentdomain.Fulfillment{}).Where("order_id = ?", orderID).Count(&n).Error; err != nil {
		t.Fatalf("count fulfillments: %v", err)
	}
	return n
}

// TestInProgressKeepsPollingWithoutSideEffects 一级 pending / processing / checking 属于
// 中间态：继续轮询，任务状态 / 冻结 / 卡 / 退款 / 交付 / 下次动作时间一律不变。
func TestInProgressKeepsPollingWithoutSideEffects(t *testing.T) {
	for _, status := range []string{
		gptcontract.MerchantStatusPending,
		gptcontract.MerchantStatusProcessing,
		gptcontract.MerchantStatusChecking,
	} {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		cards := &fakePollCards{}
		merchant := &fakePollMerchant{results: []gptcontract.Result{{UpstreamUUID: "UP-A", Status: status}}}
		svc := newPollService(db, merchant, cards)

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("%s: poll returned error: %v", status, err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusProcessing {
			t.Fatalf("%s: status = %q, want processing", status, got.Status)
		}
		if got.FrozenReason != "" {
			t.Fatalf("%s: frozen_reason = %q, want empty", status, got.FrozenReason)
		}
		if got.NextActionAt != nil {
			t.Fatalf("%s: next_action_at advanced to %v, want unchanged", status, got.NextActionAt)
		}
		if countPollReceipts(t, db) != 0 {
			t.Fatalf("%s: in-progress must not create receipt", status)
		}
		if countPollFulfillments(t, db, task.ChildOrderID) != 0 {
			t.Fatalf("%s: in-progress must not write fulfillment", status)
		}
		if len(cards.isolated) != 0 {
			t.Fatalf("%s: in-progress must not isolate reserved card", status)
		}
		if len(merchant.queried) != 1 || merchant.queried[0] != "UP-A" {
			t.Fatalf("%s: queried = %v", status, merchant.queried)
		}
	}
}

// TestSuccessWithoutPaymentConfirmedGoesManual success 但 payment_confirmed=false：含义不明
// 转人工，不退款、不重充、不放卡、不落交付。
func TestSuccessWithoutPaymentConfirmedGoesManual(t *testing.T) {
	db := setupPollDB(t)
	task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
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
	if got.FrozenReason != "verification_ambiguous" {
		t.Fatalf("frozen reason = %q, want verification_ambiguous", got.FrozenReason)
	}
	if countPollReceipts(t, db) != 0 {
		t.Fatal("unconfirmed success must not create receipt")
	}
	if countPollFulfillments(t, db, task.ChildOrderID) != 0 {
		t.Fatal("unconfirmed success must not write fulfillment")
	}
}

// TestQueryFailedGoesManualNotRefund 上游失败回执：转人工且不产生退款行 / 裁决事件，卡保持
// 预占。B03：查询回执只有自由文本 failure_reason，其中数字不参与分类，一律按未决冻结；
// 可裁决类别只能来自提交回执的受控 HTTP 状态与业务码。
func TestQueryFailedGoesManualNotRefund(t *testing.T) {
	for _, failureReason := range []string{"40902", "40020", "40904", "code=42200 correlation=c-1"} {
		db := setupPollDB(t)
		task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
		cards := &fakePollCards{card: gptcontract.ReservedCard{CardID: 12, SKUID: 7, CardKey: "PLUS-CDK-1"}}
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:  "UP-A",
			Status:        gptcontract.MerchantStatusFailed,
			FailureReason: failureReason,
		}}}
		svc := newPollService(db, merchant, cards)

		if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, task.ID)
		if got.Status != gptdomain.StatusManualReview {
			t.Fatalf("failure_reason=%q status=%s, want manual_review", failureReason, got.Status)
		}
		if !strings.HasPrefix(got.FrozenReason, "upstream_failed:") {
			t.Fatalf("failure_reason=%q frozen_reason=%q, want upstream_failed:*", failureReason, got.FrozenReason)
		}
		if gptdomain.RefundDecisionEligibleReason(got.FrozenReason) {
			t.Fatalf("free-text failure must not be refund-eligible: %q", got.FrozenReason)
		}
		if len(cards.isolated) != 0 {
			t.Fatalf("free-text failure must keep reserved hold, isolated=%d", len(cards.isolated))
		}
		assertNoRefundLedgerEntry(t, db, task.ID)
	}
}

// assertNoRefundLedgerEntry 断言失败结局没有新增实收行、交付记录或退款裁决事件。
func assertNoRefundLedgerEntry(t *testing.T, db *gorm.DB, taskID uint) {
	t.Helper()
	if countPollReceipts(t, db) != 0 {
		t.Fatal("failed must not create receipt")
	}
	var decisions int64
	if err := db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", taskID, "refund_decision").Count(&decisions).Error; err != nil {
		t.Fatalf("count refund_decision events: %v", err)
	}
	if decisions != 0 {
		t.Fatal("failed must not record refund decision")
	}
}

// TestPendingVerificationBySubstate 一级 pending_verification 完全由核验子状态分流：
// pending / checking 继续查原单退避；needs_attention / failed / 缺失 / 无法识别转人工。
// 两种 payment_confirmed 都不参与本分支决策；人工组冻结原因是受控枚举 token，卡保持预占。
func TestPendingVerificationBySubstate(t *testing.T) {
	type verifyCase struct {
		substate   string
		wantStatus gptdomain.Status
		wantFrozen string
	}
	cases := []verifyCase{
		{substate: "pending", wantStatus: gptdomain.StatusVerification},
		{substate: "checking", wantStatus: gptdomain.StatusVerification},
		{substate: "needs_attention", wantStatus: gptdomain.StatusManualReview, wantFrozen: "verification:needs_attention"},
		{substate: "failed", wantStatus: gptdomain.StatusManualReview, wantFrozen: "verification:failed"},
		{substate: "", wantStatus: gptdomain.StatusManualReview, wantFrozen: "verification:unrecognized"},
		{substate: "bogus", wantStatus: gptdomain.StatusManualReview, wantFrozen: "verification:unrecognized"},
	}

	for _, payment := range []bool{true, false} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("payment=%v/substate=%q", payment, tc.substate), func(t *testing.T) {
				db := setupPollDB(t)
				task := seedPollTask(t, db, gptdomain.StatusProcessing, "UP-A")
				cards := &fakePollCards{}
				merchant := &fakePollMerchant{results: []gptcontract.Result{{
					UpstreamUUID:      "UP-A",
					Status:            gptcontract.MerchantStatusPendingVerification,
					PaymentConfirmed:  payment,
					VerificationState: tc.substate,
				}}}
				svc := newPollService(db, merchant, cards)

				if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
					t.Fatalf("payment=%v substate=%q: poll error: %v", payment, tc.substate, err)
				}
				got := reloadPollTask(t, db, task.ID)
				if got.Status != tc.wantStatus {
					t.Fatalf("payment=%v substate=%q: status = %q, want %q", payment, tc.substate, got.Status, tc.wantStatus)
				}
				if got.FrozenReason != tc.wantFrozen {
					t.Fatalf("payment=%v substate=%q: frozen = %q, want %q", payment, tc.substate, got.FrozenReason, tc.wantFrozen)
				}
				if len(cards.isolated) != 0 {
					t.Fatalf("payment=%v substate=%q: must not isolate reserved card", payment, tc.substate)
				}
				if countPollReceipts(t, db) != 0 || countPollFulfillments(t, db, task.ChildOrderID) != 0 {
					t.Fatalf("payment=%v substate=%q: must have no receipt / fulfillment", payment, tc.substate)
				}
			})
		}
	}

	// 先待核验、后一级 success 且六条件满足：只交付一次。
	t.Run("later_success_delivers_once", func(t *testing.T) {
		db := setupPollDB(t)
		fx := seedPollSettleScenario(t, db, gptdomain.StatusVerification)
		cards := &fakePollCards{card: gptcontract.ReservedCard{CardID: fx.card.ID, SKUID: fx.skuID, CardKey: fx.cardKey}}
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:     "UP-A",
			Status:           gptcontract.MerchantStatusSuccess,
			PaymentConfirmed: true,
			CardKey:          fx.cardKey,
			OrderType:        "card_key",
			PlanType:         "plus",
			Email:            fx.email,
		}}}
		svc := newPollService(db, merchant, cards)

		if err := svc.Poll(context.Background(), fx.task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		got := reloadPollTask(t, db, fx.task.ID)
		if got.Status != gptdomain.StatusSucceeded {
			t.Fatalf("status = %q, want succeeded", got.Status)
		}
		if countPollFulfillments(t, db, fx.childID) != 1 {
			t.Fatal("must write exactly one fulfillment")
		}
	})
}

// TestLingeringCiphertextErasedOnQuery 提交阶段中断后会话仍 attached 且密文未清：查询得到
// 明确结局后兜底擦除——成功 consumed、转人工 manual_review；密文已空不再重复擦除。
func TestLingeringCiphertextErasedOnQuery(t *testing.T) {
	t.Run("success_consumes_session", func(t *testing.T) {
		db := setupPollDB(t)
		fx := seedPollSettleScenario(t, db, gptdomain.StatusProcessing)
		session := seedPollSession(t, db, fx.parentID, "payload-ciphertext-1")
		cards := &fakePollCards{card: gptcontract.ReservedCard{CardID: fx.card.ID, SKUID: fx.skuID, CardKey: fx.cardKey}}
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:     "UP-A",
			Status:           gptcontract.MerchantStatusSuccess,
			PaymentConfirmed: true,
			CardKey:          fx.cardKey,
			OrderType:        "card_key",
			PlanType:         "plus",
			Email:            fx.email,
		}}}
		svc := newPollService(db, merchant, cards)

		if err := svc.Poll(context.Background(), fx.task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		reloaded := reloadPollTask(t, db, fx.task.ID)
		if reloaded.Status != gptdomain.StatusSucceeded {
			t.Fatalf("status = %q, want succeeded", reloaded.Status)
		}
		var stored gptdomain.Session
		if err := db.First(&stored, session.ID).Error; err != nil {
			t.Fatalf("reload session: %v", err)
		}
		if stored.PayloadCiphertext != "" {
			t.Fatal("session ciphertext must be cleared after consumed")
		}
		if stored.State != gptdomain.SessionErased || stored.EraseReason != gptdomain.EraseReasonConsumed {
			t.Fatalf("session = %s/%q, want erased/consumed", stored.State, stored.EraseReason)
		}
	})

	t.Run("manual_review_erases_session", func(t *testing.T) {
		db := setupPollDB(t)
		fx := seedPollSettleScenario(t, db, gptdomain.StatusProcessing)
		session := seedPollSession(t, db, fx.parentID, "payload-ciphertext-2")
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:  "UP-A",
			Status:        gptcontract.MerchantStatusFailed,
			FailureReason: "40020",
		}}}
		svc := newPollService(db, merchant, &fakePollCards{})

		if err := svc.Poll(context.Background(), fx.task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		reloaded := reloadPollTask(t, db, fx.task.ID)
		if reloaded.Status != gptdomain.StatusManualReview {
			t.Fatalf("status = %q, want manual_review", reloaded.Status)
		}
		var stored gptdomain.Session
		if err := db.First(&stored, session.ID).Error; err != nil {
			t.Fatalf("reload session: %v", err)
		}
		if stored.PayloadCiphertext != "" {
			t.Fatal("session ciphertext must be cleared after manual review")
		}
		if stored.State != gptdomain.SessionErased || stored.EraseReason != gptdomain.EraseReasonManualReview {
			t.Fatalf("session = %s/%q, want erased/manual_review", stored.State, stored.EraseReason)
		}
	})

	t.Run("erase_goes_through_injected_session_port", func(t *testing.T) {
		db := setupPollDB(t)
		fx := seedPollSettleScenario(t, db, gptdomain.StatusProcessing)
		session := seedPollSession(t, db, fx.parentID, "payload-ciphertext-3")
		sessions := &fakePollSessions{}
		cards := &fakePollCards{card: gptcontract.ReservedCard{CardID: fx.card.ID, SKUID: fx.skuID, CardKey: fx.cardKey}}
		merchant := &fakePollMerchant{results: []gptcontract.Result{{
			UpstreamUUID:     "UP-A",
			Status:           gptcontract.MerchantStatusSuccess,
			PaymentConfirmed: true,
			CardKey:          fx.cardKey,
			OrderType:        "card_key",
			PlanType:         "plus",
			Email:            fx.email,
		}}}
		svc := gptapplication.NewPollService(gptapplication.PollOptions{
			Store:    gptgormstore.New(db, testSubmitSecret),
			Merchant: merchant,
			Cards:    cards,
			Gate:     &fakePollGate{enabled: true, slot: true},
			Sessions: sessions,
		})

		if err := svc.Poll(context.Background(), fx.task.ID, 0); err != nil {
			t.Fatalf("poll returned error: %v", err)
		}
		if len(sessions.erased) != 1 || sessions.erased[0].sessionID != session.ID ||
			sessions.erased[0].reason != gptdomain.EraseReasonConsumed {
			t.Fatalf("erase via session port = %+v, want one consumed erase", sessions.erased)
		}
	})
}

// saleSwitchOpen 是开售开关替身：外部测试包里的开售授权同样必须显式声明。
type saleSwitchOpen struct{}

func (saleSwitchOpen) SaleEnabled() (bool, error) { return true, nil }

func TestPollEgressByResolvedChannel(t *testing.T) {
	mockUUID := gptcontract.MockOrderUUIDPrefix + "poll-mock-0001"
	realUUID := "22222222-2222-4222-8222-000000000002"

	cases := []struct {
		name       string
		uuid       string
		sku        string
		readerErr  error
		readerNil  bool
		parentSet  bool
		merchantID *uint
		wantEgress string
		wantAlert  bool
	}{
		{
			name:       "mock prefix wins even without reader or parent",
			uuid:       mockUUID,
			readerNil:  true,
			parentSet:  false,
			merchantID: task10PollUint(7),
			wantEgress: "mock-merchant-7",
		},
		{
			name:       "internal sku routes real uuid to mock slot",
			uuid:       realUUID,
			sku:        gptcontract.TestSKUCode,
			parentSet:  true,
			merchantID: task10PollUint(8),
			wantEgress: "mock-merchant-8",
		},
		{
			name:       "nil reader real uuid is unknown slot",
			uuid:       realUUID,
			readerNil:  true,
			parentSet:  true,
			merchantID: task10PollUint(9),
			wantEgress: "unknown-merchant-9",
			wantAlert:  true,
		},
		{
			name:       "snapshot failure real uuid is unknown slot and alerts",
			uuid:       realUUID,
			sku:        "PLUS",
			readerErr:  errors.New("snapshot down"),
			parentSet:  true,
			merchantID: task10PollUint(10),
			wantEgress: "unknown-merchant-10",
			wantAlert:  true,
		},
		{
			name:       "real sku uses legacy merchant slot and default key",
			uuid:       realUUID,
			sku:        "PLUS",
			parentSet:  true,
			merchantID: nil,
			wantEgress: "merchant-default",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupPollDB(t)
			gate := &fakePollGate{enabled: true, slot: true}
			alerts := &fakePollAlerts{}
			var reader gptcontract.OrderSnapshotReader
			if !tc.readerNil {
				reader = &task10SubmitReader{sku: tc.sku, err: tc.readerErr}
			}
			svc := gptapplication.NewPollService(gptapplication.PollOptions{
				Store:    gptgormstore.New(db, testSubmitSecret),
				Merchant: &fakePollMerchant{},
				Cards:    &fakePollCards{},
				Gate:     gate,
				Alerts:   alerts,
				Reader:   reader,
				Now:      time.Now,
			})

			task := seedPollTask(t, db, gptdomain.StatusProcessing, tc.uuid)
			if tc.parentSet {
				parent := uint(5000 + task.ID)
				task.ParentOrderID = &parent
			}
			if tc.merchantID != nil {
				id := *tc.merchantID
				task.MerchantID = &id
			}
			if err := db.Save(task).Error; err != nil {
				t.Fatalf("save task routing fields: %v", err)
			}

			if err := svc.Poll(context.Background(), task.ID, 0); err != nil {
				t.Fatalf("poll: %v", err)
			}
			egress := gate.egressKeys()
			if len(egress) != 1 || egress[0] != tc.wantEgress {
				t.Fatalf("egress=%v want [%s]", egress, tc.wantEgress)
			}
			alerted := false
			for _, kind := range alerts.kinds {
				if kind == "task_channel_unavailable" {
					alerted = true
				}
			}
			if alerted != tc.wantAlert {
				t.Fatalf("channel alert=%v want %v; kinds=%v", alerted, tc.wantAlert, alerts.kinds)
			}
		})
	}
}

func task10PollUint(v uint) *uint { return &v }

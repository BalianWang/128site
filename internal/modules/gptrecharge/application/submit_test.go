package application_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	gptcrypto "github.com/dujiao-next/internal/crypto"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/dujiao-next/internal/shared/money"
)

const testSubmitSecret = "test-recharge-submit-secret-with-32-bytes-0123456789"

// defaultSubmitTargetEmail 是种子的授权目标邮箱；与联系方式同值不影响判别力，
// 专门验证"联系方式可换成手机号 / 异邮箱"的用例会显式改成不同值。
const defaultSubmitTargetEmail = "buyer@example.com"

// testOwnerActor 与 seedSubmitTask 落库的租户 / 摘要 / 版本一致，用于归属校验放行路径。
var testOwnerActor = gptcontract.Actor{TenantID: "main.example.test", BrowserDigest: "digest-A", AccessVersion: 0}

func setupSubmitDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_submit_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	// SQLite 单写者：连接池串行化事务，CAS 条件更新裁决同代次竞争，避免多写事务死锁。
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

// ---- 测试替身 ----

type fakeSubmitSnapshotReader struct{}

func (f *fakeSubmitSnapshotReader) GetRechargeOrderSnapshot(orderID uint) (gptcontract.OrderSnapshot, error) {
	return gptcontract.OrderSnapshot{OrderNo: fmt.Sprintf("RG-%d", orderID), SKUCode: "PLUS", Amount: "100.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"}, nil
}

type fakeSubmitMerchant struct {
	mu        sync.Mutex
	createN   int
	accepted  gptcontract.Accepted
	err       error
	lastInput gptcontract.CreateInput
}

func (f *fakeSubmitMerchant) VerifyGrant(_ context.Context, _ string) (gptcontract.Grant, error) {
	return gptcontract.Grant{}, gptcontract.ErrMerchantGrantNotConfigured
}

func (f *fakeSubmitMerchant) Create(_ context.Context, input gptcontract.CreateInput) (gptcontract.Accepted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createN++
	f.lastInput = input
	return f.accepted, f.err
}

func (f *fakeSubmitMerchant) Query(_ context.Context, _ []string) ([]gptcontract.Result, error) {
	return nil, nil
}

func (f *fakeSubmitMerchant) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createN
}

type fakeSubmitGate struct {
	mu       sync.Mutex
	enabled  bool
	slot     bool
	slotErr  error
	taken    int
	released int
}

func (g *fakeSubmitGate) SubmissionAllowed() bool { return g.enabled }

func (g *fakeSubmitGate) TakeMerchantSlot(_ context.Context, _ string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.taken++
	return g.slot, g.slotErr
}

func (g *fakeSubmitGate) ReleaseMerchantSlot(_ context.Context) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.released++
}

type fakeSubmitCards struct {
	card gptcontract.ReservedCard
	err  error
}

func (c *fakeSubmitCards) ReservedRechargeCard(_ uint) (gptcontract.ReservedCard, error) {
	return c.card, c.err
}

type fakeSubmitAlerts struct {
	mu      sync.Mutex
	items   []string
	details []string
}

func (a *fakeSubmitAlerts) AlertRecharge(kind string, _ uint, _ int, detail string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.items = append(a.items, kind)
	a.details = append(a.details, detail)
}

// detailTexts 返回全部告警详情，用于断言敏感原文没有流入告警。
func (a *fakeSubmitAlerts) detailTexts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.details...)
}

func (a *fakeSubmitAlerts) kinds() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.items...)
}

// manualReviewFailStore 让 MarkManualReview CAS 未命中，验证失败路径告警。
type manualReviewFailStore struct {
	*gptgormstore.Store
}

func (f *manualReviewFailStore) MarkManualReview(_ uint, _ uint64, _ int, _, _ string, _ time.Time) (bool, error) {
	return false, nil
}

// ---- 种子 ----

func ptr[T any](v T) *T { return &v }

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func seedSubmitTask(t *testing.T, db *gorm.DB, spec struct {
	status    gptdomain.Status
	attemptNo int
	parentID  uint
	childID   uint
	grant     bool
	target    bool
}) *gptdomain.Task {
	t.Helper()
	now := time.Now().UTC()
	task := &gptdomain.Task{
		TenantID:      "main.example.test",
		ParentOrderID: &spec.parentID,
		ChildOrderID:  spec.childID,
		RequestKey:    fmt.Sprintf("req-%d", spec.childID),
		Status:        spec.status,
		AttemptNo:     spec.attemptNo,
		BrowserDigest: "digest-A",
		AccessVersion: 0,
		Contact:       "buyer@example.com",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if spec.grant {
		task.GrantRefCiphertext = "grant-ciphertext"
		task.GrantExpiresAt = ptr(now.Add(time.Hour))
	}
	if spec.target {
		task.TargetAccountID = ptr("acct-1")
		task.TargetDigest = ptr("target-digest")
		task.ChallengeDigest = ptr("challenge-digest")
		task.ChallengeExpiresAt = ptr(now.Add(time.Hour))
		// 充值目标邮箱密文：提交必须以授权目标为上游 email，不得回退联系方式（缺陷 19）。
		task.TargetEmailCiphertext = encryptSubmitTargetEmail(t, defaultSubmitTargetEmail)
	}
	store := gptgormstore.New(db, testSubmitSecret)
	if err := store.CreateTask(task); err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	receipt := &gptdomain.Receipt{
		Provider:           "epay",
		MerchantAccount:    "merchant-001",
		ChannelTradeNo:     fmt.Sprintf("trade-%d", spec.childID),
		FulfillmentOrderID: &spec.parentID,
		Amount:             money.FromDecimal(decimal.NewFromInt(100)),
		Currency:           "CNY",
		Disposition:        gptdomain.ReceiptDispositionAttributed,
		EvidenceSource:     "callback",
	}
	if err := store.CreateReceipt(receipt); err != nil {
		t.Fatalf("seed receipt failed: %v", err)
	}
	return task
}

// encryptSubmitTargetEmail 用与仓储相同的派生密钥加密授权目标邮箱。
func encryptSubmitTargetEmail(t *testing.T, email string) string {
	t.Helper()
	ciphertext, err := gptcrypto.Encrypt(gptcrypto.DeriveKey(testSubmitSecret), strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		t.Fatalf("encrypt target email failed: %v", err)
	}
	return ciphertext
}

func newSubmitService(db *gorm.DB, m gptcontract.Merchant, gate gptcontract.SubmitGate, cards gptcontract.RechargeCardSource, alerts gptcontract.AlertSink) *gptapplication.SubmitService {
	return gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: m,
		Gate:     gate,
		Cards:    cards,
		Alerts:   alerts,
		Reader:   &fakeSubmitSnapshotReader{},
		Secret:   testSubmitSecret,
		Now:      time.Now().UTC,
	})
}

func reloadSubmitTask(t *testing.T, db *gorm.DB, id uint) gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	if err := db.First(&task, id).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	return task
}

func TestRechargeSubmit(t *testing.T) {
	ctx := context.Background()

	t.Run("two_workers_same_generation_only_one_outbound", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-1", CardKey: "PLUS-1", OrderType: "card_key", PlanType: "plus"}}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 11, SKUID: 21, CardKey: "PLUS-cdk-1"}}
		svc := newSubmitService(db, merchant, gate, cards, nil)

		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1001, childID: 2001, grant: true, target: true})

		var wg sync.WaitGroup
		results := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results <- svc.Submit(ctx, task.ID, 0)
			}()
		}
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
		if winners != 1 || losers != 1 {
			t.Fatalf("expected one winner one loser, got winners=%d losers=%d", winners, losers)
		}
		if merchant.calls() != 1 {
			t.Fatalf("merchant Create must be called exactly once, got %d", merchant.calls())
		}

		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.Status != gptdomain.StatusProcessing {
			t.Fatalf("winner task must be processing, got %s", reloaded.Status)
		}
		if reloaded.UpstreamUUID == nil || *reloaded.UpstreamUUID != "UP-1" {
			t.Fatalf("accepted UUID must be persisted, got %+v", reloaded.UpstreamUUID)
		}
		// 受理后授权引用与挑战必须擦除。
		if reloaded.GrantRefCiphertext != "" || reloaded.GrantExpiresAt != nil {
			t.Fatalf("grant must be erased after acceptance: %+v", reloaded)
		}
		if reloaded.ChallengeDigest != nil || reloaded.TargetAccountID != nil {
			t.Fatalf("challenge/target must be erased after acceptance: %+v", reloaded)
		}
		if reloaded.IdempotencyKey == nil || *reloaded.IdempotencyKey == "" {
			t.Fatalf("generation idempotency key must be persisted")
		}
	})

	t.Run("disabled_gate_rejects_new_submission_without_outbound", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-2", OrderType: "card_key", PlanType: "plus"}}
		gate := &fakeSubmitGate{enabled: false, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-cdk-2"}}
		svc := newSubmitService(db, merchant, gate, cards, nil)

		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1002, childID: 2002, grant: true, target: true})

		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitDisabled) {
			t.Fatalf("disabled gate must reject, got %v", err)
		}
		if merchant.calls() != 0 {
			t.Fatalf("disabled gate must not call merchant, calls=%d", merchant.calls())
		}
		if reloaded := reloadSubmitTask(t, db, task.ID); reloaded.Status != gptdomain.StatusQueued {
			t.Fatalf("task must stay queued, got %s", reloaded.Status)
		}

		// 闸门端口缺失同样按关闭处理，不得默认放行。
		svcNoGate := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
			Store:    gptgormstore.New(db, testSubmitSecret),
			Merchant: merchant,
			Cards:    cards,
			Reader:   &fakeSubmitSnapshotReader{},
			Secret:   testSubmitSecret,
			Now:      time.Now().UTC,
		})
		if err := svcNoGate.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitDisabled) {
			t.Fatalf("missing gate must reject, got %v", err)
		}
		if merchant.calls() != 0 {
			t.Fatalf("missing gate must not call merchant, calls=%d", merchant.calls())
		}
	})

	t.Run("quota_busy_keeps_task_queued", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-3", OrderType: "card_key", PlanType: "plus"}}
		gate := &fakeSubmitGate{enabled: true, slot: false}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-cdk-3"}}
		svc := newSubmitService(db, merchant, gate, cards, nil)

		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1003, childID: 2003, grant: true, target: true})

		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitBusy) {
			t.Fatalf("quota busy must be reported, got %v", err)
		}
		if merchant.calls() != 0 {
			t.Fatalf("busy slot must not call merchant, calls=%d", merchant.calls())
		}
		if reloaded := reloadSubmitTask(t, db, task.ID); reloaded.Status != gptdomain.StatusQueued {
			t.Fatalf("task must stay queued, got %s", reloaded.Status)
		}
	})

	t.Run("upstream_error_marks_manual_review_without_replay", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{err: gptcontract.ErrMerchantRejected}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-cdk-4"}}
		alerts := &fakeSubmitAlerts{}
		svc := newSubmitService(db, merchant, gate, cards, alerts)

		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1004, childID: 2004, grant: true, target: true})

		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptcontract.ErrMerchantRejected) {
			t.Fatalf("upstream error must surface, got %v", err)
		}
		if merchant.calls() != 1 {
			t.Fatalf("no replay: Create must be called once, got %d", merchant.calls())
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.Status != gptdomain.StatusManualReview {
			t.Fatalf("unknown upstream result must go manual_review, got %s", reloaded.Status)
		}
		if reloaded.FrozenReason == "" {
			t.Fatalf("manual review must carry a frozen reason")
		}
		if len(alerts.kinds()) == 0 {
			t.Fatalf("unknown submit must raise an alert")
		}
	})

	t.Run("upstream_error_detail_is_sanitized", func(t *testing.T) {
		db := setupSubmitDB(t)
		const secret = "PLUS-SECRET-CARDKEY"
		const email = "buyer@example.com"
		// 适配器即使把上游原文包进错误，落库留证与告警也只能拿到安全描述。
		merchant := &fakeSubmitMerchant{err: fmt.Errorf("%w: upstream echo %s / %s", gptcontract.ErrMerchantRejected, secret, email)}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: secret}}
		alerts := &fakeSubmitAlerts{}
		svc := newSubmitService(db, merchant, gate, cards, alerts)

		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1009, childID: 2009, grant: true, target: true})

		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptcontract.ErrMerchantRejected) {
			t.Fatalf("upstream error must surface, got %v", err)
		}
		details := alerts.detailTexts()
		if len(details) == 0 {
			t.Fatal("unknown submit must raise an alert")
		}
		for _, detail := range details {
			for _, forbidden := range []string{secret, email, "upstream echo"} {
				if strings.Contains(detail, forbidden) {
					t.Fatalf("alert detail must not echo upstream content %q, got %q", forbidden, detail)
				}
			}
		}
		// 事件留证同样不得带原文。
		var events []gptdomain.Event
		if err := db.Where("task_id = ?", task.ID).Find(&events).Error; err != nil {
			t.Fatalf("load events failed: %v", err)
		}
		if len(events) == 0 {
			t.Fatal("manual review must append an event")
		}
		for _, event := range events {
			for _, forbidden := range []string{secret, email, "upstream echo"} {
				if strings.Contains(event.EvidenceRef, forbidden) {
					t.Fatalf("event evidence must not echo upstream content %q, got %q", forbidden, event.EvidenceRef)
				}
			}
		}
	})

	t.Run("missing_uuid_marks_manual_review_no_replay", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "", CardKey: "PLUS-5"}}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-cdk-5"}}
		svc := newSubmitService(db, merchant, gate, cards, nil)

		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1005, childID: 2005, grant: true, target: true})

		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitInvalid) {
			t.Fatalf("missing UUID must be invalid, got %v", err)
		}
		if merchant.calls() != 1 {
			t.Fatalf("no replay: Create must be called once, got %d", merchant.calls())
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.Status != gptdomain.StatusManualReview {
			t.Fatalf("missing UUID must go manual_review, got %s", reloaded.Status)
		}
		if reloaded.UpstreamUUID != nil {
			t.Fatalf("no UUID must be bound, got %+v", reloaded.UpstreamUUID)
		}
	})

	t.Run("crashed_after_claim_resolves_to_manual_review_not_queued", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-cdk-6"}}
		svc := newSubmitService(db, merchant, gate, cards, nil)

		// Worker 已领取到 submitting 后崩溃（或租约过期）：本地无受理事实。
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusSubmitting, attemptNo: 0, parentID: 1006, childID: 2006, grant: true, target: true})

		if err := svc.ResolveUnknown(ctx, task.ID, 0, "lease_expired"); err != nil {
			t.Fatalf("resolve unknown must succeed: %v", err)
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.Status != gptdomain.StatusManualReview {
			t.Fatalf("crashed claim must go manual_review, got %s", reloaded.Status)
		}
		// 租约过期不得恢复成 queued 等待重发。
		if reloaded.Status == gptdomain.StatusQueued {
			t.Fatalf("expired submitting must not return to queued")
		}
		if merchant.calls() != 0 {
			t.Fatalf("resolving unknown must not call merchant, calls=%d", merchant.calls())
		}
	})

	t.Run("stale_attempt_rejected_without_overwrite", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-7", OrderType: "card_key", PlanType: "plus"}}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-cdk-7"}}
		svc := newSubmitService(db, merchant, gate, cards, nil)

		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 3, parentID: 1007, childID: 2007, grant: true, target: true})

		// 旧代次（attempt=1）的迟到投递不得作用于当前代次 3。
		if err := svc.Submit(ctx, task.ID, 1); !errors.Is(err, gptapplication.ErrStaleAttempt) {
			t.Fatalf("stale attempt must be rejected, got %v", err)
		}
		if merchant.calls() != 0 {
			t.Fatalf("stale attempt must not call merchant, calls=%d", merchant.calls())
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.AttemptNo != 3 || reloaded.Status != gptdomain.StatusQueued {
			t.Fatalf("row must remain unchanged: %+v", reloaded)
		}
	})

	t.Run("can_change_account_requires_all_verified_evidence", func(t *testing.T) {
		valid := gptcontract.AttemptProof{
			EvidenceSource:   gptcontract.EvidenceMerchantQuery,
			TaskID:           1,
			AttemptNo:        1,
			NoOrderCreated:   true,
			CardNotConsumed:  true,
			GrantTerminated:  true,
			NoPendingAttempt: true,
		}
		if !gptcontract.CanChangeAccount(valid) {
			t.Fatalf("full evidence must allow account change")
		}

		missing := []gptcontract.AttemptProof{
			{EvidenceSource: gptcontract.EvidenceMerchantQuery, NoOrderCreated: false, CardNotConsumed: true, GrantTerminated: true, NoPendingAttempt: true},
			{EvidenceSource: gptcontract.EvidenceMerchantQuery, NoOrderCreated: true, CardNotConsumed: false, GrantTerminated: true, NoPendingAttempt: true},
			{EvidenceSource: gptcontract.EvidenceMerchantQuery, NoOrderCreated: true, CardNotConsumed: true, GrantTerminated: false, NoPendingAttempt: true},
			{EvidenceSource: gptcontract.EvidenceMerchantQuery, NoOrderCreated: true, CardNotConsumed: true, GrantTerminated: true, NoPendingAttempt: false},
			{EvidenceSource: "", NoOrderCreated: true, CardNotConsumed: true, GrantTerminated: true, NoPendingAttempt: true},
			{EvidenceSource: "admin_note", NoOrderCreated: true, CardNotConsumed: true, GrantTerminated: true, NoPendingAttempt: true},
		}
		for i, proof := range missing {
			if gptcontract.CanChangeAccount(proof) {
				t.Fatalf("proof %d must not allow account change", i)
			}
		}
	})

	t.Run("account_change_revokes_grant_and_advances_generation", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 31, SKUID: 41, CardKey: "PLUS-cdk-8"}}
		svc := newSubmitService(db, merchant, gate, cards, nil)

		// 本地事实：授权已终止（密文清空）、预留卡仍在、未建单、无在途。
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusAwaitingAuth, attemptNo: 1, parentID: 1008, childID: 2008, grant: false, target: true})

		if err := svc.RequestAccountChange(ctx, *task.ParentOrderID, testOwnerActor); err != nil {
			t.Fatalf("account change must succeed: %v", err)
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.Status != gptdomain.StatusAwaitingAuth {
			t.Fatalf("account change must return to awaiting_auth, got %s", reloaded.Status)
		}
		if reloaded.AttemptNo != 2 {
			t.Fatalf("generation must advance, got %d", reloaded.AttemptNo)
		}
		if reloaded.GrantRefCiphertext != "" || reloaded.GrantExpiresAt != nil || reloaded.ChallengeDigest != nil {
			t.Fatalf("old challenge/grant must be revoked: %+v", reloaded)
		}
		if reloaded.TargetAccountID != nil || reloaded.TargetDigest != nil {
			t.Fatalf("old target must be cleared: %+v", reloaded)
		}
	})

	t.Run("account_change_denied_when_local_fact_missing", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		svc := newSubmitService(db, merchant, gate, &fakeSubmitCards{}, nil)

		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusAwaitingAuth, attemptNo: 1, parentID: 1009, childID: 2009, grant: true, target: true})

		if err := svc.RequestAccountChange(ctx, *task.ParentOrderID, testOwnerActor); !errors.Is(err, gptapplication.ErrChangeAccountDenied) {
			t.Fatalf("missing local fact must be denied, got %v", err)
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.AttemptNo != 1 || reloaded.Status != gptdomain.StatusAwaitingAuth {
			t.Fatalf("row must remain unchanged: %+v", reloaded)
		}
		if reloaded.GrantRefCiphertext == "" {
			t.Fatalf("old grant must remain after denied change")
		}
	})

	validCards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 31, SKUID: 41, CardKey: "PLUS-cdk-9"}}

	t.Run("account_change_denied_when_order_already_created", func(t *testing.T) {
		db := setupSubmitDB(t)
		svc := newSubmitService(db, &fakeSubmitMerchant{}, &fakeSubmitGate{enabled: true, slot: true}, validCards, nil)
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusAwaitingAuth, attemptNo: 1, parentID: 1011, childID: 2011, grant: false, target: false})
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("upstream_uuid", "UP-11").Error; err != nil {
			t.Fatalf("seed uuid: %v", err)
		}
		if err := svc.RequestAccountChange(ctx, *task.ParentOrderID, testOwnerActor); !errors.Is(err, gptapplication.ErrChangeAccountDenied) {
			t.Fatalf("existing order must be denied, got %v", err)
		}
		if reloaded := reloadSubmitTask(t, db, task.ID); reloaded.AttemptNo != 1 || reloaded.UpstreamUUID == nil {
			t.Fatalf("row must remain unchanged after denial: %+v", reloaded)
		}
	})

	t.Run("account_change_denied_when_card_consumed", func(t *testing.T) {
		db := setupSubmitDB(t)
		svc := newSubmitService(db, &fakeSubmitMerchant{}, &fakeSubmitGate{enabled: true, slot: true}, &fakeSubmitCards{}, nil)
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusAwaitingAuth, attemptNo: 1, parentID: 1012, childID: 2012, grant: false, target: false})
		if err := svc.RequestAccountChange(ctx, *task.ParentOrderID, testOwnerActor); !errors.Is(err, gptapplication.ErrChangeAccountDenied) {
			t.Fatalf("consumed card must be denied, got %v", err)
		}
		if reloaded := reloadSubmitTask(t, db, task.ID); reloaded.AttemptNo != 1 {
			t.Fatalf("row must remain unchanged after denial: %+v", reloaded)
		}
	})

	t.Run("account_change_denied_when_grant_not_revoked", func(t *testing.T) {
		db := setupSubmitDB(t)
		svc := newSubmitService(db, &fakeSubmitMerchant{}, &fakeSubmitGate{enabled: true, slot: true}, validCards, nil)
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusAwaitingAuth, attemptNo: 1, parentID: 1013, childID: 2013, grant: true, target: false})
		if err := svc.RequestAccountChange(ctx, *task.ParentOrderID, testOwnerActor); !errors.Is(err, gptapplication.ErrChangeAccountDenied) {
			t.Fatalf("active grant must be denied, got %v", err)
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.AttemptNo != 1 || reloaded.GrantRefCiphertext == "" {
			t.Fatalf("grant must remain and generation must not advance: %+v", reloaded)
		}
	})

	t.Run("account_change_denied_when_attempt_in_flight", func(t *testing.T) {
		db := setupSubmitDB(t)
		svc := newSubmitService(db, &fakeSubmitMerchant{}, &fakeSubmitGate{enabled: true, slot: true}, validCards, nil)
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusSubmitting, attemptNo: 1, parentID: 1014, childID: 2014, grant: false, target: false})
		if err := svc.RequestAccountChange(ctx, *task.ParentOrderID, testOwnerActor); !errors.Is(err, gptapplication.ErrChangeAccountDenied) {
			t.Fatalf("in-flight attempt must be denied, got %v", err)
		}
		if reloaded := reloadSubmitTask(t, db, task.ID); reloaded.AttemptNo != 1 || reloaded.Status != gptdomain.StatusSubmitting {
			t.Fatalf("row must remain unchanged after denial: %+v", reloaded)
		}
	})

	t.Run("account_change_rejected_when_actor_mismatched_with_zero_side_effect", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{}
		svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true},
			&fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 31, SKUID: 41, CardKey: "PLUS-cdk-i1"}}, nil)
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusAwaitingAuth, attemptNo: 1, parentID: 1016, childID: 2016, grant: true, target: true})

		before := reloadSubmitTask(t, db, task.ID)
		denied := []gptcontract.Actor{
			{TenantID: "main.example.test", BrowserDigest: "digest-B", AccessVersion: 0},  // 摘要不符
			{TenantID: "main.example.test", BrowserDigest: "digest-A", AccessVersion: 1},  // 版本过期
			{TenantID: "other.example.test", BrowserDigest: "digest-A", AccessVersion: 0}, // 租户不符
		}
		for _, actor := range denied {
			err := svc.RequestAccountChange(ctx, *task.ParentOrderID, actor)
			if !errors.Is(err, gptapplication.ErrAccessDenied) {
				t.Fatalf("actor %+v must be denied with ErrAccessDenied, got %v", actor, err)
			}
			if merchant.calls() != 0 {
				t.Fatalf("denied actor must not call merchant, calls=%d", merchant.calls())
			}
			after := reloadSubmitTask(t, db, task.ID)
			if after.AttemptNo != before.AttemptNo || after.Status != before.Status ||
				after.GrantRefCiphertext != before.GrantRefCiphertext ||
				derefStr(after.ChallengeDigest) != derefStr(before.ChallengeDigest) ||
				derefStr(after.TargetDigest) != derefStr(before.TargetDigest) ||
				derefStr(after.TargetAccountID) != derefStr(before.TargetAccountID) {
				t.Fatalf("zero side effect violated for actor %+v:\nbefore=%+v\nafter=%+v", actor, before, after)
			}
		}
	})

	t.Run("gate_slot_error_keeps_task_queued", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-15", OrderType: "card_key", PlanType: "plus"}}
		gate := &fakeSubmitGate{enabled: true, slot: true, slotErr: errors.New("slot store unavailable")}
		svc := newSubmitService(db, merchant, gate, &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-cdk-15"}}, nil)
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1015, childID: 2015, grant: true, target: true})
		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitBusy) {
			t.Fatalf("slot error must be busy, got %v", err)
		}
		if merchant.calls() != 0 {
			t.Fatalf("slot error must not call merchant, calls=%d", merchant.calls())
		}
		if reloaded := reloadSubmitTask(t, db, task.ID); reloaded.Status != gptdomain.StatusQueued {
			t.Fatalf("task must stay queued, got %s", reloaded.Status)
		}
	})

	t.Run("manual_review_failure_raises_alert", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{err: gptcontract.ErrMerchantRejected}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		alerts := &fakeSubmitAlerts{}
		realStore := gptgormstore.New(db, testSubmitSecret)
		svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
			Store:    &manualReviewFailStore{Store: realStore},
			Merchant: merchant,
			Gate:     gate,
			Cards:    &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-cdk-16"}},
			Alerts:   alerts,
			Reader:   &fakeSubmitSnapshotReader{},
			Secret:   testSubmitSecret,
			Now:      time.Now().UTC,
		})
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1016, childID: 2016, grant: true, target: true})
		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptcontract.ErrMerchantRejected) {
			t.Fatalf("upstream error must surface, got %v", err)
		}
		found := false
		for _, kind := range alerts.kinds() {
			if kind == "manual_review_failed" {
				found = true
			}
		}
		if !found {
			t.Fatalf("manual review store failure must raise alert, kinds=%v", alerts.kinds())
		}
	})

	t.Run("late_old_generation_success_is_frozen_without_overwriting_current", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		alerts := &fakeSubmitAlerts{}
		svc := newSubmitService(db, merchant, gate, &fakeSubmitCards{}, alerts)

		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusProcessing, attemptNo: 2, parentID: 1010, childID: 2010, grant: false, target: false})
		// 当前代次已绑定 UUID。
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Updates(map[string]any{"upstream_uuid": "UP-9"}).Error; err != nil {
			t.Fatalf("seed uuid: %v", err)
		}

		if err := svc.RecordLateEvidence(ctx, task.ID, 1, "late_success", "UP-1-old"); err != nil {
			t.Fatalf("record late evidence must succeed: %v", err)
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.AttemptNo != 2 {
			t.Fatalf("current generation must not be replaced, got %d", reloaded.AttemptNo)
		}
		if reloaded.UpstreamUUID == nil || *reloaded.UpstreamUUID != "UP-9" {
			t.Fatalf("current UUID must not be overwritten, got %+v", reloaded.UpstreamUUID)
		}
		if reloaded.FrozenReason == "" {
			t.Fatalf("late conflict must freeze the task")
		}
		if len(alerts.kinds()) == 0 {
			t.Fatalf("late success must raise an alert")
		}

		// 脱敏证据事件必须落库（旧代次 1），且不覆盖当前 UUID。
		late := findLateEvent(t, db, task.ID, 1)
		if late.EvidenceRef != "UP-1-old" {
			t.Fatalf("evidence ref must be persisted, got %q", late.EvidenceRef)
		}

		// 重复迟到回执按 task+attempt 去重，不重复写事件。
		if err := svc.RecordLateEvidence(ctx, task.ID, 1, "late_success", "UP-1-old"); err != nil {
			t.Fatalf("duplicate late evidence must not error: %v", err)
		}
		if countLateEvents(t, db, task.ID) != 1 {
			t.Fatalf("duplicate late event must be deduped")
		}
	})
}

func findLateEvent(t *testing.T, db *gorm.DB, taskID uint, attemptNo int) gptdomain.Event {
	t.Helper()
	var events []gptdomain.Event
	if err := db.Where("task_id = ?", taskID).Order("id").Find(&events).Error; err != nil {
		t.Fatalf("query events failed: %v", err)
	}
	for i := range events {
		if events[i].Event == "late_evidence" && events[i].AttemptNo == attemptNo {
			return events[i]
		}
	}
	t.Fatalf("late_evidence event for attempt %d not found", attemptNo)
	return gptdomain.Event{}
}

func countLateEvents(t *testing.T, db *gorm.DB, taskID uint) int {
	t.Helper()
	var count int64
	if err := db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", taskID, "late_evidence").Count(&count).Error; err != nil {
		t.Fatalf("count events failed: %v", err)
	}
	return int(count)
}

// TestRechargeSubmitRequiresFreshAuthorization 守住缺陷 07：queued 任务的授权失效
// （过期 / 被找回转移或换号清空）时必须受控退回 awaiting_auth 并推进代次，不能永远卡在
// queued 反复重试，也不能凭旧代次继续领取。
func TestRechargeSubmitRequiresFreshAuthorization(t *testing.T) {
	ctx := context.Background()

	t.Run("expired_grant_requeues_authorization", func(t *testing.T) {
		db := setupSubmitDB(t)
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 5, parentID: 5201, childID: 6201, grant: true, target: true})
		expired := time.Now().UTC().Add(-time.Minute)
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("grant_expires_at", expired).Error; err != nil {
			t.Fatalf("expire grant failed: %v", err)
		}
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-1", CardKey: "PLUS-1", OrderType: "card_key", PlanType: "plus"}}
		alerts := &fakeSubmitAlerts{}
		svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, &fakeSubmitCards{}, alerts)

		if err := svc.Submit(ctx, task.ID, 5); !errors.Is(err, gptapplication.ErrSubmitInvalid) {
			t.Fatalf("err=%v, want ErrSubmitInvalid", err)
		}
		if merchant.calls() != 0 {
			t.Fatalf("merchant calls=%d, must not reach upstream without fresh grant", merchant.calls())
		}
		after := reloadSubmitTask(t, db, task.ID)
		if after.Status != gptdomain.StatusAwaitingAuth {
			t.Fatalf("status=%q, want awaiting_auth", after.Status)
		}
		if after.AttemptNo != 6 {
			t.Fatalf("attempt_no=%d, want 6 (generation advanced)", after.AttemptNo)
		}
		if after.GrantRefCiphertext != "" || after.GrantExpiresAt != nil {
			t.Fatalf("requeue must clear grant, got %+v", after)
		}
		if kinds := alerts.kinds(); len(kinds) == 0 || kinds[0] != "requeue_authorization" {
			t.Fatalf("alerts=%v, want requeue_authorization", kinds)
		}

		// 旧代次的迟到投递：代次复核拒绝，不会再动任务。
		if err := svc.Submit(ctx, task.ID, 5); !errors.Is(err, gptapplication.ErrStaleAttempt) {
			t.Fatalf("stale delivery err=%v, want ErrStaleAttempt", err)
		}
	})

	t.Run("missing_grant_requeues_authorization", func(t *testing.T) {
		db := setupSubmitDB(t)
		task := seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 2, parentID: 5202, childID: 6202, grant: false, target: false})
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-2", CardKey: "PLUS-2", OrderType: "card_key", PlanType: "plus"}}
		svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, &fakeSubmitCards{}, &fakeSubmitAlerts{})

		if err := svc.Submit(ctx, task.ID, 2); !errors.Is(err, gptapplication.ErrSubmitInvalid) {
			t.Fatalf("err=%v, want ErrSubmitInvalid", err)
		}
		if merchant.calls() != 0 {
			t.Fatalf("merchant calls=%d, must not submit without grant", merchant.calls())
		}
		after := reloadSubmitTask(t, db, task.ID)
		if after.Status != gptdomain.StatusAwaitingAuth || after.AttemptNo != 3 {
			t.Fatalf("status=%q attempt=%d, want awaiting_auth/3", after.Status, after.AttemptNo)
		}
	})
}

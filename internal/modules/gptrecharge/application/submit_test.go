package application_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/dujiao-next/internal/shared/jsonmap"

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
var testOwnerActor = gptcontract.Actor{TenantID: "main.example.test", BrowserDigest: "digest-A"}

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
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}, &gptdomain.Session{}); err != nil {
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
	queryN    int
	accepted  gptcontract.Accepted
	err       error
	lastInput gptcontract.CreateInput
	queryIDs  []string
}

func (f *fakeSubmitMerchant) Create(_ context.Context, input gptcontract.CreateInput) (gptcontract.Accepted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createN++
	f.lastInput = input
	accepted := f.accepted
	if accepted.CardKey == "" {
		// 真实契约在 card_key 模式会原样回显本次使用的 CDK（merchant-api.md「下单」段）；
		// 夹具默认照此回显，需要构造"回错卡"的用例再显式指定。
		accepted.CardKey = input.CardKey
	}
	return accepted, f.err
}

func (f *fakeSubmitMerchant) Query(_ context.Context, ids []string) ([]gptcontract.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryN++
	f.queryIDs = append([]string{}, ids...)
	return nil, nil
}

func (f *fakeSubmitMerchant) queries() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queryN, append([]string{}, f.queryIDs...)
}

func (f *fakeSubmitMerchant) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createN
}

func (f *fakeSubmitMerchant) last() gptcontract.CreateInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastInput
}

type fakeSubmitGate struct {
	mu       sync.Mutex
	enabled  bool
	slot     bool
	slotErr  error
	taken    int
	released int
	// egress 记录每次取槽的通道分区键（Task 10）；order 可选记录快照读取 / 取槽先后。
	egress []string
	order  *task10CallOrder
}

func (g *fakeSubmitGate) SubmissionAllowed() bool { return g.enabled }

func (g *fakeSubmitGate) TakeMerchantSlot(_ context.Context, egress string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.taken++
	g.egress = append(g.egress, egress)
	if g.order != nil {
		g.order.append("slot:" + egress)
	}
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

func (c *fakeSubmitCards) IsolateReservedCard(_, _ uint) error { return nil }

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

func (f *manualReviewFailStore) MarkManualReview(_ uint, _ uint64, _ int, _, _ string, _ gptdomain.FailureEvidence, _ time.Time) (bool, error) {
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
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-1", CardKey: "PLUS-cdk-1", OrderType: "card_key", PlanType: "plus"}}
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

// fakeSubmitQueue 记录编排服务发出的即时投递，用于锁定"受理即投查询"（缺陷 38）。
type fakeSubmitQueue struct {
	mu       sync.Mutex
	enqueued []fakeSubmitEnqueue
	err      error
}

type fakeSubmitEnqueue struct {
	Kind    string
	TaskID  uint
	Attempt int
	Delay   time.Duration
}

func (q *fakeSubmitQueue) EnqueueSubmit(taskID uint, attempt int, delay time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.enqueued = append(q.enqueued, fakeSubmitEnqueue{Kind: "submit", TaskID: taskID, Attempt: attempt, Delay: delay})
	return q.err
}

func (q *fakeSubmitQueue) EnqueueQuery(taskID uint, attempt int, delay time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.enqueued = append(q.enqueued, fakeSubmitEnqueue{Kind: "query", TaskID: taskID, Attempt: attempt, Delay: delay})
	return q.err
}

func (q *fakeSubmitQueue) EnqueueReconcile() error { return nil }

func (q *fakeSubmitQueue) items() []fakeSubmitEnqueue {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]fakeSubmitEnqueue(nil), q.enqueued...)
}

// TestRechargeSubmitPreClaimDefer 锁定"领取前暂时失败"的落库口径（缺陷 38）：
// 只推后下次动作时间，任务保持 queued、代次 / 版本不动，绝不消耗额度或改写事实。
func TestRechargeSubmitPreClaimDefer(t *testing.T) {
	ctx := context.Background()
	seed := func(t *testing.T, db *gorm.DB) *gptdomain.Task {
		t.Helper()
		return seedSubmitTask(t, db, struct {
			status    gptdomain.Status
			attemptNo int
			parentID  uint
			childID   uint
			grant     bool
			target    bool
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1101, childID: 2101, grant: true, target: true})
	}
	assertDeferred := func(t *testing.T, db *gorm.DB, task *gptdomain.Task, before time.Time) {
		t.Helper()
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.Status != gptdomain.StatusQueued {
			t.Fatalf("pre-claim defer must keep task queued, got %s", reloaded.Status)
		}
		if reloaded.Version != task.Version || reloaded.AttemptNo != task.AttemptNo {
			t.Fatalf("pre-claim defer must not touch generation: %+v", reloaded)
		}
		if reloaded.NextActionAt == nil {
			t.Fatalf("pre-claim defer must schedule next action")
		}
		// 退避窗口须明显长于一次立即重试，又明显短于分钟级扫描。
		if reloaded.NextActionAt.Before(before.Add(10 * time.Second)) {
			t.Fatalf("next action too early: %v", reloaded.NextActionAt)
		}
		if reloaded.NextActionAt.After(before.Add(2 * time.Minute)) {
			t.Fatalf("next action too late: %v", reloaded.NextActionAt)
		}
	}

	t.Run("quota_exhausted_schedules_next_action", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{}
		gate := &fakeSubmitGate{enabled: true, slot: false}
		svc := newSubmitService(db, merchant, gate, &fakeSubmitCards{}, nil)
		task := seed(t, db)
		before := time.Now().UTC()

		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitBusy) {
			t.Fatalf("exhausted quota must report busy, got %v", err)
		}
		if merchant.calls() != 0 {
			t.Fatalf("busy quota must not call merchant, calls=%d", merchant.calls())
		}
		assertDeferred(t, db, task, before)
	})

	t.Run("slot_error_schedules_next_action", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{}
		gate := &fakeSubmitGate{enabled: true, slot: true, slotErr: errors.New("limiter store unavailable")}
		svc := newSubmitService(db, merchant, gate, &fakeSubmitCards{}, nil)
		task := seed(t, db)
		before := time.Now().UTC()

		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitBusy) {
			t.Fatalf("limiter error must report busy, got %v", err)
		}
		if merchant.calls() != 0 {
			t.Fatalf("limiter error must not call merchant, calls=%d", merchant.calls())
		}
		assertDeferred(t, db, task, before)
	})

	t.Run("submission_switch_off_schedules_next_action", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{}
		gate := &fakeSubmitGate{enabled: false, slot: true}
		svc := newSubmitService(db, merchant, gate, &fakeSubmitCards{}, nil)
		task := seed(t, db)
		before := time.Now().UTC()

		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitDisabled) {
			t.Fatalf("closed switch must report disabled, got %v", err)
		}
		if gate.taken != 0 {
			t.Fatalf("closed switch must not take quota, taken=%d", gate.taken)
		}
		assertDeferred(t, db, task, before)
	})

	t.Run("alert_when_defer_write_fails", func(t *testing.T) {
		db := setupSubmitDB(t)
		alerts := &fakeSubmitAlerts{}
		svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
			Store:    &scheduleFailStore{Store: gptgormstore.New(db, testSubmitSecret), err: errors.New("schedule write failed")},
			Merchant: &fakeSubmitMerchant{},
			Gate:     &fakeSubmitGate{enabled: true, slot: false},
			Cards:    &fakeSubmitCards{},
			Alerts:   alerts,
			Reader:   &fakeSubmitSnapshotReader{},
			Secret:   testSubmitSecret,
			Now:      time.Now().UTC,
		})
		task := seed(t, db)
		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitBusy) {
			t.Fatalf("defer write failure must still report busy, got %v", err)
		}
		if !containsKind(alerts.kinds(), "submit_defer_failed") {
			t.Fatalf("failed defer must raise submit_defer_failed, got %v", alerts.kinds())
		}
		// 写库失败与 CAS 未命中必须是两个信号：前者是故障，后者是并发作废。
		if containsKind(alerts.kinds(), "submit_defer_skipped") {
			t.Fatalf("write failure must not be reported as cas miss, got %v", alerts.kinds())
		}
	})

	t.Run("alert_when_defer_cas_misses", func(t *testing.T) {
		db := setupSubmitDB(t)
		alerts := &fakeSubmitAlerts{}
		svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
			Store:    &scheduleFailStore{Store: gptgormstore.New(db, testSubmitSecret), miss: true},
			Merchant: &fakeSubmitMerchant{},
			Gate:     &fakeSubmitGate{enabled: true, slot: false},
			Cards:    &fakeSubmitCards{},
			Alerts:   alerts,
			Reader:   &fakeSubmitSnapshotReader{},
			Secret:   testSubmitSecret,
			Now:      time.Now().UTC,
		})
		task := seed(t, db)
		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitBusy) {
			t.Fatalf("cas miss must still report busy, got %v", err)
		}
		if !containsKind(alerts.kinds(), "submit_defer_skipped") {
			t.Fatalf("cas miss must raise submit_defer_skipped, got %v", alerts.kinds())
		}
		if containsKind(alerts.kinds(), "submit_defer_failed") {
			t.Fatalf("cas miss must not be reported as write failure, got %v", alerts.kinds())
		}
	})
}

// scheduleFailStore 让下次动作写入失败（err）或 CAS 未命中（miss），
// 验证"写库故障"与"并发作废"被区分成两个信号（缺陷 38）。
type scheduleFailStore struct {
	*gptgormstore.Store
	err  error
	miss bool
}

func (s *scheduleFailStore) ScheduleNextAction(_ uint, _ uint64, _, _ time.Time) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	if s.miss {
		return false, nil
	}
	return true, nil
}

// containsKind 判断告警类型集合是否包含指定类型。
func containsKind(kinds []string, want string) bool {
	for _, kind := range kinds {
		if kind == want {
			return true
		}
	}
	return false
}

// TestRechargeSubmitAcceptedEnqueuesQuery 锁定"受理即投查询"（缺陷 38）：
// 受理事实落库后立刻排一次查询，不必等分钟级扫描；投递失败不得影响受理结果。
func TestRechargeSubmitAcceptedEnqueuesQuery(t *testing.T) {
	ctx := context.Background()

	t.Run("accepted_schedules_immediate_query", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-Q1", OrderType: "card_key", PlanType: "plus"}}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 11, SKUID: 21, CardKey: "PLUS-cdk-q1"}}
		jobQueue := &fakeSubmitQueue{}
		svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
			Store:    gptgormstore.New(db, testSubmitSecret),
			Merchant: merchant,
			Gate:     gate,
			Cards:    cards,
			Reader:   &fakeSubmitSnapshotReader{},
			Queue:    jobQueue,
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
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1102, childID: 2102, grant: true, target: true})

		if err := svc.Submit(ctx, task.ID, 0); err != nil {
			t.Fatalf("submit failed: %v", err)
		}
		items := jobQueue.items()
		if len(items) != 1 {
			t.Fatalf("accepted submit must enqueue exactly one query, got %+v", items)
		}
		if items[0].Kind != "query" || items[0].TaskID != task.ID || items[0].Attempt != task.AttemptNo {
			t.Fatalf("query must target the same task/generation, got %+v", items[0])
		}
		if items[0].Delay <= 0 || items[0].Delay > 30*time.Second {
			t.Fatalf("query delay must be a short backoff, got %v", items[0].Delay)
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.Status != gptdomain.StatusProcessing {
			t.Fatalf("task must be processing after acceptance, got %s", reloaded.Status)
		}
	})

	t.Run("enqueue_failure_does_not_change_acceptance", func(t *testing.T) {
		db := setupSubmitDB(t)
		merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-Q2", OrderType: "card_key", PlanType: "plus"}}
		gate := &fakeSubmitGate{enabled: true, slot: true}
		cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 12, SKUID: 22, CardKey: "PLUS-cdk-q2"}}
		alerts := &fakeSubmitAlerts{}
		jobQueue := &fakeSubmitQueue{err: errors.New("redis: connection refused")}
		svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
			Store:    gptgormstore.New(db, testSubmitSecret),
			Merchant: merchant,
			Gate:     gate,
			Cards:    cards,
			Alerts:   alerts,
			Reader:   &fakeSubmitSnapshotReader{},
			Queue:    jobQueue,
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
		}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1103, childID: 2103, grant: true, target: true})

		if err := svc.Submit(ctx, task.ID, 0); err != nil {
			t.Fatalf("enqueue failure must not fail acceptance, got %v", err)
		}
		reloaded := reloadSubmitTask(t, db, task.ID)
		if reloaded.Status != gptdomain.StatusProcessing || reloaded.UpstreamUUID == nil {
			t.Fatalf("acceptance must be persisted regardless of enqueue, got %+v", reloaded)
		}
		var sawAlert bool
		for _, kind := range alerts.kinds() {
			if kind == "enqueue_query_failed" {
				sawAlert = true
			}
		}
		if !sawAlert {
			t.Fatalf("enqueue failure must raise enqueue_query_failed, got %v", alerts.kinds())
		}
		// 失败分支同样必须投的是当前代次，不能因为失败就不核对载荷。
		items := jobQueue.items()
		if len(items) != 1 || items[0].Kind != "query" || items[0].TaskID != task.ID || items[0].Attempt != task.AttemptNo {
			t.Fatalf("failed enqueue must still target the same task/generation, got %+v", items)
		}
		// 告警不得带队列错误原文（可能含连接串细节）。
		for _, detail := range alerts.detailTexts() {
			if strings.Contains(detail, "connection refused") {
				t.Fatalf("alert must not carry raw queue error, got %q", detail)
			}
		}
		// 查询投递失败后仍要靠扫描兜底：受理把下次动作置空，即立刻 due。
		if reloaded.NextActionAt != nil {
			t.Fatalf("acceptance must leave next action empty (immediately due), got %v", reloaded.NextActionAt)
		}
	})
}

// TestRechargeSubmitRecoversAfterQuotaReturns 复现缺陷 38 的原始场景（本机无 Redis，
// 用闸门替身模拟"先限流、后恢复"）：限流期间任务保持排队且不建单，恢复后只建一次单。
func TestRechargeSubmitRecoversAfterQuotaReturns(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-R1", OrderType: "card_key", PlanType: "plus"}}
	gate := &fakeSubmitGate{enabled: true, slot: false}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 13, SKUID: 23, CardKey: "PLUS-cdk-r1"}}
	jobQueue := &fakeSubmitQueue{}
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: merchant,
		Gate:     gate,
		Cards:    cards,
		Reader:   &fakeSubmitSnapshotReader{},
		Queue:    jobQueue,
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
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1104, childID: 2104, grant: true, target: true})

	// 第一轮：额度耗尽，只推后下次动作，绝不外呼、绝不领取。
	for i := 0; i < 3; i++ {
		if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitBusy) {
			t.Fatalf("round %d: busy quota must report busy, got %v", i, err)
		}
	}
	if merchant.calls() != 0 {
		t.Fatalf("busy rounds must not call merchant, calls=%d", merchant.calls())
	}
	if status := reloadSubmitTask(t, db, task.ID).Status; status != gptdomain.StatusQueued {
		t.Fatalf("busy rounds must keep task queued, got %s", status)
	}

	// 第二轮：额度恢复，同代次补投必须能建单。
	gate.mu.Lock()
	gate.slot = true
	gate.mu.Unlock()
	if err := svc.Submit(ctx, task.ID, 0); err != nil {
		t.Fatalf("recovered quota must allow submit, got %v", err)
	}
	if merchant.calls() != 1 {
		t.Fatalf("recovered round must create exactly once, calls=%d", merchant.calls())
	}

	// 第三轮：同代次再投（补扫/重复消息）不得重复建单。
	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatalf("accepted generation must reject further submit")
	}
	if merchant.calls() != 1 {
		t.Fatalf("accepted generation must not create again, calls=%d", merchant.calls())
	}
	items := jobQueue.items()
	if len(items) != 1 || items[0].Kind != "query" {
		t.Fatalf("only the accepted round may enqueue a query, got %+v", items)
	}
}

// ---------------------------------------------------------------------------
// 第四轮上线复核（docs/128site-release-review-94e2e6a8.md）R02 / R04 / R05 复现用例。
// 原文件 review94_test.go 为满足包文件预算合并至此，测试体逐字保留（仅按本文件别名改写）。
// ---------------------------------------------------------------------------

type reviewDelayedCards struct{ now *time.Time }

func (r reviewDelayedCards) ReservedRechargeCard(_ uint) (gptcontract.ReservedCard, error) {
	*r.now = r.now.Add(time.Minute)
	return gptcontract.ReservedCard{CardID: 19, SKUID: 29, CardKey: "PLUS-cdk-19"}, nil
}

func (r reviewDelayedCards) IsolateReservedCard(_, _ uint) error { return nil }
func TestReview94ExpiredWhileLoadingCard(t *testing.T) {
	task, db, _, m, alerts := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	now := time.Now().UTC()
	if err := db.Model(task).Update("grant_expires_at", now.Add(10*time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{Store: gptgormstore.New(db, testSubmitSecret), Merchant: m, Gate: &fakeSubmitGate{enabled: true, slot: true}, Cards: reviewDelayedCards{&now}, Alerts: alerts, Reader: &fakeSubmitSnapshotReader{}, Secret: testSubmitSecret, Now: func() time.Time { return now }})
	err := svc.Submit(context.Background(), task.ID, 0)
	if m.calls() != 0 {
		t.Errorf("merchant calls after expiry=%d err=%v", m.calls(), err)
	}
}
func TestReview94RecoverySameContact(t *testing.T) {
	db := setupAccessDB(t)
	svc := newAccessService(db, &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}})
	contact := "buyer@example.test"
	source := seedAccessTask(t, db, seedTaskSpec{contact: contact, digest: "source", status: gptdomain.StatusAwaitingAuth, parentID: 501, childID: 601})
	owner := gptcontract.Actor{TenantID: source.TenantID, BrowserDigest: "source"}
	target := gptcontract.Actor{TenantID: source.TenantID, BrowserDigest: "target"}
	code, err := svc.IssueRecoveryCode(pid(source), owner)
	if err != nil {
		t.Fatal(err)
	}
	result, err := svc.RecoverBound(contact, code, target)
	if err != nil || result.OrderID != 501 {
		t.Fatal("transfer", err)
	}
	other := seedAccessTask(t, db, seedTaskSpec{contact: contact, digest: "target", status: gptdomain.StatusAwaitingAuth, parentID: 502, childID: 602})
	if err := db.Model(other).Update("updated_at", time.Now().Add(time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	retry, err := svc.RecoverBound(contact, code, target)
	if err == nil && retry.OrderID != 501 {
		t.Errorf("same recovery code returned order %d instead of 501", retry.OrderID)
	}
}

func TestReview94ManualRequery(t *testing.T) {
	task, db, svc, m, alerts := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	m.accepted.CardKey = "PLUS-another"
	if err := svc.Submit(context.Background(), task.ID, 0); err == nil {
		t.Fatal("unexpected acceptance")
	}
	if reloadSubmitTask(t, db, task.ID).Status != gptdomain.StatusManualReview {
		t.Fatal("not in manual review")
	}
	poll := gptapplication.NewPollService(gptapplication.PollOptions{Store: gptgormstore.New(db, testSubmitSecret), Merchant: m, Gate: &fakeSubmitGate{enabled: true, slot: true}, Alerts: alerts})
	if _, err := poll.Requery(context.Background(), task.ID, 0); err != nil {
		t.Fatalf("accepted UUID present in receipt but read-only query rejected: %v", err)
	}
}

// R02 验收（第三轮复核 N08 残留）：取额度与读卡都是真实 I/O，跨过授权过期点后
// 必须零外呼、受控退回待授权，而不是拿着过期授权去领取建单。
// 硬指标是"过期后商户 Create 调用数必须为 0"，这里连同落地状态一起断言：
// 退回待授权、推进代次、擦除在途授权、未写幂等键、只留退回事件。
func TestSubmitExpiredWhileLoadingCardRequeuesWithoutCall(t *testing.T) {
	task, db, _, m, alerts := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	now := time.Now().UTC()
	if err := db.Model(task).Update("grant_expires_at", now.Add(10*time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store: gptgormstore.New(db, testSubmitSecret), Merchant: m,
		Gate: &fakeSubmitGate{enabled: true, slot: true}, Cards: reviewDelayedCards{&now},
		Alerts: alerts, Reader: &fakeSubmitSnapshotReader{}, Secret: testSubmitSecret,
		Now: func() time.Time { return now },
	})
	if err := svc.Submit(context.Background(), task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitInvalid) {
		t.Fatalf("expired-before-claim err=%v, want ErrSubmitInvalid", err)
	}
	if m.calls() != 0 {
		t.Fatalf("merchant calls after expiry=%d, want 0", m.calls())
	}

	var after gptdomain.Task
	if err := db.Where("deleted_at IS NULL").First(&after, task.ID).Error; err != nil {
		t.Fatal(err)
	}
	if after.Status != gptdomain.StatusAwaitingAuth {
		t.Errorf("status=%s, want awaiting_auth", after.Status)
	}
	if after.AttemptNo != task.AttemptNo+1 {
		t.Errorf("attempt_no=%d, want %d", after.AttemptNo, task.AttemptNo+1)
	}
	if after.GrantExpiresAt != nil || after.GrantRefCiphertext != "" || after.TargetAccountID != nil {
		t.Errorf("grant not reset: expires=%v ref=%q account=%v",
			after.GrantExpiresAt, after.GrantRefCiphertext, after.TargetAccountID)
	}
	if after.TargetEmailCiphertext != "" {
		t.Errorf("target email ciphertext survived requeue: %q", after.TargetEmailCiphertext)
	}
	if after.IdempotencyKey != nil && *after.IdempotencyKey != "" {
		t.Errorf("claim wrote idempotency key %q on an expired grant", *after.IdempotencyKey)
	}

	var events []gptdomain.Event
	if err := db.Where("task_id = ?", task.ID).Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	var requeue, intent int
	for _, e := range events {
		switch e.Event {
		case "requeue_authorization":
			requeue++
		case "submit_intent":
			intent++
		}
	}
	if requeue != 1 || intent != 0 {
		t.Errorf("events requeue=%d intent=%d, want 1/0", requeue, intent)
	}
	kinds := alerts.kinds()
	if len(kinds) != 1 || kinds[0] != "requeue_authorization" {
		t.Errorf("alerts=%v, want single requeue_authorization", kinds)
	}
}

// R05 验收（第三轮复核 N08 残留）：受理归属校验失败但回包带着上游单号时，必须先把
// 单号落成证据，后台只读补查才找得回原请求；同时不得把"不可信受理"升级成任务事实。
func TestManualRequeryUsesAcceptedEvidenceFromAttributionMismatch(t *testing.T) {
	task, db, svc, m, _ := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	m.accepted.CardKey = "PLUS-another"
	if err := svc.Submit(context.Background(), task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitInvalid) {
		t.Fatalf("submit err=%v, want ErrSubmitInvalid", err)
	}

	var after gptdomain.Task
	if err := db.Where("deleted_at IS NULL").First(&after, task.ID).Error; err != nil {
		t.Fatal(err)
	}
	if after.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", after.Status)
	}
	// 归属证明不了就不认这单：任务事实里不能留下不可信单号。
	if after.UpstreamUUID != nil {
		t.Fatalf("upstream uuid=%q adopted into task fact", *after.UpstreamUUID)
	}

	var events []gptdomain.Event
	if err := db.Where("task_id = ?", task.ID).Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	var acceptedRefs []string
	for _, e := range events {
		if e.Event == "accepted_evidence" {
			acceptedRefs = append(acceptedRefs, e.EvidenceRef)
		}
	}
	if len(acceptedRefs) != 1 || acceptedRefs[0] != "UP-19" {
		t.Fatalf("accepted evidence=%v, want single UP-19", acceptedRefs)
	}

	poll := gptapplication.NewPollService(gptapplication.PollOptions{
		Store: gptgormstore.New(db, testSubmitSecret), Merchant: m,
		Gate: &fakeSubmitGate{enabled: true, slot: true}, Alerts: &fakeSubmitAlerts{},
	})
	if _, err := poll.Requery(context.Background(), task.ID, 0); err != nil {
		t.Fatalf("manual requery rejected: %v", err)
	}
	queried, ids := m.queries()
	if queried != 1 || len(ids) != 1 || ids[0] != "UP-19" {
		t.Fatalf("queried=%d ids=%v, want single UP-19", queried, ids)
	}

	// 只读：补查不得推进状态、不得补写 UUID、不得改代次。
	var reread gptdomain.Task
	if err := db.Where("deleted_at IS NULL").First(&reread, task.ID).Error; err != nil {
		t.Fatal(err)
	}
	if reread.Status != gptdomain.StatusManualReview || reread.UpstreamUUID != nil || reread.AttemptNo != after.AttemptNo {
		t.Fatalf("requery mutated task: status=%s uuid=%v attempt=%d", reread.Status, reread.UpstreamUUID, reread.AttemptNo)
	}
}

// R05 反向验收：上游报错现场只有脱敏错误描述、没有受理单号，绝不能被当成 UUID 去补查，
// 否则后台会拿着一段错误文本去外呼，既查不到东西又浪费额度。
func TestManualRequeryRejectsWhenOnlyErrorTextExists(t *testing.T) {
	task, db, svc, m, _ := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	m.err = errors.New("upstream timeout while creating order")
	if err := svc.Submit(context.Background(), task.ID, 0); err == nil {
		t.Fatal("unexpected acceptance")
	}
	if reloadSubmitTask(t, db, task.ID).Status != gptdomain.StatusManualReview {
		t.Fatal("not in manual review")
	}
	var events []gptdomain.Event
	if err := db.Where("task_id = ? AND event = ?", task.ID, "accepted_evidence").Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("error text recorded as accepted evidence: %v", events[0].EvidenceRef)
	}

	poll := gptapplication.NewPollService(gptapplication.PollOptions{
		Store: gptgormstore.New(db, testSubmitSecret), Merchant: m,
		Gate: &fakeSubmitGate{enabled: true, slot: true}, Alerts: &fakeSubmitAlerts{},
	})
	if _, err := poll.Requery(context.Background(), task.ID, 0); !errors.Is(err, gptapplication.ErrRequeryNotAllowed) {
		t.Fatalf("requery err=%v, want ErrRequeryNotAllowed", err)
	}
	if queried, _ := m.queries(); queried != 0 {
		t.Fatalf("merchant queried %d times without an accepted ref", queried)
	}
}

type delayedClaimA5 struct {
	gptcontract.Store
	clock *time.Time
}

func (d delayedClaimA5) ClaimSubmit(id uint, v uint64, a int, key string, l, n time.Time) (bool, error) {
	*d.clock = d.clock.Add(time.Minute)
	return d.Store.ClaimSubmit(id, v, a, key, l, n)
}

type cardsA5 struct{}

func (cardsA5) ReservedRechargeCard(_ uint) (gptcontract.ReservedCard, error) {
	return gptcontract.ReservedCard{CardID: 19, SKUID: 29, CardKey: "PLUS-cdk-19"}, nil
}

func (cardsA5) IsolateReservedCard(_, _ uint) error { return nil }
func TestReleaseA5ExpiredWhileClaiming(t *testing.T) {
	task, db, _, m, alerts := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	now := time.Now().UTC()
	if err := db.Model(task).Update("grant_expires_at", now.Add(10*time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{Store: delayedClaimA5{gptgormstore.New(db, testSubmitSecret), &now}, Merchant: m, Gate: &fakeSubmitGate{enabled: true, slot: true}, Cards: cardsA5{}, Alerts: alerts, Reader: &fakeSubmitSnapshotReader{}, Secret: testSubmitSecret, Now: func() time.Time { return now }})
	err := svc.Submit(context.Background(), task.ID, 0)
	if m.calls() != 0 {
		t.Errorf("merchant calls after expiry=%d err=%v", m.calls(), err)
	}
}

// TestReviewS02CrashAfterClaimKeepsNoEgress 缺陷 N08 / S02 时序补例：领取成功之后、外呼之前
// 进程消失（既没有外发也没有撤销）。不变式是两条：① 一次外呼都没有；② 任务停在 submitting
// 且租约到期后能被 ListExpiredSubmitting 扫到——崩溃不能留下永远推不动的任务，
// 也不能让"领了但没发"变成一次静默的成功。
func TestReviewS02CrashAfterClaimKeepsNoEgress(t *testing.T) {
	task, db, _, m, _ := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	store := gptgormstore.New(db, testSubmitSecret)
	now := time.Now().UTC()
	lease := now.Add(time.Minute)
	claimed, err := store.ClaimSubmit(task.ID, task.Version, task.AttemptNo, "idem-crash-a5", lease, now)
	if err != nil || !claimed {
		t.Fatalf("claim failed: claimed=%v err=%v", claimed, err)
	}
	if m.calls() != 0 {
		t.Fatalf("merchant calls after crash=%d, want 0", m.calls())
	}
	stored, err := store.GetTaskByID(task.ID)
	if err != nil || stored == nil {
		t.Fatalf("reload task: %v", err)
	}
	if stored.Status != gptdomain.StatusSubmitting || stored.NextActionAt == nil || !stored.NextActionAt.Equal(lease) {
		t.Fatalf("claimed task must wait for lease: status=%s next=%v", stored.Status, stored.NextActionAt)
	}
	due, err := store.ListExpiredSubmitting(now, 0, 10)
	if err != nil {
		t.Fatalf("scan before lease: %v", err)
	}
	for _, got := range due {
		if got.ID == task.ID {
			t.Fatal("task must not be treated as expired before its lease ends")
		}
	}
	due, err = store.ListExpiredSubmitting(lease.Add(time.Second), 0, 10)
	if err != nil {
		t.Fatalf("scan after lease: %v", err)
	}
	found := false
	for _, got := range due {
		if got.ID == task.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("crashed claim must be recoverable once the lease expires")
	}
}

// expiredAfterCreateA5 在受理成功后把时钟推过授权过期点：钉住"已外发且成功"的调用不得被撤销。
type expiredAfterCreateA5 struct {
	*fakeSubmitMerchant
	clock *time.Time
}

func (e expiredAfterCreateA5) Create(ctx context.Context, input gptcontract.CreateInput) (gptcontract.Accepted, error) {
	accepted, err := e.fakeSubmitMerchant.Create(ctx, input)
	*e.clock = e.clock.Add(time.Hour)
	return accepted, err
}

// TestReviewS02ExpiryAfterSuccessfulCreateIsNotRevoked 缺陷 N08 / S02 时序补例：授权在
// **外呼成功之后**才过期，撤销绝不能发生——上游已经建了单，撤销本地领取会把一条真实
// 受理掩盖成"没发出去"，随后按原单查证的前提也没了。撤销只属于"领取后、外发前"。
func TestReviewS02ExpiryAfterSuccessfulCreateIsNotRevoked(t *testing.T) {
	task, db, _, m, alerts := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	now := time.Now().UTC()
	if err := db.Model(task).Update("grant_expires_at", now.Add(10*time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: expiredAfterCreateA5{fakeSubmitMerchant: m, clock: &now},
		Gate:     &fakeSubmitGate{enabled: true, slot: true},
		Cards:    cardsA5{},
		Alerts:   alerts,
		Reader:   &fakeSubmitSnapshotReader{},
		Secret:   testSubmitSecret,
		Now:      func() time.Time { return now },
	})
	if err := svc.Submit(context.Background(), task.ID, 0); err != nil {
		t.Fatalf("submit after successful create must succeed: %v", err)
	}
	if m.calls() != 1 {
		t.Fatalf("merchant calls=%d, want 1", m.calls())
	}
	stored, err := gptgormstore.New(db, testSubmitSecret).GetTaskByID(task.ID)
	if err != nil || stored == nil {
		t.Fatalf("reload task: %v", err)
	}
	if stored.Status != gptdomain.StatusProcessing || stored.UpstreamUUID == nil || *stored.UpstreamUUID != "UP-19" {
		t.Fatalf("accepted task must keep processing with uuid: status=%s uuid=%v", stored.Status, stored.UpstreamUUID)
	}
	var requeued int64
	if err := db.Model(&gptdomain.Event{}).
		Where("task_id = ? AND event = ?", task.ID, "requeue_authorization").
		Count(&requeued).Error; err != nil {
		t.Fatalf("count requeue events: %v", err)
	}
	if requeued != 0 {
		t.Fatalf("accepted submit must not be revoked into awaiting_auth: requeue events=%d", requeued)
	}
}

// TestReviewS02ExpiryReleasesClaimBackToAwaitingAuth 缺陷 2 / N08 复审补例（S02-O1 调用侧）：
// 外发前重核发现授权过期时，撤销必须**真的命中**——调用方传给撤销 CAS 的版本必须是领取之后
// 的新版本。把 `task.Version+1` 写回 `task.Version` 这类错位不会让外呼次数变化，只会把任务
// 卡在 submitting 直到租约到期转人工，因此这里直接断言撤销的落地结果：状态回到 awaiting_auth、
// 版本与提交代次各前进一代、在途授权与幂等键被作废、留一条 requeue_authorization 事件。
func TestReviewS02ExpiryReleasesClaimBackToAwaitingAuth(t *testing.T) {
	task, db, _, m, alerts := seedTargetSubmitTask(t, "buyer@example.test", "target@example.test")
	now := time.Now().UTC()
	if err := db.Model(task).Update("grant_expires_at", now.Add(10*time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	store := gptgormstore.New(db, testSubmitSecret)
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    delayedClaimA5{store, &now},
		Merchant: m,
		Gate:     &fakeSubmitGate{enabled: true, slot: true},
		Cards:    cardsA5{},
		Alerts:   alerts,
		Reader:   &fakeSubmitSnapshotReader{},
		Secret:   testSubmitSecret,
		Now:      func() time.Time { return now },
	})
	if err := svc.Submit(context.Background(), task.ID, 0); err == nil {
		t.Fatal("expired grant must not be submitted")
	}
	if m.calls() != 0 {
		t.Fatalf("merchant calls after expiry=%d, want 0", m.calls())
	}
	stored, err := store.GetTaskByID(task.ID)
	if err != nil || stored == nil {
		t.Fatalf("reload task: %v", err)
	}
	if stored.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("expired claim must be released back to awaiting_auth, got %s", stored.Status)
	}
	if stored.Version != task.Version+2 || stored.AttemptNo != task.AttemptNo+1 {
		t.Fatalf("release must advance version and generation: version=%d attempt=%d", stored.Version, stored.AttemptNo)
	}
	if stored.GrantExpiresAt != nil || (stored.IdempotencyKey != nil && *stored.IdempotencyKey != "") {
		t.Fatalf("release must void the expired grant and claim key: %+v", stored)
	}
	var events int64
	if err := db.Model(&gptdomain.Event{}).
		Where("task_id = ? AND event = ?", task.ID, "requeue_authorization").Count(&events).Error; err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("release must record exactly one requeue_authorization event, got %d", events)
	}
}

// ---- 会话链路提交（Task 11）----

// expectedIdempotencyKey 复算提交侧派生口径，用于锁定幂等键公式与稳定性。
// 口径：hex(HMAC-SHA256(key=sha256(indexSecret+"|idempotency"),
// msg=tenantID+"|"+orderID+"|"+attemptNo))，64 字符。
func expectedIdempotencyKey(tenantID string, orderID uint, attemptNo int, indexSecret string) string {
	sum := sha256.Sum256([]byte(indexSecret + "|idempotency"))
	mac := hmac.New(sha256.New, sum[:])
	fmt.Fprintf(mac, "%s|%d|%d", tenantID, orderID, attemptNo)
	return hex.EncodeToString(mac.Sum(nil))
}

// fakeSubmitSessionErase 记录一次擦除调用。
type fakeSubmitSessionErase struct {
	id     uint
	reason string
}

// fakeSubmitSessionSource 记录会话端口调用：LoadForSubmit 返回夹具凭据，EraseAfterSubmit 记录擦除。
type fakeSubmitSessionSource struct {
	mu         sync.Mutex
	cred       gptcontract.Credential
	sessionID  uint
	loadErr    error
	loadOrder  uint
	eraseErr   error
	eraseCalls []fakeSubmitSessionErase
}

func (f *fakeSubmitSessionSource) LoadForSubmit(_ context.Context, orderID uint) (gptcontract.Credential, uint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadOrder = orderID
	return f.cred, f.sessionID, f.loadErr
}

func (f *fakeSubmitSessionSource) EraseAfterSubmit(_ context.Context, sessionID uint, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.eraseCalls = append(f.eraseCalls, fakeSubmitSessionErase{id: sessionID, reason: reason})
	return f.eraseErr
}

func (f *fakeSubmitSessionSource) erase() []fakeSubmitSessionErase {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSubmitSessionErase(nil), f.eraseCalls...)
}

// seedSubmitSession 造一条绑定订单、仍 attached 且未过期的会话行。
func seedSubmitSession(t *testing.T, db *gorm.DB, orderID uint, now time.Time) *gptdomain.Session {
	t.Helper()
	session := &gptdomain.Session{
		TenantID:          "main.example.test",
		RefDigest:         "digest-sess-1",
		BrowserDigest:     "digest-A",
		PayloadCiphertext: "cipher-dummy",
		EmailIndex:        "email-index-sess-1",
		State:             gptdomain.SessionAttached,
		OrderID:           &orderID,
		ExpiresAt:         now.Add(20 * time.Minute),
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := gptgormstore.New(db, testSubmitSecret).CreateSession(session); err != nil {
		t.Fatalf("seed session failed: %v", err)
	}
	return session
}

func newSubmitServiceWithSessions(db *gorm.DB, m gptcontract.Merchant, gate gptcontract.SubmitGate, cards gptcontract.RechargeCardSource, alerts gptcontract.AlertSink, sessions gptcontract.SessionCredentialSource) *gptapplication.SubmitService {
	return gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: m,
		Gate:     gate,
		Cards:    cards,
		Alerts:   alerts,
		Reader:   &fakeSubmitSnapshotReader{},
		Sessions: sessions,
		Secret:   testSubmitSecret,
		Now:      time.Now().UTC,
	})
}

// TestIdempotencyKeyIsStablePerAttempt 锁定派生口径：同 (tenant, order, attempt) 稳定，
// attempt+1 变化，长度 64；旧 HMAC(taskID|attemptNo) 不再使用。
func TestIdempotencyKeyIsStablePerAttempt(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-KEY-1", OrderType: "card_key", PlanType: "plus"}}
	gate := &fakeSubmitGate{enabled: true, slot: true}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-key-1"}}
	svc := newSubmitService(db, merchant, gate, cards, nil)

	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1001, childID: 2001, grant: true, target: true})
	if err := svc.Submit(ctx, task.ID, 0); err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	want := expectedIdempotencyKey("main.example.test", 1001, 0, testSubmitSecret)
	if reloaded.IdempotencyKey == nil || *reloaded.IdempotencyKey != want {
		t.Fatalf("idempotencyKey=%v, want %s", reloaded.IdempotencyKey, want)
	}
	if len(*reloaded.IdempotencyKey) != 64 {
		t.Fatalf("idempotencyKey length=%d, want 64", len(*reloaded.IdempotencyKey))
	}

	// attempt+1：派生键必须变化。
	task2 := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 1, parentID: 1002, childID: 2002, grant: true, target: true})
	merchant.accepted.UpstreamUUID = "UP-KEY-2"
	if err := svc.Submit(ctx, task2.ID, 1); err != nil {
		t.Fatalf("submit 2 failed: %v", err)
	}
	reloaded2 := reloadSubmitTask(t, db, task2.ID)
	want2 := expectedIdempotencyKey("main.example.test", 1002, 1, testSubmitSecret)
	if reloaded2.IdempotencyKey == nil || *reloaded2.IdempotencyKey != want2 {
		t.Fatalf("idempotencyKey2=%v, want %s", reloaded2.IdempotencyKey, want2)
	}
	if *reloaded2.IdempotencyKey == *reloaded.IdempotencyKey {
		t.Fatalf("attempt+1 派生键必须变化: %s", *reloaded2.IdempotencyKey)
	}
}

// TestSubmitSessionPathCarriesCredentialAndErasesConsumed 会话链路：凭据只出现在上游请求体，
// 受理明确结局后擦除一次（consumed）；敏感原文不得流入告警。
func TestSubmitSessionPathCarriesCredentialAndErasesConsumed(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := setupSubmitDB(t)
	parentID, childID := uint(5301), uint(6301)
	session := seedSubmitSession(t, db, parentID, now)

	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: parentID, childID: childID, grant: false, target: false})

	merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-sess-1", OrderType: "card_key", PlanType: "plus"}}
	gate := &fakeSubmitGate{enabled: true, slot: true}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardKey: "PLUS-cdk-9"}}
	alerts := &fakeSubmitAlerts{}
	source := &fakeSubmitSessionSource{
		cred: gptcontract.Credential{
			Email:        "buyer@example.com",
			AccountID:    "acct-9",
			AccessToken:  "tok-secret",
			SessionToken: "sess-secret",
		},
		sessionID: session.ID,
	}
	svc := newSubmitServiceWithSessions(db, merchant, gate, cards, alerts, source)

	if err := svc.Submit(ctx, task.ID, 0); err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	if source.loadOrder != parentID {
		t.Fatalf("LoadForSubmit order=%d, want %d", source.loadOrder, parentID)
	}

	in := merchant.last()
	if in.AccessToken != "tok-secret" || in.SessionToken != "sess-secret" {
		t.Fatalf("会话凭据必须进 CreateInput: %+v", in)
	}
	if in.Email != "buyer@example.com" || in.AccountID != "acct-9" {
		t.Fatalf("会话目标必须进 CreateInput: %+v", in)
	}

	erase := source.erase()
	if len(erase) != 1 {
		t.Fatalf("erase calls=%d, want 1", len(erase))
	}
	if erase[0].id != session.ID || erase[0].reason != gptdomain.EraseReasonConsumed {
		t.Fatalf("erase=%+v, want id=%d reason=%s", erase, session.ID, gptdomain.EraseReasonConsumed)
	}

	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusProcessing {
		t.Fatalf("status=%s, want processing", reloaded.Status)
	}
	for _, detail := range alerts.detailTexts() {
		if strings.Contains(detail, "tok-secret") || strings.Contains(detail, "sess-secret") {
			t.Fatalf("敏感原文流入告警: %q", detail)
		}
	}
}

// TestSubmitSessionPathFailClosedWithoutSource 会话链路未装配凭据端口时 fail-closed：
// 明确报错、不领取、不打上游、任务保持 queued。
func TestSubmitSessionPathFailClosedWithoutSource(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := setupSubmitDB(t)
	parentID, childID := uint(5302), uint(6302)
	seedSubmitSession(t, db, parentID, now)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: parentID, childID: childID, grant: false, target: false})

	merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-nosrc", OrderType: "card_key", PlanType: "plus"}}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, &fakeSubmitCards{}, nil)

	if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitSessionSourceMissing) {
		t.Fatalf("err=%v, want ErrSubmitSessionSourceMissing", err)
	}
	if merchant.calls() != 0 {
		t.Fatalf("未注入凭据端口时不得打上游, calls=%d", merchant.calls())
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusQueued {
		t.Fatalf("status=%s, want queued", reloaded.Status)
	}
}

// ---- Task 12：失败分流（R01/R02 前置） ----

func countSubmitReceipts(db *gorm.DB) int64 {
	var n int64
	db.Model(&gptdomain.Receipt{}).Count(&n)
	return n
}

// assertNoRefundPending 明确失败路径下任务状态不得出现 refund_pending（F01）。
func assertNoRefundPending(db *gorm.DB, t *testing.T) {
	t.Helper()
	var n int64
	db.Model(&gptdomain.Task{}).Where("status = ?", gptdomain.StatusRefundPending).Count(&n)
	if n != 0 {
		t.Fatalf("明确失败路径下不得出现 refund_pending 任务, count=%d", n)
	}
}

type isolateRecordingCards struct {
	card                        gptcontract.ReservedCard
	isolatedChild, isolatedCard uint
}

func (c *isolateRecordingCards) ReservedRechargeCard(uint) (gptcontract.ReservedCard, error) {
	return c.card, nil
}

func (c *isolateRecordingCards) IsolateReservedCard(childID, cardID uint) error {
	c.isolatedChild, c.isolatedCard = childID, cardID
	return nil
}

func TestSubmitFailureSessionExpiredHoldsCardAndNoReceipt(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantRejected, Reason: gptcontract.MerchantReasonRejected,
		HTTPStatus: 400, Code: 40005, Correlation: "corr-1",
	}}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 11, SKUID: 21, CardKey: "PLUS-cdk-1"}}
	alerts := &fakeSubmitAlerts{}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, cards, alerts)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1001, childID: 2001, grant: true, target: true})
	before := countSubmitReceipts(db)

	if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptcontract.ErrMerchantRejected) {
		t.Fatalf("err=%v, want ErrMerchantRejected", err)
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.Reason != "failure_session_expired" {
		t.Fatalf("reason=%q, want failure_session_expired", reloaded.Reason)
	}
	if countSubmitReceipts(db) != before {
		t.Fatalf("明确失败路径不得新增收款行")
	}
	assertNoRefundPending(db, t)
}

func TestSubmitFailureCardUnusableIsolatesCard(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantRejected, Reason: gptcontract.MerchantReasonRejected,
		HTTPStatus: 409, Code: 40902, Correlation: "corr-2",
	}}
	cards := &isolateRecordingCards{card: gptcontract.ReservedCard{CardID: 12, SKUID: 21, CardKey: "PLUS-cdk-2"}}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, cards, nil)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1002, childID: 2002, grant: true, target: true})

	if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptcontract.ErrMerchantRejected) {
		t.Fatalf("err=%v, want ErrMerchantRejected", err)
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.Reason != "failure_card_unusable" {
		t.Fatalf("reason=%q, want failure_card_unusable", reloaded.Reason)
	}
	if cards.isolatedCard != 12 || cards.isolatedChild != task.ChildOrderID {
		t.Fatalf("卡必须隔离: isolated=%d/%d, child=%d", cards.isolatedCard, cards.isolatedChild, task.ChildOrderID)
	}
	assertNoRefundPending(db, t)
}

func TestSubmitUnknownFailureKeepsUnknownFreeze(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonNon2xx,
		HTTPStatus: 500, Code: 50001, Correlation: "corr-3",
	}}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 13, SKUID: 21, CardKey: "PLUS-cdk-3"}}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, cards, nil)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1003, childID: 2003, grant: true, target: true})

	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatalf("unknown failure must surface upstream error")
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.Reason != gptapplication.UnknownOutcomeReason {
		t.Fatalf("reason=%q, want %q", reloaded.Reason, gptapplication.UnknownOutcomeReason)
	}
	if reloaded.FrozenReason != gptapplication.UnknownOutcomeReason {
		t.Fatalf("frozen_reason=%q, want %q", reloaded.FrozenReason, gptapplication.UnknownOutcomeReason)
	}
	assertNoRefundPending(db, t)
}

// TestSubmitIdempotencyConflictFreezesUnknown B03：40904 同幂等键不同请求，原请求是否受理
// 无法证明，归未决冻结人工，不得归入协议明确拒绝类取得退款资格。
func TestSubmitIdempotencyConflictFreezesUnknown(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantRejected, Reason: gptcontract.MerchantReasonRejected,
		HTTPStatus: 409, Code: 40904, Correlation: "corr-idem-1",
	}}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 14, SKUID: 21, CardKey: "PLUS-cdk-14"}}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, cards, nil)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1014, childID: 2014, grant: true, target: true})

	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatalf("unknown failure must surface upstream error")
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.Reason != gptapplication.UnknownOutcomeReason {
		t.Fatalf("reason=%q, want %q", reloaded.Reason, gptapplication.UnknownOutcomeReason)
	}
	if reloaded.FrozenReason != gptapplication.UnknownOutcomeReason {
		t.Fatalf("frozen_reason=%q, want %q", reloaded.FrozenReason, gptapplication.UnknownOutcomeReason)
	}
	assertNoRefundPending(db, t)
}

// TestSubmit5xxBusinessCodeGoesUnknown B03：5xx 优先级高于正文业务码，503 携带业务拒绝码
// 仍按未决冻结，不得成为明确业务拒绝。
func TestSubmit5xxBusinessCodeGoesUnknown(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonNon2xx,
		HTTPStatus: 503, Code: 40020, Correlation: "corr-5xx-1",
	}}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 15, SKUID: 21, CardKey: "PLUS-cdk-15"}}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, cards, nil)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1015, childID: 2015, grant: true, target: true})

	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatalf("unknown failure must surface upstream error")
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.FrozenReason != gptapplication.UnknownOutcomeReason {
		t.Fatalf("frozen_reason=%q, want %q", reloaded.FrozenReason, gptapplication.UnknownOutcomeReason)
	}
	assertNoRefundPending(db, t)
}

// TestSubmitParameterRejectionStaysProtocol B03：42200 参数不合法是明确参数拒绝，保持协议类，
// 对照幂等冲突仍需财务裁决与独立库存证明。
func TestSubmitParameterRejectionStaysProtocol(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantRejected, Reason: gptcontract.MerchantReasonRejected,
		HTTPStatus: 422, Code: 42200, Correlation: "corr-param-1",
	}}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 16, SKUID: 21, CardKey: "PLUS-cdk-16"}}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, cards, nil)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1016, childID: 2016, grant: true, target: true})

	if err := svc.Submit(ctx, task.ID, 0); !errors.Is(err, gptcontract.ErrMerchantRejected) {
		t.Fatalf("err=%v, want ErrMerchantRejected", err)
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.Reason != "failure_protocol" {
		t.Fatalf("reason=%q, want failure_protocol", reloaded.Reason)
	}
	assertNoRefundPending(db, t)
}

// fakeBreakerSettingsStore 熔断状态内存替身：可注入写失败，用于验证熔断写不确定时
// 失败证据与人工待办仍照常落地。
type fakeBreakerSettingsStore struct {
	row       jsonmap.JSON
	mutateErr error
}

func (f *fakeBreakerSettingsStore) GetByKey(string) (jsonmap.JSON, error) {
	return f.row, nil
}

func (f *fakeBreakerSettingsStore) Mutate(_ string, _ func(jsonmap.JSON, bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	if f.mutateErr != nil {
		return nil, f.mutateErr
	}
	return f.row, nil
}

// TestSubmitBreakerTripWriteFailureStillLandsEvidence：熔断计数写失败时，
// 上游失败证据与人工待办照常落地（不丢证据、不重发），熔断不确定错误向上传播。
func TestSubmitBreakerTripWriteFailureStillLandsEvidence(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonNon2xx,
		HTTPStatus: 500, Code: 50001, Correlation: "corr-br",
	}}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 14, SKUID: 21, CardKey: "PLUS-cdk-br"}}
	breakerStore := &fakeBreakerSettingsStore{
		row: jsonmap.JSON{
			"open": false,
			"streak": jsonmap.JSON{
				gptcontract.Signal40022:         0,
				gptcontract.Signal40012:         0,
				gptcontract.SignalUpstream5xx:   0,
				gptcontract.SignalThrottle42902: 0,
			},
		},
		mutateErr: errors.New("db down"),
	}
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: merchant,
		Gate:     &fakeSubmitGate{enabled: true, slot: true},
		Cards:    cards,
		Reader:   &fakeSubmitSnapshotReader{},
		Breaker:  gptapplication.NewBreaker(breakerStore, nil, nil),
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
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1004, childID: 2004, grant: true, target: true})

	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatal("熔断写不确定必须向上传播错误")
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review（失败证据不得因熔断写失败丢失）", reloaded.Status)
	}
	if reloaded.Reason != gptapplication.UnknownOutcomeReason {
		t.Fatalf("reason=%q, want %q", reloaded.Reason, gptapplication.UnknownOutcomeReason)
	}
	assertNoRefundPending(db, t)
}

// ---- Task 13：结局不明 → 冻结转人工（不重发、不退款、不回池） ----

// storeErasingSessionSource 在记录擦除调用的同时把密文写回真实仓储，便于测试断言 DB 终态。
type storeErasingSessionSource struct {
	inner *fakeSubmitSessionSource
	db    *gorm.DB
}

func (s storeErasingSessionSource) LoadForSubmit(ctx context.Context, orderID uint) (gptcontract.Credential, uint, error) {
	return s.inner.LoadForSubmit(ctx, orderID)
}

func (s storeErasingSessionSource) EraseAfterSubmit(_ context.Context, sessionID uint, reason string) error {
	if err := s.inner.EraseAfterSubmit(context.Background(), sessionID, reason); err != nil {
		return err
	}
	_, err := gptgormstore.New(s.db, testSubmitSecret).EraseSession(sessionID, reason, time.Now().UTC())
	return err
}

// TestUnknownOutcomeFreezesWithoutRetry 结局不明（超时 / 无响应）：上游 Create 只外呼一次，
// 任务冻结转人工，不再入队建单；会话凭据本体清零（erase_reason=manual_review），敏感原文不进告警。
func TestUnknownOutcomeFreezesWithoutRetry(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := setupSubmitDB(t)
	parentID, childID := uint(5401), uint(6401)
	session := seedSubmitSession(t, db, parentID, now)

	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: parentID, childID: childID, grant: false, target: false})

	merchant := &fakeSubmitMerchant{err: errors.New("dial tcp: i/o timeout")}
	gate := &fakeSubmitGate{enabled: true, slot: true}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 51, SKUID: 21, CardKey: "PLUS-cdk-51"}}
	alerts := &fakeSubmitAlerts{}
	queue := &fakeSubmitQueue{}
	source := &fakeSubmitSessionSource{
		cred: gptcontract.Credential{
			Email:        "buyer@example.com",
			AccountID:    "acct-51",
			AccessToken:  "tok-secret",
			SessionToken: "sess-secret",
		},
		sessionID: session.ID,
	}
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: merchant,
		Gate:     gate,
		Cards:    cards,
		Alerts:   alerts,
		Reader:   &fakeSubmitSnapshotReader{},
		Queue:    queue,
		Sessions: storeErasingSessionSource{inner: source, db: db},
		Secret:   testSubmitSecret,
		Now:      time.Now().UTC,
	})

	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatalf("unknown outcome must surface upstream error")
	}
	if calls := merchant.calls(); calls != 1 {
		t.Fatalf("结局不明不得二次外呼, Create calls=%d, want 1", calls)
	}
	for _, item := range queue.items() {
		if item.Kind == "submit" {
			t.Fatalf("结局不明不得重新入队建单: %+v", item)
		}
	}

	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.FrozenReason != gptapplication.UnknownOutcomeReason {
		t.Fatalf("frozen_reason=%q, want %q", reloaded.FrozenReason, gptapplication.UnknownOutcomeReason)
	}

	var erased gptdomain.Session
	if err := db.First(&erased, session.ID).Error; err != nil {
		t.Fatalf("reload session failed: %v", err)
	}
	if erased.PayloadCiphertext != "" {
		t.Fatalf("结局不明必须清零会话密文, payload=%q", erased.PayloadCiphertext)
	}
	if erased.EraseReason != gptdomain.EraseReasonManualReview {
		t.Fatalf("erase_reason=%q, want %q", erased.EraseReason, gptdomain.EraseReasonManualReview)
	}
	for _, detail := range alerts.detailTexts() {
		if strings.Contains(detail, "tok-secret") || strings.Contains(detail, "sess-secret") {
			t.Fatalf("敏感原文流入告警: %q", detail)
		}
	}
}

// TestDefiniteFailureErasesSessionImmediately 建单明确失败（40020 业务驳回，人工复核）落库后，
// 绑定会话凭据本体即时清零：state=erased、erase_reason=manual_review、密文清空；擦除按父单 ID。
// 擦除失败只告警，不回滚已落的失败事实。
func TestDefiniteFailureErasesSessionImmediately(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := setupSubmitDB(t)
	parentID, childID := uint(5501), uint(6501)
	session := seedSubmitSession(t, db, parentID, now)

	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: parentID, childID: childID, grant: false, target: false})

	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantRejected, Reason: gptcontract.MerchantReasonRejected,
		HTTPStatus: 400, Code: 40020, Correlation: "corr-def-1",
	}}
	gate := &fakeSubmitGate{enabled: true, slot: true}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 55, SKUID: 21, CardKey: "PLUS-cdk-55"}}
	alerts := &fakeSubmitAlerts{}
	source := &fakeSubmitSessionSource{
		cred: gptcontract.Credential{
			Email: "buyer@example.com", AccountID: "acct-55",
			AccessToken: "tok-secret", SessionToken: "sess-secret",
		},
		sessionID: session.ID,
	}
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: merchant,
		Gate:     gate,
		Cards:    cards,
		Alerts:   alerts,
		Reader:   &fakeSubmitSnapshotReader{},
		Sessions: storeErasingSessionSource{inner: source, db: db},
		Secret:   testSubmitSecret,
		Now:      time.Now().UTC,
	})

	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatalf("definite failure must surface upstream error")
	}

	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.Reason != "failure_business_rejected" {
		t.Fatalf("reason=%q, want failure_business_rejected", reloaded.Reason)
	}

	erase := source.erase()
	if len(erase) != 1 {
		t.Fatalf("erase calls=%d, want 1", len(erase))
	}
	if erase[0].id != session.ID || erase[0].reason != gptdomain.EraseReasonManualReview {
		t.Fatalf("erase=%+v, want id=%d reason=%s", erase, session.ID, gptdomain.EraseReasonManualReview)
	}

	var erased gptdomain.Session
	if err := db.First(&erased, session.ID).Error; err != nil {
		t.Fatalf("reload session failed: %v", err)
	}
	if erased.State != gptdomain.SessionErased {
		t.Fatalf("session state=%s, want erased", erased.State)
	}
	if erased.EraseReason != gptdomain.EraseReasonManualReview {
		t.Fatalf("erase_reason=%q, want %q", erased.EraseReason, gptdomain.EraseReasonManualReview)
	}
	if erased.PayloadCiphertext != "" {
		t.Fatalf("明确失败必须清零会话密文, payload=%q", erased.PayloadCiphertext)
	}
	if erased.ErasedAt == nil {
		t.Fatalf("erased_at must be recorded")
	}
	if source.loadOrder != parentID {
		t.Fatalf("lookup session order=%d, want parent %d", source.loadOrder, parentID)
	}
	for _, detail := range alerts.detailTexts() {
		if strings.Contains(detail, "tok-secret") || strings.Contains(detail, "sess-secret") {
			t.Fatalf("敏感原文流入告警: %q", detail)
		}
	}
}

// TestDefiniteFailureSessionEraseFailureKeepsFailureFact 擦除失败只告警：失败证据（人工复核事实）
// 仍保留，不被擦除回滚；会话密文在擦除未成功前保持原样。
func TestDefiniteFailureSessionEraseFailureKeepsFailureFact(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := setupSubmitDB(t)
	parentID, childID := uint(5502), uint(6502)
	session := seedSubmitSession(t, db, parentID, now)

	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: parentID, childID: childID, grant: false, target: false})

	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantRejected, Reason: gptcontract.MerchantReasonRejected,
		HTTPStatus: 400, Code: 40020, Correlation: "corr-def-2",
	}}
	gate := &fakeSubmitGate{enabled: true, slot: true}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 56, SKUID: 21, CardKey: "PLUS-cdk-56"}}
	alerts := &fakeSubmitAlerts{}
	source := &fakeSubmitSessionSource{
		cred:      gptcontract.Credential{Email: "buyer@example.com", AccountID: "acct-56", AccessToken: "tok-secret", SessionToken: "sess-secret"},
		sessionID: session.ID,
		eraseErr:  errors.New("session store unavailable"),
	}
	svc := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: merchant,
		Gate:     gate,
		Cards:    cards,
		Alerts:   alerts,
		Reader:   &fakeSubmitSnapshotReader{},
		Sessions: source,
		Secret:   testSubmitSecret,
		Now:      time.Now().UTC,
	})

	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatalf("definite failure must surface upstream error")
	}

	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("失败事实必须保留: status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.Reason != "failure_business_rejected" {
		t.Fatalf("reason=%q, want failure_business_rejected", reloaded.Reason)
	}
	if !containsKind(alerts.kinds(), "session_erase_failed") {
		t.Fatalf("擦除失败必须告警 session_erase_failed, kinds=%v", alerts.kinds())
	}

	var kept gptdomain.Session
	if err := db.First(&kept, session.ID).Error; err != nil {
		t.Fatalf("reload session failed: %v", err)
	}
	if kept.PayloadCiphertext == "" {
		t.Fatalf("擦除未成功前密文必须保持原样")
	}
}

// TestUnknownOutcomeNoRefundNoCardRelease 结局不明：不新增收款行、不产生 refund_pending、
// 预留卡保持本单预占（不隔离、不释放、不核销）。
func TestUnknownOutcomeNoRefundNoCardRelease(t *testing.T) {
	ctx := context.Background()
	db := setupSubmitDB(t)
	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonNon2xx,
		HTTPStatus: 502, Code: 50201, Correlation: "corr-9",
	}}
	cards := &isolateRecordingCards{card: gptcontract.ReservedCard{CardID: 52, SKUID: 21, CardKey: "PLUS-cdk-52"}}
	alerts := &fakeSubmitAlerts{}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, cards, alerts)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 1052, childID: 2052, grant: true, target: true})
	before := countSubmitReceipts(db)

	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatalf("unknown failure must surface upstream error")
	}
	if calls := merchant.calls(); calls != 1 {
		t.Fatalf("Create calls=%d, want 1", calls)
	}
	reloaded := reloadSubmitTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.FrozenReason != gptapplication.UnknownOutcomeReason {
		t.Fatalf("frozen_reason=%q, want %q", reloaded.FrozenReason, gptapplication.UnknownOutcomeReason)
	}
	if cards.isolatedCard != 0 || cards.isolatedChild != 0 {
		t.Fatalf("结局不明不得隔离预留卡: isolated=%d/%d, child=%d", cards.isolatedCard, cards.isolatedChild, task.ChildOrderID)
	}
	if countSubmitReceipts(db) != before {
		t.Fatalf("结局不明不得新增收款行")
	}
	assertNoRefundPending(db, t)
}

// task10CallOrder 记录快照读取与取槽的先后顺序（同一 goroutine 内追加）。
type task10CallOrder struct {
	mu     sync.Mutex
	events []string
}

func (o *task10CallOrder) append(event string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, event)
}

func (o *task10CallOrder) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.events...)
}

// task10SubmitReader 可配置 SKU / 错误，并记录读取次数、父单 ID 与调用顺序。
type task10SubmitReader struct {
	mu     sync.Mutex
	sku    string
	err    error
	calls  int
	lastID uint
	order  *task10CallOrder
}

func (r *task10SubmitReader) GetRechargeOrderSnapshot(orderID uint) (gptcontract.OrderSnapshot, error) {
	r.mu.Lock()
	r.calls++
	r.lastID = orderID
	sku, err := r.sku, r.err
	order := r.order
	r.mu.Unlock()
	if order != nil {
		order.append("snapshot")
	}
	if err != nil {
		return gptcontract.OrderSnapshot{}, err
	}
	return gptcontract.OrderSnapshot{
		OrderNo:  fmt.Sprintf("RG-%d", orderID),
		SKUCode:  sku,
		BizType:  "gpt_recharge",
		Amount:   "100.00",
		Currency: "CNY",
		Status:   "paid",
	}, nil
}

func (r *task10SubmitReader) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// task10SubmitBreakerStore 按键保存熔断行并统计 Mutate 次数；可注入写失败。
type task10SubmitBreakerStore struct {
	mu          sync.Mutex
	rows        map[string]jsonmap.JSON
	errFor      map[string]error
	mutateCount map[string]int
}

func newTask10SubmitBreakerStore() *task10SubmitBreakerStore {
	zero := func() jsonmap.JSON {
		return jsonmap.JSON{
			"open": false,
			"streak": jsonmap.JSON{
				gptcontract.Signal40022:         0,
				gptcontract.Signal40012:         0,
				gptcontract.SignalUpstream5xx:   0,
				gptcontract.SignalThrottle42902: 0,
			},
		}
	}
	return &task10SubmitBreakerStore{
		rows: map[string]jsonmap.JSON{
			"gpt_recharge_submit_breaker":      zero(),
			"gpt_recharge_submit_breaker_mock": zero(),
		},
		errFor:      map[string]error{},
		mutateCount: map[string]int{},
	}
}

func (s *task10SubmitBreakerStore) GetByKey(key string) (jsonmap.JSON, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[key], nil
}

func (s *task10SubmitBreakerStore) Mutate(key string, fn func(jsonmap.JSON, bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mutateCount[key]++
	if err := s.errFor[key]; err != nil {
		return nil, err
	}
	current := s.rows[key]
	next, err := fn(current, current != nil)
	if err != nil {
		return nil, err
	}
	s.rows[key] = next
	return next, nil
}

func (s *task10SubmitBreakerStore) streak(key, signal string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var streak map[string]any
	switch v := s.rows[key]["streak"].(type) {
	case map[string]any:
		streak = v
	case jsonmap.JSON:
		streak = map[string]any(v)
	}
	switch v := streak[signal].(type) {
	case float64:
		return int(v)
	case int:
		return v
	default:
		return -1
	}
}

type task10SubmitHarness struct {
	db       *gorm.DB
	merchant *fakeSubmitMerchant
	gate     *fakeSubmitGate
	cards    *fakeSubmitCards
	alerts   *fakeSubmitAlerts
	reader   *task10SubmitReader
	store    *task10SubmitBreakerStore
	breaker  *gptapplication.Breaker
}

func newTask10SubmitHarness(t *testing.T, sku string) *task10SubmitHarness {
	t.Helper()
	db := setupSubmitDB(t)
	order := &task10CallOrder{}
	reader := &task10SubmitReader{sku: sku, order: order}
	store := newTask10SubmitBreakerStore()
	gate := &fakeSubmitGate{enabled: true, slot: true, order: order}
	h := &task10SubmitHarness{
		db:       db,
		merchant: &fakeSubmitMerchant{},
		gate:     gate,
		cards:    &fakeSubmitCards{},
		alerts:   &fakeSubmitAlerts{},
		reader:   reader,
		store:    store,
		breaker:  gptapplication.NewBreaker(store, nil, time.Now().UTC),
	}
	return h
}

func (h *task10SubmitHarness) service() *gptapplication.SubmitService {
	return gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:    gptgormstore.New(h.db, testSubmitSecret),
		Merchant: h.merchant,
		Gate:     h.gate,
		Cards:    h.cards,
		Alerts:   h.alerts,
		Reader:   h.reader,
		Queue:    &fakeSubmitQueue{},
		Breaker:  h.breaker,
		Secret:   testSubmitSecret,
		Now:      time.Now().UTC,
	})
}

func (h *task10SubmitHarness) seedTask(t *testing.T, merchantID uint, cardKey string) *gptdomain.Task {
	t.Helper()
	task := seedSubmitTask(t, h.db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{
		status:    gptdomain.StatusQueued,
		attemptNo: 0,
		parentID:  1000 + merchantID,
		childID:   2000 + merchantID,
		grant:     true,
		target:    true,
	})
	id := merchantID
	task.MerchantID = &id
	if err := h.db.Save(task).Error; err != nil {
		t.Fatalf("persist merchant id: %v", err)
	}
	h.cards.card = gptcontract.ReservedCard{CardID: 3000 + merchantID, SKUID: 21, CardKey: cardKey}
	return task
}

// TestSubmitResolvesChannelBeforeSlotAndUsesChannelEgress：
// 快照在取槽前读取且只读一次；真实 / mock 使用不同 egress 与上游商户 ID。
func TestSubmitResolvesChannelBeforeSlotAndUsesChannelEgress(t *testing.T) {
	cases := []struct {
		name       string
		sku        string
		cardKey    string
		planType   string
		wantEgress string
	}{
		{"real", "PLUS", "PLUS-cdk-channel", "plus", "merchant-77"},
		{"mock", gptcontract.TestSKUCode, "MOCK001-cdk-channel", gptcontract.TestPlanCode, "mock-merchant-77"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTask10SubmitHarness(t, tc.sku)
			h.merchant.accepted = gptcontract.Accepted{
				UpstreamUUID: "UP-" + tc.name,
				OrderType:    "card_key",
				PlanType:     tc.planType,
			}
			task := h.seedTask(t, 77, tc.cardKey)

			if err := h.service().Submit(context.Background(), task.ID, 0); err != nil {
				t.Fatalf("submit: %v", err)
			}
			if got := h.reader.callCount(); got != 1 {
				t.Fatalf("snapshot must be read exactly once, got %d", got)
			}
			if h.reader.lastID != *task.ParentOrderID {
				t.Fatalf("snapshot parent id=%d want %d", h.reader.lastID, *task.ParentOrderID)
			}
			if len(h.gate.egress) != 1 || h.gate.egress[0] != tc.wantEgress {
				t.Fatalf("egress=%v want [%s]", h.gate.egress, tc.wantEgress)
			}
			events := h.gate.order.snapshot()
			if len(events) != 2 || events[0] != "snapshot" || events[1] != "slot:"+tc.wantEgress {
				t.Fatalf("order=%v want snapshot before slot:%s", events, tc.wantEgress)
			}
			if h.merchant.last().MerchantID != "77" {
				t.Fatalf("create input merchant id=%q want 77", h.merchant.last().MerchantID)
			}
		})
	}
}

// TestSubmitSnapshotFailureSkipsSlotAndBreaker：快照读取失败时不消耗商户槽、
// 不写任何熔断计数，并上报固定通道告警；任务保持可重试的排队态。
func TestSubmitSnapshotFailureSkipsSlotAndBreaker(t *testing.T) {
	h := newTask10SubmitHarness(t, "PLUS")
	h.reader.err = errors.New("order db unavailable")
	task := h.seedTask(t, 88, "PLUS-cdk-bad-snapshot")

	err := h.service().Submit(context.Background(), task.ID, 0)
	if !errors.Is(err, gptapplication.ErrSubmitInvalid) {
		t.Fatalf("err=%v want ErrSubmitInvalid", err)
	}
	if h.gate.taken != 0 {
		t.Fatalf("must not take merchant slot on snapshot failure, taken=%d", h.gate.taken)
	}
	if h.store.mutateCount["gpt_recharge_submit_breaker"] != 0 ||
		h.store.mutateCount["gpt_recharge_submit_breaker_mock"] != 0 {
		t.Fatalf("breaker must not be written on snapshot failure: %+v", h.store.mutateCount)
	}
	var found bool
	for _, kind := range h.alerts.kinds() {
		if kind == "task_channel_unavailable" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected task_channel_unavailable alert, got %v", h.alerts.kinds())
	}
	reloaded := reloadSubmitTask(t, h.db, task.ID)
	if reloaded.Status != gptdomain.StatusQueued {
		t.Fatalf("task must stay queued without claim, got %s", reloaded.Status)
	}
}

// TestSubmitMockFailureWritesMockBreakerOnly：Mock 建单失败的 40012 只增加 mock
// 熔断计数；真实键保持零，真实 Open 仍放行（本用例真实行 closed）。
func TestSubmitMockFailureWritesMockBreakerOnly(t *testing.T) {
	h := newTask10SubmitHarness(t, gptcontract.TestSKUCode)
	h.merchant.err = &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonNon2xx,
		HTTPStatus: 400, Code: 40012,
	}
	task := h.seedTask(t, 99, "MOCK001-cdk-fail")

	if err := h.service().Submit(context.Background(), task.ID, 0); err == nil {
		t.Fatal("expected upstream failure error propagation")
	}
	if got := h.store.streak("gpt_recharge_submit_breaker_mock", gptcontract.Signal40012); got != 1 {
		t.Fatalf("mock 40012 streak=%d want 1", got)
	}
	if got := h.store.streak("gpt_recharge_submit_breaker", gptcontract.Signal40012); got != 0 {
		t.Fatalf("real 40012 streak must stay 0, got %d", got)
	}
	if len(h.gate.egress) != 1 || h.gate.egress[0] != "mock-merchant-99" {
		t.Fatalf("mock egress=%v", h.gate.egress)
	}
}

// TestSubmitRealFailureWritesRealBreakerOnly：真实失败只写真实键，不触碰 mock。
func TestSubmitRealFailureWritesRealBreakerOnly(t *testing.T) {
	h := newTask10SubmitHarness(t, "PRO5")
	h.merchant.err = &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonNon2xx,
		HTTPStatus: 429, Code: 42902,
	}
	task := h.seedTask(t, 100, "PRO5-cdk-fail")

	if err := h.service().Submit(context.Background(), task.ID, 0); err == nil {
		t.Fatal("expected upstream failure error")
	}
	if got := h.store.streak("gpt_recharge_submit_breaker", gptcontract.SignalThrottle42902); got != 1 {
		t.Fatalf("real 42902 streak=%d want 1", got)
	}
	if got := h.store.streak("gpt_recharge_submit_breaker_mock", gptcontract.SignalThrottle42902); got != 0 {
		t.Fatalf("mock 42902 streak must stay 0, got %d", got)
	}
	if len(h.gate.egress) != 1 || h.gate.egress[0] != "merchant-100" {
		t.Fatalf("real egress=%v", h.gate.egress)
	}
}

// TestSubmitMockSuccessDoesNotClearRealStreak：mock 受理成功只清 mock 计数，
// 预先累积的真实连续失败计数保留。
func TestSubmitMockSuccessDoesNotClearRealStreak(t *testing.T) {
	h := newTask10SubmitHarness(t, gptcontract.TestSKUCode)
	for i := 0; i < 2; i++ {
		if err := h.breaker.TripFor(gptcontract.ChannelReal, gptcontract.Signal40012); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.breaker.TripFor(gptcontract.ChannelMock, gptcontract.Signal40012); err != nil {
		t.Fatal(err)
	}
	h.merchant.accepted = gptcontract.Accepted{
		UpstreamUUID: "UP-MOCK-OK",
		OrderType:    "card_key",
		PlanType:     gptcontract.TestPlanCode,
	}
	task := h.seedTask(t, 101, "MOCK001-cdk-ok")

	if err := h.service().Submit(context.Background(), task.ID, 0); err != nil {
		t.Fatalf("mock accepted submit: %v", err)
	}
	if got := h.store.streak("gpt_recharge_submit_breaker", gptcontract.Signal40012); got != 2 {
		t.Fatalf("real streak must survive mock success, got %d", got)
	}
	if got := h.store.streak("gpt_recharge_submit_breaker_mock", gptcontract.Signal40012); got != 0 {
		t.Fatalf("mock streak must be cleared on success, got %d", got)
	}
	if len(h.gate.egress) != 1 || h.gate.egress[0] != "mock-merchant-101" {
		t.Fatalf("mock egress=%v", h.gate.egress)
	}
}

// TestSubmitNilParentOrderIDRejectedBeforeSlotAndReader：父单缺失属于任务数据
// 校验失败，必须在取槽 / 读快照之前返回，不消耗商户槽，也不写熔断。
func TestSubmitNilParentOrderIDRejectedBeforeSlotAndReader(t *testing.T) {
	h := newTask10SubmitHarness(t, "PLUS")
	task := &gptdomain.Task{
		TenantID:      "test",
		RequestKey:    "RK-NIL-PARENT",
		ChildOrderID:  1,
		Status:        gptdomain.StatusQueued,
		AttemptNo:     0,
		BrowserDigest: "digest-nil-parent",
	}
	if err := h.db.Create(task).Error; err != nil {
		t.Fatalf("create task: %v", err)
	}

	err := h.service().Submit(context.Background(), task.ID, 0)
	if !errors.Is(err, gptapplication.ErrSubmitInvalid) {
		t.Fatalf("err=%v want ErrSubmitInvalid", err)
	}
	if h.gate.taken != 0 {
		t.Fatalf("must not take slot without parent id, taken=%d", h.gate.taken)
	}
	if h.reader.callCount() != 0 {
		t.Fatalf("must not read snapshot without parent id, calls=%d", h.reader.callCount())
	}
}

// TestSubmitAcceptedClearFailureDoesNotRollbackAcceptance：受理事实已落库后，
// 通道熔断计数清理写失败只告警、不回滚，Submit 仍返回成功；告警携带 channel。
func TestSubmitAcceptedClearFailureDoesNotRollbackAcceptance(t *testing.T) {
	h := newTask10SubmitHarness(t, "PLUS")
	h.merchant.accepted = gptcontract.Accepted{
		UpstreamUUID: "UP-CLEAR-FAIL",
		OrderType:    "card_key",
		PlanType:     "plus",
	}
	task := h.seedTask(t, 102, "PLUS-cdk-clear-fail")
	h.store.errFor["gpt_recharge_submit_breaker"] = errors.New("breaker mutate down")

	if err := h.service().Submit(context.Background(), task.ID, 0); err != nil {
		t.Fatalf("accepted submit must succeed despite breaker clear write failure: %v", err)
	}
	var sawChannel bool
	for i, kind := range h.alerts.kinds() {
		if kind == "breaker_unavailable" && strings.Contains(h.alerts.details[i], "channel=real") {
			sawChannel = true
		}
	}
	if !sawChannel {
		t.Fatalf("expected breaker_unavailable alert with channel=real, kinds=%v details=%v",
			h.alerts.kinds(), h.alerts.details)
	}
}

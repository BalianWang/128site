package consumer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"github.com/dujiao-next/internal/queue"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/hibiken/asynq"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func moneyAmount(value string) money.Amount {
	d, _ := decimal.NewFromString(value)
	return money.FromDecimal(d)
}

const testRechargeSecret = "test-recharge-jobs-secret-with-32-bytes-0123456789"

// ---- 测试替身 ----

type fakeRechargeCoordinator struct {
	mu                sync.Mutex
	queueEnabled      bool
	limiterAvailable  bool
	submissionAllowed bool
	slot              bool
	slotErr           error
	aliveErr          error
	lastAliveErr      error
	aliveAt           time.Time
	aliveCalls        int
	alerts            *fakeRechargeAlerts
	enqueued          []fakeRechargeEnqueue
	taken             int
}

type fakeRechargeEnqueue struct {
	Kind    string
	TaskID  uint
	Attempt int
	Delay   time.Duration
}

func (f *fakeRechargeCoordinator) EnqueueSubmit(taskID uint, attempt int, delay time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueued = append(f.enqueued, fakeRechargeEnqueue{Kind: "submit", TaskID: taskID, Attempt: attempt, Delay: delay})
	return nil
}

func (f *fakeRechargeCoordinator) EnqueueQuery(taskID uint, attempt int, delay time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueued = append(f.enqueued, fakeRechargeEnqueue{Kind: "query", TaskID: taskID, Attempt: attempt, Delay: delay})
	return nil
}

func (f *fakeRechargeCoordinator) EnqueueReconcile() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueued = append(f.enqueued, fakeRechargeEnqueue{Kind: "reconcile"})
	return nil
}

func (f *fakeRechargeCoordinator) SubmissionAllowed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.submissionAllowed
}

func (f *fakeRechargeCoordinator) TakeMerchantSlot(_ context.Context, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.taken++
	return f.slot, f.slotErr
}

func (f *fakeRechargeCoordinator) ReleaseMerchantSlot(_ context.Context) {}

func (f *fakeRechargeCoordinator) MarkAlive(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aliveCalls++
	f.aliveAt = time.Now().UTC()
	return f.aliveErr
}

func (f *fakeRechargeCoordinator) LastAlive(_ context.Context) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.aliveAt, f.lastAliveErr
}

func (f *fakeRechargeCoordinator) QueueEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queueEnabled
}

func (f *fakeRechargeCoordinator) RateLimiterAvailable(_ context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.limiterAvailable, nil
}

func (f *fakeRechargeCoordinator) enqueuedKinds() []fakeRechargeEnqueue {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRechargeEnqueue(nil), f.enqueued...)
}

type fakeRechargeSubmitter struct {
	mu          sync.Mutex
	store       gptcontract.Store
	submitCalls []uint
	submitErr   error
	resolve     []fakeRechargeResolve
}

type fakeRechargeResolve struct {
	ID     uint
	Reason string
}

func (f *fakeRechargeSubmitter) Submit(_ context.Context, taskID uint, _ uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitCalls = append(f.submitCalls, taskID)
	return f.submitErr
}

func (f *fakeRechargeSubmitter) ResolveUnknown(_ context.Context, taskID uint, _ uint64, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolve = append(f.resolve, fakeRechargeResolve{ID: taskID, Reason: reason})
	if f.store != nil {
		task, err := f.store.GetTaskByID(taskID)
		if err != nil || task == nil {
			return nil
		}
		// 模拟 T09 ResolveUnknown 的未知处置：CAS 冻结到 manual_review，不回 queued。
		_, _ = f.store.MarkManualReview(task.ID, task.Version, task.AttemptNo, reason,
			gptcontract.EvidenceLocalRecord, time.Now().UTC())
	}
	return nil
}

type fakeVersionResolver struct {
	mu       sync.Mutex
	versions map[uint]string
	err      error
}

func (f *fakeVersionResolver) RechargeMerchantVersion(merchantID uint) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	if f.versions == nil {
		return gptcontract.RechargeVersionV1, nil
	}
	return f.versions[merchantID], nil
}

type fakeRechargePoller struct {
	mu      sync.Mutex
	applied [][]gptcontract.Result
}

func (f *fakeRechargePoller) Poll(_ context.Context, _ uint, _ uint64) error { return nil }

func (f *fakeRechargePoller) ApplyResults(_ context.Context, _ []gptcontract.QueryExpectation, results []gptcontract.Result) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, results)
	return nil
}

type fakeRechargeMerchant struct {
	mu      sync.Mutex
	batches [][]string
	results []gptcontract.Result
	err     error
}

func (f *fakeRechargeMerchant) VerifyGrant(_ context.Context, _ string) (gptcontract.Grant, error) {
	return gptcontract.Grant{}, gptcontract.ErrMerchantGrantNotConfigured
}

func (f *fakeRechargeMerchant) Create(_ context.Context, _ gptcontract.CreateInput) (gptcontract.Accepted, error) {
	return gptcontract.Accepted{}, nil
}

func (f *fakeRechargeMerchant) Query(_ context.Context, ids []string) ([]gptcontract.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches = append(f.batches, append([]string(nil), ids...))
	return f.results, f.err
}

func (f *fakeRechargeMerchant) batchSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	sizes := make([]int, len(f.batches))
	for i, b := range f.batches {
		sizes[i] = len(b)
	}
	return sizes
}

type fakeRechargeAlerts struct {
	mu    sync.Mutex
	kinds []string
}

func (a *fakeRechargeAlerts) AlertRecharge(kind string, _ uint, _ int, _ string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, kind)
}

// rechargeJobsDBSeq 给每个夹具分配独立内存库名；原子序号避免同纳秒撞库。
var rechargeJobsDBSeq atomic.Uint64

func setupRechargeJobsDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_recharge_jobs_%d?mode=memory&cache=shared", rechargeJobsDBSeq.Add(1))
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
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}, &gptdomain.Session{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

type rechargeTaskSeed struct {
	status         gptdomain.Status
	uuid           string
	merchantID     uint
	parentID       uint
	nextAt         *time.Time
	updatedAt      time.Time
	childID        uint
	grantExpiresAt *time.Time
}

func seedRechargeTask(t *testing.T, db *gorm.DB, spec rechargeTaskSeed) *gptdomain.Task {
	t.Helper()
	parentID := spec.parentID
	if parentID == 0 {
		parentID = spec.childID + 10000
	}
	grantExpiresAt := spec.grantExpiresAt
	if grantExpiresAt == nil {
		future := spec.updatedAt.Add(time.Hour)
		grantExpiresAt = &future
	}
	task := &gptdomain.Task{
		TenantID:       "main.example.test",
		ParentOrderID:  &parentID,
		ChildOrderID:   spec.childID,
		RequestKey:     fmt.Sprintf("req-jobs-%d", spec.childID),
		Status:         spec.status,
		AttemptNo:      0,
		BrowserDigest:  "digest-jobs",
		NextActionAt:   spec.nextAt,
		UpdatedAt:      spec.updatedAt,
		CreatedAt:      spec.updatedAt,
		GrantExpiresAt: grantExpiresAt,
	}
	if spec.uuid != "" {
		task.UpstreamUUID = &spec.uuid
	}
	if spec.merchantID > 0 {
		mid := spec.merchantID
		task.MerchantID = &mid
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	return task
}

func seedRechargeReceipt(t *testing.T, db *gorm.DB, parentID uint, disposition string) {
	t.Helper()
	receipt := &gptdomain.Receipt{
		Provider:           "epay",
		MerchantAccount:    "acct-1",
		ChannelTradeNo:     fmt.Sprintf("trade-%d", parentID),
		OrderID:            &parentID,
		FulfillmentOrderID: &parentID,
		Amount:             moneyAmount("100.00"),
		Currency:           "CNY",
		Disposition:        disposition,
	}
	if err := db.Create(receipt).Error; err != nil {
		t.Fatalf("seed receipt failed: %v", err)
	}
}

func newReconcileService(db *gorm.DB, coord *fakeRechargeCoordinator, merchant *fakeRechargeMerchant, submitter *fakeRechargeSubmitter, poller *fakeRechargePoller, now time.Time, versions ...*fakeVersionResolver) *gptapplication.ReconcileService {
	alerts := &fakeRechargeAlerts{}
	if coord != nil {
		coord.alerts = alerts
	}
	store := gptgormstore.New(db, testRechargeSecret)
	if submitter != nil && submitter.store == nil {
		submitter.store = store
	}
	resolver := &fakeVersionResolver{}
	if len(versions) > 0 && versions[0] != nil {
		resolver = versions[0]
	}
	return gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		Store:          store,
		Submitter:      submitter,
		Poller:         poller,
		Merchant:       merchant,
		Coordinator:    coord,
		Versions:       resolver,
		Alerts:         alerts,
		AuthCapability: readyAuthContract{},
		Now:            func() time.Time { return now },
	})
}

// readyAuthContract 授权契约能力替身：本包用例只关心心跳 / 队列 / 限流判断，
// 契约能力缺失的停售由 gptrecharge/application 的专项用例覆盖（缺陷 02）。
type readyAuthContract struct{}

func (readyAuthContract) AuthorizationContractReady() bool { return true }

func (f *fakeRechargeCoordinator) alertKinds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.alerts == nil {
		return nil
	}
	return append([]string(nil), f.alerts.kinds...)
}

// failingStore 包装真实仓储，仅让指定扫描方法返回错误，用于整轮失败口径断言。
type failingStore struct {
	gptcontract.Store
	err error
}

func (f *failingStore) ListExpiredSubmitting(_ time.Time, _ uint, _ int) ([]*gptdomain.Task, error) {
	return nil, f.err
}

func TestRechargeRecoveryJobs(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("queue_disabled_enqueue_returns_nil_but_sale_not_ready", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		coord := &fakeRechargeCoordinator{queueEnabled: false, limiterAvailable: true}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		// 队列禁用时入队返回 nil，但不得被当作可用。
		if err := coord.EnqueueReconcile(); err != nil {
			t.Fatalf("disabled queue enqueue must return nil, got %v", err)
		}
		if err := svc.ReadyForSale(ctx); err == nil {
			t.Fatalf("disabled queue must reject new sale")
		}
	})

	t.Run("limiter_unavailable_rejects_sale", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: false, aliveAt: now.Add(-30 * time.Second)}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		if err := svc.ReadyForSale(ctx); err == nil {
			t.Fatalf("scheduler not started must reject new sale")
		}
	})

	t.Run("heartbeat_stale_or_missing_rejects_sale", func(t *testing.T) {
		db := setupRechargeJobsDB(t)

		stale := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, aliveAt: now.Add(-4 * time.Minute)}
		svcStale := newReconcileService(db, stale, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)
		if err := svcStale.ReadyForSale(ctx); err == nil {
			t.Fatalf("stale heartbeat must reject new sale")
		}

		missing := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true}
		svcMissing := newReconcileService(db, missing, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)
		if err := svcMissing.ReadyForSale(ctx); err == nil {
			t.Fatalf("missing heartbeat must reject new sale")
		}

		// 开售后放行还需提交开关开启（缺陷 02：计划性暂停默认停新售）。
		fresh := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, submissionAllowed: true, aliveAt: now.Add(-30 * time.Second)}
		svcFresh := newReconcileService(db, fresh, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)
		if err := svcFresh.ReadyForSale(ctx); err != nil {
			t.Fatalf("fresh heartbeat must allow sale, got %v", err)
		}
	})

	t.Run("heartbeat_read_failure_rejects_sale", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, lastAliveErr: errors.New("redis down")}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)
		if err := svc.ReadyForSale(ctx); err == nil {
			t.Fatalf("heartbeat read failure must reject new sale")
		}
	})

	t.Run("reconcile_enqueues_due_submit_and_queries_inflight", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		queued := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusQueued, merchantID: 1, nextAt: &due, updatedAt: now, childID: 11})
		inFlight := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-1", merchantID: 1, nextAt: &due, updatedAt: now, childID: 12})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		merchant := &fakeRechargeMerchant{}
		submitter := &fakeRechargeSubmitter{}
		poller := &fakeRechargePoller{}
		svc := newReconcileService(db, coord, merchant, submitter, poller, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}

		var sawSubmit bool
		for _, e := range coord.enqueuedKinds() {
			if e.Kind == "submit" && e.TaskID == queued.ID {
				sawSubmit = true
			}
		}
		if !sawSubmit {
			t.Fatalf("expected submit enqueue for queued task, got %+v", coord.enqueuedKinds())
		}
		// 到期在途由补偿扫描直接合并查询；单笔任务一次 Query，UUID 不串单。
		if sizes := merchant.batchSizes(); len(sizes) != 1 || sizes[0] != 1 {
			t.Fatalf("expected one batch of 1, got %v", sizes)
		}
		if len(poller.applied) != 1 || len(poller.applied[0]) != 0 {
			t.Fatalf("expected poller applied one empty result set, got %+v", poller.applied)
		}
		_ = inFlight
	})

	t.Run("expired_submitting_resolved_as_unknown_not_queued", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		leaseExpired := now.Add(-time.Minute)
		stale := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusSubmitting, nextAt: &leaseExpired, updatedAt: now.Add(-10 * time.Minute), childID: 21})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		submitter := &fakeRechargeSubmitter{}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, submitter, &fakeRechargePoller{}, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		if len(submitter.resolve) != 1 || submitter.resolve[0].ID != stale.ID {
			t.Fatalf("expired submitting must resolve unknown once, got %+v", submitter.resolve)
		}
		if reason := submitter.resolve[0].Reason; reason != "lease_expired" {
			t.Fatalf("expected lease_expired reason, got %q", reason)
		}
		// 真库终态断言：未知处置必须冻结到 manual_review，绝不回 queued。
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, stale.ID).Error; err != nil {
			t.Fatalf("reload task failed: %v", err)
		}
		if reloaded.Status != gptdomain.StatusManualReview {
			t.Fatalf("expired submitting must end manual_review, got %s", reloaded.Status)
		}
		if reloaded.Status == gptdomain.StatusQueued {
			t.Fatalf("expired submitting must not return to queued")
		}
	})

	t.Run("stuck_inflight_after_30m_goes_manual_review", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		stuck := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-STUCK", merchantID: 1, updatedAt: now.Add(-31 * time.Minute), childID: 31})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, stuck.ID).Error; err != nil {
			t.Fatalf("reload task failed: %v", err)
		}
		if reloaded.Status != gptdomain.StatusManualReview {
			t.Fatalf("stuck task must go manual_review, got %s", reloaded.Status)
		}
		if reloaded.Status == gptdomain.StatusQueued {
			t.Fatalf("stuck task must not return to queued")
		}
	})

	t.Run("batch_query_merged_up_to_100_per_group", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		for i := uint(0); i < 101; i++ {
			uuid := fmt.Sprintf("UP-%d", i)
			seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: uuid, merchantID: 7, nextAt: &due, updatedAt: now, childID: 100 + i})
		}
		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		merchant := &fakeRechargeMerchant{}
		svc := newReconcileService(db, coord, merchant, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		sizes := merchant.batchSizes()
		if len(sizes) != 2 {
			t.Fatalf("expected two batches (>100 split), got %v", sizes)
		}
		for _, size := range sizes {
			if size > 100 {
				t.Fatalf("batch must not exceed 100, got %d", size)
			}
		}
		if sizes[0] != 100 || sizes[1] != 1 {
			t.Fatalf("expected batches 100/1, got %v", sizes)
		}
	})

	t.Run("quota_exhausted_skips_outbound_and_keeps_inflight", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		task := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-QUOTA", merchantID: 1, nextAt: &due, updatedAt: now, childID: 41})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: false, aliveAt: now}
		merchant := &fakeRechargeMerchant{}
		svc := newReconcileService(db, coord, merchant, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		if len(merchant.batches) != 0 {
			t.Fatalf("exhausted quota must not call merchant query, batches=%v", merchant.batches)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload task failed: %v", err)
		}
		if reloaded.Status != gptdomain.StatusProcessing {
			t.Fatalf("task must stay in-flight, got %s", reloaded.Status)
		}
		if reloaded.NextActionAt == nil {
			t.Fatalf("deferred task must reschedule next action")
		}
	})

	t.Run("retry_after_reschedules_query_further_out", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		task := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-RA", merchantID: 1, nextAt: &due, updatedAt: now, childID: 51})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		merchant := &fakeRechargeMerchant{err: &gptcontract.RetryAfterError{Delay: 20 * time.Second, Cause: errors.New("rate limited")}}
		svc := newReconcileService(db, coord, merchant, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload task failed: %v", err)
		}
		if reloaded.NextActionAt == nil || reloaded.NextActionAt.Before(now.Add(20*time.Second)) {
			t.Fatalf("next action must honor Retry-After 20s, got %v", reloaded.NextActionAt)
		}
	})

	t.Run("redis_down_reconcile_still_completes_without_blocking_receipts", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-NORDISK", merchantID: 1, nextAt: &due, updatedAt: now, childID: 61})

		// Redis 断开：额度取失败、心跳读写失败；补偿扫描本身不依赖 Redis，仍须走完。
		coord := &fakeRechargeCoordinator{
			queueEnabled:     true,
			limiterAvailable: true,
			slot:             false,
			slotErr:          errors.New("redis down"),
			aliveErr:         errors.New("redis down"),
			lastAliveErr:     errors.New("redis down"),
		}
		merchant := &fakeRechargeMerchant{}
		svc := newReconcileService(db, coord, merchant, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile must not fail when redis is down, got %v", err)
		}
		if len(merchant.batches) != 0 {
			t.Fatalf("redis down must pause outbound, batches=%v", merchant.batches)
		}
		if err := svc.ReadyForSale(ctx); err == nil {
			t.Fatalf("redis down must reject new sale")
		}
	})

	t.Run("different_merchant_versions_not_batched", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-V1", merchantID: 1, nextAt: &due, updatedAt: now, childID: 71})
		seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-V2", merchantID: 2, nextAt: &due, updatedAt: now, childID: 72})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		merchant := &fakeRechargeMerchant{}
		resolver := &fakeVersionResolver{versions: map[uint]string{1: gptcontract.RechargeVersionV1, 2: gptcontract.RechargeVersionV2}}
		svc := newReconcileService(db, coord, merchant, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now, resolver)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		sizes := merchant.batchSizes()
		if len(sizes) != 2 {
			t.Fatalf("v1/v2 tasks must split into two version groups, got %v", sizes)
		}
		for _, size := range sizes {
			if size != 1 {
				t.Fatalf("each version group must hold one task, got %v", sizes)
			}
		}
	})

	t.Run("unknown_or_missing_version_skips_outbound", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-UNKNOWN", merchantID: 3, nextAt: &due, updatedAt: now, childID: 73})
		seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-ERR", merchantID: 4, nextAt: &due, updatedAt: now, childID: 74})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		merchant := &fakeRechargeMerchant{}
		resolver := &fakeVersionResolver{versions: map[uint]string{3: "v9"}, err: errors.New("version lookup down")}
		svc := newReconcileService(db, coord, merchant, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now, resolver)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		if len(merchant.batches) != 0 {
			t.Fatalf("unknown/missing version must not call merchant query, batches=%v", merchant.batches)
		}
		var sawAlert bool
		for _, kind := range coord.alertKinds() {
			if kind == "merchant_version_unavailable" {
				sawAlert = true
			}
		}
		if !sawAlert {
			t.Fatalf("expected merchant_version_unavailable alert, got %+v", coord.alertKinds())
		}
	})

	t.Run("attributed_paid_queued_due_is_requeued_without_replay", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		task := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusQueued, merchantID: 1, nextAt: &due, updatedAt: now, childID: 81})
		seedRechargeReceipt(t, db, *task.ParentOrderID, gptdomain.ReceiptDispositionAttributed)

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		submitter := &fakeRechargeSubmitter{}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, submitter, &fakeRechargePoller{}, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		var sawSubmit bool
		for _, e := range coord.enqueuedKinds() {
			if e.Kind == "submit" && e.TaskID == task.ID {
				sawSubmit = true
			}
		}
		if !sawSubmit {
			t.Fatalf("attributed paid queued task must be requeued for submit, got %+v", coord.enqueuedKinds())
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload task failed: %v", err)
		}
		if reloaded.Status != gptdomain.StatusQueued {
			t.Fatalf("compensation must not change task status, got %s", reloaded.Status)
		}
		if !reloaded.UpdatedAt.Equal(task.UpdatedAt) {
			t.Fatalf("compensation must not rewrite updated_at, got %v want %v", reloaded.UpdatedAt, task.UpdatedAt)
		}
	})

	t.Run("attributed_terminal_task_not_selected", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		done := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusSucceeded, merchantID: 1, nextAt: &due, updatedAt: now, childID: 82})
		seedRechargeReceipt(t, db, *done.ParentOrderID, gptdomain.ReceiptDispositionAttributed)

		store := gptgormstore.New(db, testRechargeSecret)
		page, err := store.ListAttributedDueTasks(now, 0, 100)
		if err != nil {
			t.Fatalf("list attributed failed: %v", err)
		}
		for _, p := range page {
			if p.ID == done.ID {
				t.Fatalf("terminal task must not be selected by attributed scan, got %+v", page)
			}
		}
	})

	t.Run("unpaid_exception_task_not_selected", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		task := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusQueued, merchantID: 1, nextAt: &due, updatedAt: now, childID: 83})
		seedRechargeReceipt(t, db, *task.ParentOrderID, gptdomain.ReceiptDispositionException)

		store := gptgormstore.New(db, testRechargeSecret)
		page, err := store.ListAttributedDueTasks(now, 0, 100)
		if err != nil {
			t.Fatalf("list attributed failed: %v", err)
		}
		for _, p := range page {
			if p.ID == task.ID {
				t.Fatalf("exception receipt must not be selected by attributed scan, got %+v", page)
			}
		}
	})

	t.Run("duplicate_scan_only_one_effective_outbound", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-D1", merchantID: 1, nextAt: &due, updatedAt: now, childID: 91})
		seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-D2", merchantID: 1, nextAt: &due, updatedAt: now, childID: 92})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		merchant := &fakeRechargeMerchant{}
		svc := newReconcileService(db, coord, merchant, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("first reconcile failed: %v", err)
		}
		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("second reconcile failed: %v", err)
		}
		if len(merchant.batches) != 1 {
			t.Fatalf("duplicate scan must produce one outbound batch, got %d", len(merchant.batches))
		}
	})

	t.Run("grant_expired_task_not_enqueued", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		expired := now.Add(-time.Hour)
		task := seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusQueued, merchantID: 1, nextAt: &due, updatedAt: now, childID: 93, grantExpiresAt: &expired})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		for _, e := range coord.enqueuedKinds() {
			if e.TaskID == task.ID {
				t.Fatalf("grant-expired task must not be enqueued, got %+v", coord.enqueuedKinds())
			}
		}
	})

	t.Run("whole_round_failure_does_not_write_heartbeat", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, aliveAt: now}
		store := &failingStore{Store: gptgormstore.New(db, testRechargeSecret), err: errors.New("db down")}
		svc := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			Store:       store,
			Submitter:   &fakeRechargeSubmitter{},
			Poller:      &fakeRechargePoller{},
			Merchant:    &fakeRechargeMerchant{},
			Coordinator: coord,
			Versions:    &fakeVersionResolver{},
			Alerts:      &fakeRechargeAlerts{},
			Now:         func() time.Time { return now },
		})

		if err := svc.Reconcile(ctx, now); err == nil {
			t.Fatalf("round failure must propagate the store error")
		}
		if coord.aliveCalls != 0 {
			t.Fatalf("whole-round failure must not write heartbeat, calls=%d", coord.aliveCalls)
		}
	})

	t.Run("single_item_alert_still_writes_heartbeat", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		seedRechargeTask(t, db, rechargeTaskSeed{status: gptdomain.StatusProcessing, uuid: "UP-ALERT", merchantID: 3, nextAt: &due, updatedAt: now, childID: 94})

		coord := &fakeRechargeCoordinator{queueEnabled: true, limiterAvailable: true, slot: true, aliveAt: now}
		resolver := &fakeVersionResolver{versions: map[uint]string{3: "v9"}}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now, resolver)

		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
		if coord.aliveCalls != 1 {
			t.Fatalf("completed round with single-item alert must write heartbeat once, calls=%d", coord.aliveCalls)
		}
	})
}

// TestGptRechargeSubmitMessageSemantics 锁定建单消息的收尾口径（缺陷 38）：
// 领取前的暂时性拒绝与"消息作废"必须正常结束消息——错误收尾会被 Asynq 归档，
// 归档条目的任务 ID 长期存在，补投同代次只会持续冲突；真实故障仍要冒泡留证。
func TestGptRechargeSubmitMessageSemantics(t *testing.T) {
	ctx := context.Background()
	newTask := func(t *testing.T) *asynq.Task {
		t.Helper()
		task, err := queue.NewGptRechargeSubmitTask(queue.RechargeTaskPayload{TaskID: 42, Attempt: 1})
		if err != nil {
			t.Fatalf("build task failed: %v", err)
		}
		return task
	}

	transient := map[string]error{
		"quota_busy":      gptapplication.ErrSubmitBusy,
		"submit_disabled": gptapplication.ErrSubmitDisabled,
		"claim_conflict":  gptapplication.ErrSubmitConflict,
		"stale_attempt":   gptapplication.ErrStaleAttempt,
		"not_ready":       gptapplication.ErrSubmitNotReady,
	}
	for name, sentinel := range transient {
		t.Run(name+"_ends_message_without_archive", func(t *testing.T) {
			submitter := &fakeRechargeSubmitter{submitErr: fmt.Errorf("wrapped: %w", sentinel)}
			consumer := &Consumer{GptSubmitter: submitter}
			if err := consumer.handleGptRechargeSubmit(ctx, newTask(t)); err != nil {
				t.Fatalf("%s must not fail the message, got %v", name, err)
			}
			if len(submitter.submitCalls) != 1 {
				t.Fatalf("submit must be attempted once, got %v", submitter.submitCalls)
			}
		})
	}

	// 反向守卫（复审 N1）：吞的边界不能被随手放宽。ErrSubmitInvalid 表示前置事实不满足
	// （授权退回、卡缺失、归属不符），必须留证归档，不得当成"暂时失败"静默丢掉。
	for name, mustSurface := range map[string]error{
		"invalid": gptapplication.ErrSubmitInvalid,
		"unknown": errors.New("merchant transport broken"),
	} {
		t.Run(name+"_still_propagates", func(t *testing.T) {
			consumer := &Consumer{GptSubmitter: &fakeRechargeSubmitter{submitErr: mustSurface}}
			err := consumer.handleGptRechargeSubmit(ctx, newTask(t))
			if !errors.Is(err, mustSurface) {
				t.Fatalf("%s must propagate for evidence, got %v", name, err)
			}
		})
	}

	t.Run("upstream_failure_still_propagates_for_evidence", func(t *testing.T) {
		upstream := errors.New("merchant transport broken")
		consumer := &Consumer{GptSubmitter: &fakeRechargeSubmitter{submitErr: upstream}}
		err := consumer.handleGptRechargeSubmit(ctx, newTask(t))
		if !errors.Is(err, upstream) {
			t.Fatalf("real failure must propagate, got %v", err)
		}
	})

	t.Run("bad_payload_is_dropped", func(t *testing.T) {
		submitter := &fakeRechargeSubmitter{}
		consumer := &Consumer{GptSubmitter: submitter}
		if err := consumer.handleGptRechargeSubmit(ctx, asynq.NewTask(queue.TaskGptRechargeSubmit, []byte("{not-json"))); err != nil {
			t.Fatalf("bad payload must be dropped, got %v", err)
		}
		if len(submitter.submitCalls) != 0 {
			t.Fatalf("bad payload must not reach submitter, got %v", submitter.submitCalls)
		}
	})
}

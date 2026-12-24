package consumer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

const testRechargeSecret = "test-recharge-jobs-secret-with-32-bytes-0123456789"

// ---- 测试替身 ----

type fakeRechargeCoordinator struct {
	mu                sync.Mutex
	queueEnabled      bool
	schedulerStarted  bool
	submissionAllowed bool
	slot              bool
	slotErr           error
	aliveErr          error
	lastAliveErr      error
	aliveAt           time.Time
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

func (f *fakeRechargeCoordinator) SchedulerStarted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.schedulerStarted
}

func (f *fakeRechargeCoordinator) MarkSchedulerStarted() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.schedulerStarted = true
}

func (f *fakeRechargeCoordinator) enqueuedKinds() []fakeRechargeEnqueue {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRechargeEnqueue(nil), f.enqueued...)
}

type fakeRechargeSubmitter struct {
	mu          sync.Mutex
	submitCalls []uint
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
	return nil
}

func (f *fakeRechargeSubmitter) ResolveUnknown(_ context.Context, taskID uint, _ uint64, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolve = append(f.resolve, fakeRechargeResolve{ID: taskID, Reason: reason})
	return nil
}

type fakeRechargePoller struct {
	mu      sync.Mutex
	applied [][]gptcontract.Result
}

func (f *fakeRechargePoller) Poll(_ context.Context, _ uint, _ uint64) error { return nil }

func (f *fakeRechargePoller) ApplyResults(_ context.Context, results []gptcontract.Result) error {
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

func setupRechargeJobsDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_recharge_jobs_%d?mode=memory&cache=shared", time.Now().UnixNano())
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

func seedRechargeTask(t *testing.T, db *gorm.DB, spec struct {
	status     gptdomain.Status
	uuid       string
	merchantID uint
	nextAt     *time.Time
	updatedAt  time.Time
	childID    uint
}) *gptdomain.Task {
	t.Helper()
	task := &gptdomain.Task{
		TenantID:      "main.example.test",
		ChildOrderID:  spec.childID,
		RequestKey:    fmt.Sprintf("req-jobs-%d", spec.childID),
		Status:        spec.status,
		AttemptNo:     0,
		BrowserDigest: "digest-jobs",
		NextActionAt:  spec.nextAt,
		UpdatedAt:     spec.updatedAt,
		CreatedAt:     spec.updatedAt,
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

func newReconcileService(db *gorm.DB, coord *fakeRechargeCoordinator, merchant *fakeRechargeMerchant, submitter *fakeRechargeSubmitter, poller *fakeRechargePoller, now time.Time) *gptapplication.ReconcileService {
	alerts := &fakeRechargeAlerts{}
	return gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		Store:       gptgormstore.New(db, testRechargeSecret),
		Submitter:   submitter,
		Poller:      poller,
		Merchant:    merchant,
		Coordinator: coord,
		Alerts:      alerts,
		Now:         func() time.Time { return now },
	})
}

func TestRechargeRecoveryJobs(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("queue_disabled_enqueue_returns_nil_but_sale_not_ready", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		coord := &fakeRechargeCoordinator{queueEnabled: false, schedulerStarted: true}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		// 队列禁用时入队返回 nil，但不得被当作可用。
		if err := coord.EnqueueReconcile(); err != nil {
			t.Fatalf("disabled queue enqueue must return nil, got %v", err)
		}
		if err := svc.ReadyForSale(ctx); err == nil {
			t.Fatalf("disabled queue must reject new sale")
		}
	})

	t.Run("scheduler_not_started_rejects_sale", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		coord := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: false, aliveAt: now.Add(-30 * time.Second)}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)

		if err := svc.ReadyForSale(ctx); err == nil {
			t.Fatalf("scheduler not started must reject new sale")
		}
	})

	t.Run("heartbeat_stale_or_missing_rejects_sale", func(t *testing.T) {
		db := setupRechargeJobsDB(t)

		stale := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true, aliveAt: now.Add(-4 * time.Minute)}
		svcStale := newReconcileService(db, stale, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)
		if err := svcStale.ReadyForSale(ctx); err == nil {
			t.Fatalf("stale heartbeat must reject new sale")
		}

		missing := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true}
		svcMissing := newReconcileService(db, missing, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)
		if err := svcMissing.ReadyForSale(ctx); err == nil {
			t.Fatalf("missing heartbeat must reject new sale")
		}

		fresh := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true, aliveAt: now.Add(-30 * time.Second)}
		svcFresh := newReconcileService(db, fresh, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)
		if err := svcFresh.ReadyForSale(ctx); err != nil {
			t.Fatalf("fresh heartbeat must allow sale, got %v", err)
		}
	})

	t.Run("heartbeat_read_failure_rejects_sale", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		coord := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true, lastAliveErr: errors.New("redis down")}
		svc := newReconcileService(db, coord, &fakeRechargeMerchant{}, &fakeRechargeSubmitter{}, &fakeRechargePoller{}, now)
		if err := svc.ReadyForSale(ctx); err == nil {
			t.Fatalf("heartbeat read failure must reject new sale")
		}
	})

	t.Run("reconcile_enqueues_due_submit_and_queries_inflight", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		due := now.Add(-time.Minute)
		queued := seedRechargeTask(t, db, struct {
			status     gptdomain.Status
			uuid       string
			merchantID uint
			nextAt     *time.Time
			updatedAt  time.Time
			childID    uint
		}{status: gptdomain.StatusQueued, merchantID: 1, nextAt: &due, updatedAt: now, childID: 11})
		inFlight := seedRechargeTask(t, db, struct {
			status     gptdomain.Status
			uuid       string
			merchantID uint
			nextAt     *time.Time
			updatedAt  time.Time
			childID    uint
		}{status: gptdomain.StatusProcessing, uuid: "UP-1", merchantID: 1, nextAt: &due, updatedAt: now, childID: 12})

		coord := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true, slot: true, aliveAt: now}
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
		stale := seedRechargeTask(t, db, struct {
			status     gptdomain.Status
			uuid       string
			merchantID uint
			nextAt     *time.Time
			updatedAt  time.Time
			childID    uint
		}{status: gptdomain.StatusSubmitting, nextAt: &leaseExpired, updatedAt: now.Add(-10 * time.Minute), childID: 21})

		coord := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true, slot: true, aliveAt: now}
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
	})

	t.Run("stuck_inflight_after_30m_goes_manual_review", func(t *testing.T) {
		db := setupRechargeJobsDB(t)
		stuck := seedRechargeTask(t, db, struct {
			status     gptdomain.Status
			uuid       string
			merchantID uint
			nextAt     *time.Time
			updatedAt  time.Time
			childID    uint
		}{status: gptdomain.StatusProcessing, uuid: "UP-STUCK", merchantID: 1, updatedAt: now.Add(-31 * time.Minute), childID: 31})

		coord := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true, slot: true, aliveAt: now}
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
			seedRechargeTask(t, db, struct {
				status     gptdomain.Status
				uuid       string
				merchantID uint
				nextAt     *time.Time
				updatedAt  time.Time
				childID    uint
			}{status: gptdomain.StatusProcessing, uuid: uuid, merchantID: 7, nextAt: &due, updatedAt: now, childID: 100 + i})
		}
		coord := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true, slot: true, aliveAt: now}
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
		task := seedRechargeTask(t, db, struct {
			status     gptdomain.Status
			uuid       string
			merchantID uint
			nextAt     *time.Time
			updatedAt  time.Time
			childID    uint
		}{status: gptdomain.StatusProcessing, uuid: "UP-QUOTA", merchantID: 1, nextAt: &due, updatedAt: now, childID: 41})

		coord := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true, slot: false, aliveAt: now}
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
		task := seedRechargeTask(t, db, struct {
			status     gptdomain.Status
			uuid       string
			merchantID uint
			nextAt     *time.Time
			updatedAt  time.Time
			childID    uint
		}{status: gptdomain.StatusProcessing, uuid: "UP-RA", merchantID: 1, nextAt: &due, updatedAt: now, childID: 51})

		coord := &fakeRechargeCoordinator{queueEnabled: true, schedulerStarted: true, slot: true, aliveAt: now}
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
		seedRechargeTask(t, db, struct {
			status     gptdomain.Status
			uuid       string
			merchantID uint
			nextAt     *time.Time
			updatedAt  time.Time
			childID    uint
		}{status: gptdomain.StatusProcessing, uuid: "UP-NORDISK", merchantID: 1, nextAt: &due, updatedAt: now, childID: 61})

		// Redis 断开：额度取失败、心跳读写失败；补偿扫描本身不依赖 Redis，仍须走完。
		coord := &fakeRechargeCoordinator{
			queueEnabled:     true,
			schedulerStarted: true,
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
}

package application

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type sharedGateHeartbeat struct {
	mu  sync.Mutex
	at  time.Time
	err error
}

type fakeGateCoordinator struct {
	queueEnabled     bool
	limiterAvailable bool
	submitPaused     bool
	heartbeat        *sharedGateHeartbeat
}

func (f *fakeGateCoordinator) EnqueueSubmit(uint, int, time.Duration) error { return nil }
func (f *fakeGateCoordinator) EnqueueQuery(uint, int, time.Duration) error  { return nil }
func (f *fakeGateCoordinator) EnqueueReconcile() error                      { return nil }
func (f *fakeGateCoordinator) SubmissionAllowed() bool                      { return !f.submitPaused }
func (f *fakeGateCoordinator) TakeMerchantSlot(context.Context, string) (bool, error) {
	return true, nil
}
func (f *fakeGateCoordinator) ReleaseMerchantSlot(context.Context) {}

func (f *fakeGateCoordinator) MarkAlive(_ context.Context) error {
	f.heartbeat.mu.Lock()
	defer f.heartbeat.mu.Unlock()
	f.heartbeat.at = time.Now().UTC()
	return f.heartbeat.err
}

func (f *fakeGateCoordinator) LastAlive(_ context.Context) (time.Time, error) {
	f.heartbeat.mu.Lock()
	defer f.heartbeat.mu.Unlock()
	return f.heartbeat.at, f.heartbeat.err
}

func (f *fakeGateCoordinator) QueueEnabled() bool { return f.queueEnabled }

func (f *fakeGateCoordinator) RateLimiterAvailable(_ context.Context) (bool, error) {
	return f.limiterAvailable, nil
}

// fakeAuthCapability 销售闸门用的授权契约能力替身；真契约未落地时生产实现恒为 false。
type fakeAuthCapability struct{ ready bool }

func (f fakeAuthCapability) AuthorizationContractReady() bool { return f.ready }

// newGateService 构造只关心"队列 / 限流 / 心跳"的开售闸门服务：
// 授权契约按已就绪处理，契约缺失本身由 TestSaleGateRequiresAuthorizationContract 单独覆盖。
func newGateService(coord gptcontract.RechargeCoordinator) *ReconcileService {
	return NewReconcileService(ReconcileOptions{
		Store:          gptgormstore.New(nil, "test-reconcile-secret"),
		Coordinator:    coord,
		AuthCapability: fakeAuthCapability{ready: true},
	})
}

// TestSaleGateRequiresAuthorizationContract 守住缺陷 02：上游只有拒绝伪授权的桩时，
// 即使队列、限流、心跳全绿也必须停售，且"提交开关关闭"独立停售。
func TestSaleGateRequiresAuthorizationContract(t *testing.T) {
	ctx := context.Background()
	fresh := func() *fakeGateCoordinator {
		return &fakeGateCoordinator{
			queueEnabled:     true,
			limiterAvailable: true,
			heartbeat:        &sharedGateHeartbeat{at: time.Now().UTC()},
		}
	}
	build := func(coord gptcontract.RechargeCoordinator, cap gptcontract.AuthCapability) *ReconcileService {
		return NewReconcileService(ReconcileOptions{
			Store:          gptgormstore.New(nil, "test-reconcile-secret"),
			Coordinator:    coord,
			AuthCapability: cap,
		})
	}

	t.Run("stub_grant_capability_blocks_sale_even_with_fresh_heartbeat", func(t *testing.T) {
		err := build(fresh(), fakeAuthCapability{ready: false}).ReadyForSale(ctx)
		if !errors.Is(err, ErrSaleAuthorizationUnavailable) {
			t.Fatalf("err=%v, want ErrSaleAuthorizationUnavailable", err)
		}
	})

	t.Run("nil_capability_blocks_sale", func(t *testing.T) {
		if err := build(fresh(), nil).ReadyForSale(ctx); !errors.Is(err, ErrSaleAuthorizationUnavailable) {
			t.Fatalf("err=%v, want ErrSaleAuthorizationUnavailable", err)
		}
	})

	t.Run("submit_paused_stops_new_sale", func(t *testing.T) {
		coord := fresh()
		coord.submitPaused = true
		if err := build(coord, fakeAuthCapability{ready: true}).ReadyForSale(ctx); !errors.Is(err, ErrSaleDisabled) {
			t.Fatalf("err=%v, want ErrSaleDisabled", err)
		}
	})

	t.Run("ready_capability_and_submit_allows_sale", func(t *testing.T) {
		if err := build(fresh(), fakeAuthCapability{ready: true}).ReadyForSale(ctx); err != nil {
			t.Fatalf("must allow sale: %v", err)
		}
	})
}

// 开售闸门只依赖共享心跳新鲜度 + 队列启用 + 限流可用；进程内调度器启动位不参与判活。
func TestSaleGateRejectsWithoutFreshHeartbeat(t *testing.T) {
	ctx := context.Background()

	t.Run("queue_disabled_rejected", func(t *testing.T) {
		hb := &sharedGateHeartbeat{at: time.Now().UTC()}
		coord := &fakeGateCoordinator{queueEnabled: false, limiterAvailable: true, heartbeat: hb}
		if err := newGateService(coord).ReadyForSale(ctx); !errors.Is(err, ErrSaleDisabled) {
			t.Fatalf("err=%v, want ErrSaleDisabled", err)
		}
	})

	t.Run("limiter_unavailable_rejected", func(t *testing.T) {
		hb := &sharedGateHeartbeat{at: time.Now().UTC()}
		coord := &fakeGateCoordinator{queueEnabled: true, limiterAvailable: false, heartbeat: hb}
		if err := newGateService(coord).ReadyForSale(ctx); !errors.Is(err, ErrSaleNotReady) {
			t.Fatalf("err=%v, want ErrSaleNotReady", err)
		}
	})

	t.Run("heartbeat_read_error_rejected", func(t *testing.T) {
		hb := &sharedGateHeartbeat{err: errors.New("redis down")}
		coord := &fakeGateCoordinator{queueEnabled: true, limiterAvailable: true, heartbeat: hb}
		if err := newGateService(coord).ReadyForSale(ctx); !errors.Is(err, ErrSaleNotReady) {
			t.Fatalf("err=%v, want ErrSaleNotReady", err)
		}
	})

	t.Run("heartbeat_never_written_rejected", func(t *testing.T) {
		hb := &sharedGateHeartbeat{}
		coord := &fakeGateCoordinator{queueEnabled: true, limiterAvailable: true, heartbeat: hb}
		if err := newGateService(coord).ReadyForSale(ctx); !errors.Is(err, ErrSaleNotReady) {
			t.Fatalf("err=%v, want ErrSaleNotReady", err)
		}
	})

	t.Run("heartbeat_stale_rejected", func(t *testing.T) {
		hb := &sharedGateHeartbeat{at: time.Now().UTC().Add(-10 * time.Minute)}
		coord := &fakeGateCoordinator{queueEnabled: true, limiterAvailable: true, heartbeat: hb}
		if err := newGateService(coord).ReadyForSale(ctx); !errors.Is(err, ErrSaleStale) {
			t.Fatalf("err=%v, want ErrSaleStale", err)
		}
	})

	t.Run("fresh_heartbeat_allows_sale", func(t *testing.T) {
		hb := &sharedGateHeartbeat{at: time.Now().UTC()}
		coord := &fakeGateCoordinator{queueEnabled: true, limiterAvailable: true, heartbeat: hb}
		if err := newGateService(coord).ReadyForSale(ctx); err != nil {
			t.Fatalf("fresh heartbeat must allow sale: %v", err)
		}
	})
}

// API 与 Worker 分进程：两个 coordinator 实例共享同一心跳，API 实例自己从未启动调度器，
// 仅凭共享心跳新鲜度判活——不存在进程内启动位可供读取。
func TestSaleGateCrossProcessSharedHeartbeat(t *testing.T) {
	ctx := context.Background()
	hb := &sharedGateHeartbeat{}

	worker := &fakeGateCoordinator{queueEnabled: true, limiterAvailable: true, heartbeat: hb}
	api := &fakeGateCoordinator{queueEnabled: true, limiterAvailable: true, heartbeat: hb}

	// Worker 尚未写心跳：API 侧拒绝。
	if err := newGateService(api).ReadyForSale(ctx); !errors.Is(err, ErrSaleNotReady) {
		t.Fatalf("before worker alive, err=%v, want ErrSaleNotReady", err)
	}

	if err := worker.MarkAlive(ctx); err != nil {
		t.Fatalf("worker mark alive failed: %v", err)
	}

	// API 侧独立实例（无本地启动位）读到共享新鲜心跳后放行。
	if err := newGateService(api).ReadyForSale(ctx); err != nil {
		t.Fatalf("api process must allow sale on shared fresh heartbeat: %v", err)
	}
}

func setupExpiredOrdersDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_expired_orders_%d?mode=memory&cache=shared", time.Now().UnixNano())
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
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}, &orderdomain.Order{}, &orderdomain.OrderItem{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

// seedExpiredRechargeOrder 造一条到期未付的充值父单 + 承载它的待付款任务。
func seedExpiredRechargeOrder(t *testing.T, db *gorm.DB, no string, expiresAt time.Time, status string) (*orderdomain.Order, *gptdomain.Task) {
	t.Helper()
	now := time.Now().UTC()
	order := &orderdomain.Order{
		OrderNo:     no,
		Status:      status,
		Currency:    "CNY",
		BizType:     constants.FulfillmentTypeGPTRecharge,
		TotalAmount: money.FromDecimal(decimal.NewFromInt(100)),
		ExpiresAt:   &expiresAt,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("seed order %s failed: %v", no, err)
	}
	slot := fmt.Sprintf("slot-%s", no)
	task := &gptdomain.Task{
		TenantID:      "tenant-expired",
		ParentOrderID: &order.ID,
		ChildOrderID:  order.ID + 900000,
		RequestKey:    fmt.Sprintf("RK-%s", no),
		Status:        gptdomain.StatusPendingPayment,
		PendingSlot:   &slot,
		BrowserDigest: "digest-expired",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task for %s failed: %v", no, err)
	}
	return order, task
}

type fakeExpiredCanceller struct {
	mu      sync.Mutex
	called  []uint
	failOn  map[uint]error
	failAll error
}

func (f *fakeExpiredCanceller) CancelExpiredOrder(_ context.Context, orderID uint) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called = append(f.called, orderID)
	if err, ok := f.failOn[orderID]; ok {
		return err
	}
	return f.failAll
}

func (f *fakeExpiredCanceller) snapshot() []uint {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uint(nil), f.called...)
}

type fakeExpiredCoordinator struct{ alive int }

func (f *fakeExpiredCoordinator) EnqueueSubmit(uint, int, time.Duration) error { return nil }
func (f *fakeExpiredCoordinator) EnqueueQuery(uint, int, time.Duration) error  { return nil }
func (f *fakeExpiredCoordinator) EnqueueReconcile() error                      { return nil }
func (f *fakeExpiredCoordinator) SubmissionAllowed() bool                      { return true }
func (f *fakeExpiredCoordinator) TakeMerchantSlot(context.Context, string) (bool, error) {
	return true, nil
}
func (f *fakeExpiredCoordinator) ReleaseMerchantSlot(context.Context) {}
func (f *fakeExpiredCoordinator) MarkAlive(context.Context) error {
	f.alive++
	return nil
}
func (f *fakeExpiredCoordinator) LastAlive(context.Context) (time.Time, error) {
	return time.Now().UTC(), nil
}
func (f *fakeExpiredCoordinator) QueueEnabled() bool { return true }
func (f *fakeExpiredCoordinator) RateLimiterAvailable(context.Context) (bool, error) {
	return true, nil
}

type fakeExpiredAlerts struct {
	mu    sync.Mutex
	kinds []string
}

func (f *fakeExpiredAlerts) AlertRecharge(kind string, _ uint, _ int, _ string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kinds = append(f.kinds, kind)
}

func (f *fakeExpiredAlerts) has(kind string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range f.kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// TestReconcileCancelsExpiredPendingParents 守住缺陷 37：即使超时取消消息丢失，
// 补偿扫描也必须用同一个关单入口把到期未付的父单取消，且不碰未到期 / 已付 / 已取消。
func TestReconcileCancelsExpiredPendingParents(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	store := gptgormstore.New(db, "expired-scope-secret")

	expired, _ := seedExpiredRechargeOrder(t, db, "ORD-EXPIRED", now.Add(-5*time.Minute), constants.OrderStatusPendingPayment)
	fresh, _ := seedExpiredRechargeOrder(t, db, "ORD-FRESH", now.Add(10*time.Minute), constants.OrderStatusPendingPayment)
	paid, _ := seedExpiredRechargeOrder(t, db, "ORD-PAID", now.Add(-5*time.Minute), constants.OrderStatusPaid)
	canceled, _ := seedExpiredRechargeOrder(t, db, "ORD-CANCELED", now.Add(-5*time.Minute), constants.OrderStatusCanceled)

	canceller := &fakeExpiredCanceller{}
	alerts := &fakeExpiredAlerts{}
	coord := &fakeExpiredCoordinator{}
	svc := NewReconcileService(ReconcileOptions{
		Store:          store,
		Coordinator:    coord,
		Alerts:         alerts,
		ExpiredOrders:  canceller,
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})

	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	called := canceller.snapshot()
	if len(called) != 1 || called[0] != expired.ID {
		t.Fatalf("canceled=%v, want only expired parent %d", called, expired.ID)
	}
	for _, other := range []uint{fresh.ID, paid.ID, canceled.ID} {
		for _, id := range called {
			if id == other {
				t.Fatalf("parent %d must not be canceled, called=%v", other, called)
			}
		}
	}
	if coord.alive != 1 {
		t.Fatalf("heartbeat writes=%d, want 1 after a full successful scan", coord.alive)
	}
	if alerts.has("expired_order_cancel_failed") {
		t.Fatalf("no failure expected, alerts=%v", alerts.kinds)
	}

	// 幂等：再扫一轮仍会再次尝试同一父单（关单实现本身幂等），不会产生新单或新状态。
	if err := svc.Reconcile(ctx, now.Add(time.Second)); err != nil {
		t.Fatalf("second reconcile failed: %v", err)
	}
	if got := canceller.snapshot(); len(got) != 2 || got[1] != expired.ID {
		t.Fatalf("second scan canceled=%v, want another idempotent attempt on %d", got, expired.ID)
	}
}

// TestReconcileExpiredCancelFailureDoesNotAbortRound 单项取消失败只告警：其它回收项
// 与心跳必须照常完成，下一轮再重试（取消是幂等的）。
func TestReconcileExpiredCancelFailureDoesNotAbortRound(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	store := gptgormstore.New(db, "expired-scope-secret")

	boom, _ := seedExpiredRechargeOrder(t, db, "ORD-BOOM", now.Add(-5*time.Minute), constants.OrderStatusPendingPayment)
	ok, _ := seedExpiredRechargeOrder(t, db, "ORD-OK", now.Add(-4*time.Minute), constants.OrderStatusPendingPayment)

	canceller := &fakeExpiredCanceller{failOn: map[uint]error{boom.ID: errors.New("order store locked")}}
	alerts := &fakeExpiredAlerts{}
	coord := &fakeExpiredCoordinator{}
	svc := NewReconcileService(ReconcileOptions{
		Store:          store,
		Coordinator:    coord,
		Alerts:         alerts,
		ExpiredOrders:  canceller,
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})

	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("single cancel failure must not abort the round: %v", err)
	}
	called := canceller.snapshot()
	if len(called) != 2 || called[0] != boom.ID || called[1] != ok.ID {
		t.Fatalf("canceled=%v, want both in id order", called)
	}
	if !alerts.has("expired_order_cancel_failed") {
		t.Fatalf("failure must be alerted, alerts=%v", alerts.kinds)
	}
	if coord.alive != 1 {
		t.Fatalf("heartbeat writes=%d, want 1", coord.alive)
	}
}

// TestReconcileSkipsExpiredStepWhenPortMissing 未装配端口时跳过该步骤且不报错：
// 单测 / 其它宿主可以只关心别的回收项。
func TestReconcileSkipsExpiredStepWhenPortMissing(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	store := gptgormstore.New(db, "expired-scope-secret")
	seedExpiredRechargeOrder(t, db, "ORD-NOPORT", now.Add(-5*time.Minute), constants.OrderStatusPendingPayment)

	coord := &fakeExpiredCoordinator{}
	svc := NewReconcileService(ReconcileOptions{
		Store:          store,
		Coordinator:    coord,
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})
	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("reconcile without expired port failed: %v", err)
	}
	if coord.alive != 1 {
		t.Fatalf("heartbeat writes=%d, want 1", coord.alive)
	}
}

// TestReconcileExpiredSweepSurvivesFullPageOfNotYetDue 守住分页推进（复审 N2）：
// 存储层粗筛会带回未到期行；当一整页 100 行全是"未到期"时，游标必须仍然推进，
// 否则后面的到期行永远扫不到（或直接死循环）。这里播种 100 条未到期 + 1 条到期，
// 断言只取消到期那一条且扫描能正常结束。
func TestReconcileExpiredSweepSurvivesFullPageOfNotYetDue(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	store := gptgormstore.New(db, "expired-scope-secret")

	for i := 0; i < reconcilePageSize; i++ {
		seedExpiredRechargeOrder(t, db, fmt.Sprintf("ORD-FUTURE-%03d", i), now.Add(time.Hour), constants.OrderStatusPendingPayment)
	}
	due, _ := seedExpiredRechargeOrder(t, db, "ORD-DUE-LAST", now.Add(-time.Minute), constants.OrderStatusPendingPayment)

	canceller := &fakeExpiredCanceller{}
	alerts := &fakeExpiredAlerts{}
	coord := &fakeExpiredCoordinator{}
	svc := NewReconcileService(ReconcileOptions{
		Store:          store,
		Coordinator:    coord,
		Alerts:         alerts,
		ExpiredOrders:  canceller,
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})

	done := make(chan error, 1)
	go func() { done <- svc.Reconcile(ctx, now) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reconcile failed: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("reconcile did not terminate: expired sweep cursor is not advancing")
	}

	called := canceller.snapshot()
	if len(called) != 1 || called[0] != due.ID {
		t.Fatalf("canceled=%v, want only the due parent %d (page of not-yet-due rows must be skipped, not block the rest)",
			called, due.ID)
	}
	if coord.alive != 1 {
		t.Fatalf("heartbeat writes=%d, want 1", coord.alive)
	}
}

// fakeExpiredAuthCapability 让销售闸门可判定"授权契约已就绪"，与本次扫描无关。
type fakeExpiredAuthCapability struct{ ready bool }

func (f fakeExpiredAuthCapability) AuthorizationContractReady() bool { return f.ready }

var _ gptcontract.AuthCapability = fakeExpiredAuthCapability{}

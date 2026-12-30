package application

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/crypto"
	"github.com/dujiao-next/internal/logger"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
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
		SaleSwitch:     saleSwitchOpen{},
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
			SaleSwitch:     saleSwitchOpen{},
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
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}, &gptdomain.Session{}, &orderdomain.Order{}, &orderdomain.OrderItem{}); err != nil {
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

type alertEntry struct {
	kind    string
	taskID  uint
	attempt int
	detail  string
}

type fakeExpiredAlerts struct {
	mu      sync.Mutex
	kinds   []string
	entries []alertEntry
}

func (f *fakeExpiredAlerts) AlertRecharge(kind string, taskID uint, attempt int, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kinds = append(f.kinds, kind)
	f.entries = append(f.entries, alertEntry{kind: kind, taskID: taskID, attempt: attempt, detail: detail})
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

func (f *fakeExpiredAlerts) entriesOf(kind string) []alertEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []alertEntry
	for _, e := range f.entries {
		if e.kind == kind {
			out = append(out, e)
		}
	}
	return out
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
		SaleSwitch:     saleSwitchOpen{},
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

// TestExpiredPendingOrderErasesSession 超时关闭成功后，绑定到该充值单的会话必须立即
// 擦除：密文清零、state=erased、erase_reason=order_cancelled。擦除是尽力而为的清理，
// 失败不阻断关单扫描；已终态会话幂等跳过。
func TestExpiredPendingOrderErasesSession(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	store := gptgormstore.New(db, "expired-scope-secret")

	expired, task := seedExpiredRechargeOrder(t, db, "ORD-ERASE", now.Add(-5*time.Minute), constants.OrderStatusPendingPayment)
	bound := seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant: "tenant-erase", refDigest: "digest-erase-bound", state: gptdomain.SessionAttached,
		expiresAt: now.Add(10 * time.Minute), orderID: task.ParentOrderID, keepCipher: true,
	})

	canceller := &fakeExpiredCanceller{}
	alerts := &fakeExpiredAlerts{}
	coord := &fakeExpiredCoordinator{}
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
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

	var got gptdomain.Session
	if err := db.First(&got, bound.ID).Error; err != nil {
		t.Fatalf("load erased session failed: %v", err)
	}
	if got.State != gptdomain.SessionErased {
		t.Fatalf("session state=%s, want erased", got.State)
	}
	if got.EraseReason != gptdomain.EraseReasonOrderCancelled {
		t.Fatalf("session erase_reason=%s, want %s", got.EraseReason, gptdomain.EraseReasonOrderCancelled)
	}
	if got.PayloadCiphertext != "" {
		t.Fatalf("session ciphertext must be cleared after erase")
	}
	if got.ErasedAt == nil {
		t.Fatalf("session erased_at must be recorded")
	}
	if alerts.has("session_erase_failed") {
		t.Fatalf("no erase failure expected, alerts=%v", alerts.kinds)
	}
	if coord.alive != 1 {
		t.Fatalf("heartbeat writes=%d, want 1", coord.alive)
	}

	// 兜底二次擦除（正常情况下 order 侧已擦，此处命中终态 no-op）：不得告警、不得覆盖原擦除原因。
	svc.eraseBoundSession(*task.ParentOrderID, gptdomain.EraseReasonRefunded)
	if alerts.has("session_erase_failed") {
		t.Fatalf("second erase no-op must not alert, alerts=%v", alerts.kinds)
	}
	var again gptdomain.Session
	if err := db.First(&again, bound.ID).Error; err != nil {
		t.Fatalf("reload session after second erase failed: %v", err)
	}
	if again.EraseReason != gptdomain.EraseReasonOrderCancelled {
		t.Fatalf("second no-op must keep original reason=%s, got %s", gptdomain.EraseReasonOrderCancelled, again.EraseReason)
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
		SaleSwitch:     saleSwitchOpen{},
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
		SaleSwitch:     saleSwitchOpen{},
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
		SaleSwitch:     saleSwitchOpen{},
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

type seedRechargeSessionSpec struct {
	tenant      string
	refDigest   string
	state       gptdomain.SessionState
	expiresAt   time.Time
	orderID     *uint
	eraseReason string
	keepCipher  bool
}

// seedRechargeSession 造一条充值会话行；keepCipher 为 true 时用与仓储同一密钥加密留
// 一份密文，否则落空密文（擦除 / 终态行的真实形态）。
func seedRechargeSession(t *testing.T, db *gorm.DB, spec seedRechargeSessionSpec) *gptdomain.Session {
	t.Helper()
	now := time.Now().UTC()
	session := &gptdomain.Session{
		TenantID:      spec.tenant,
		RefDigest:     spec.refDigest,
		BrowserDigest: "browser-" + spec.refDigest,
		EmailIndex:    "email-" + spec.refDigest,
		State:         spec.state,
		ExpiresAt:     spec.expiresAt,
		OrderID:       spec.orderID,
		EraseReason:   spec.eraseReason,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if spec.keepCipher {
		plain := `{"email":"buyer@example.com","account_id":"acct-9","access_token":"tok-secret","session_token":"sess-secret"}`
		ciphertext, err := crypto.Encrypt(crypto.DeriveKey("expired-scope-secret"), plain)
		if err != nil {
			t.Fatalf("encrypt session failed: %v", err)
		}
		session.PayloadCiphertext = ciphertext
	}
	if err := db.Create(session).Error; err != nil {
		t.Fatalf("seed session %s failed: %v", spec.refDigest, err)
	}
	return session
}

// sessionSweepStore 包装真实仓储，统计过期会话扫描次数并记录被扫出的会话 ID 集合，
// 供断言扫描口径（只扫 attached/consumed 且到期的行）。
type sessionSweepStore struct {
	gptcontract.Store
	mu        sync.Mutex
	listCalls int
	sweptIDs  []uint
}

func (f *sessionSweepStore) ListExpiredSessions(now time.Time, afterID uint, limit int) ([]*gptdomain.Session, error) {
	page, err := f.Store.ListExpiredSessions(now, afterID, limit)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	for _, s := range page {
		f.sweptIDs = append(f.sweptIDs, s.ID)
	}
	return page, nil
}

func (f *sessionSweepStore) snapshot() (int, []uint) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls, append([]uint(nil), f.sweptIDs...)
}

// TestReconcileErasesExpiredSessions TTL 到期回收：只把 attached/consumed 且到期的会话
// 密文清零并置 expired（erase_reason=expired）；未到期行密文保持；已 erased / 已 expired
// 终态行不被扫出、不被改写。回收只清密文与置状态，不推进履约任务状态、不退款、不放卡。
func TestReconcileErasesExpiredSessions(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	fresh := now.Add(10 * time.Minute)
	store := gptgormstore.New(db, "expired-scope-secret")

	expiredAttached := seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant: "tenant-sweep", refDigest: "digest-attached", state: gptdomain.SessionAttached,
		expiresAt: past, keepCipher: true,
	})
	expiredConsumed := seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant: "tenant-sweep", refDigest: "digest-consumed", state: gptdomain.SessionConsumed,
		expiresAt: past, keepCipher: true,
	})
	freshAttached := seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant: "tenant-sweep", refDigest: "digest-fresh", state: gptdomain.SessionAttached,
		expiresAt: fresh, keepCipher: true,
	})
	erased := seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant: "tenant-sweep", refDigest: "digest-erased", state: gptdomain.SessionErased,
		expiresAt: past, eraseReason: gptdomain.EraseReasonBuyerDestroyed,
	})
	alreadyExpired := seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant: "tenant-sweep", refDigest: "digest-expired", state: gptdomain.SessionExpired,
		expiresAt: past, eraseReason: gptdomain.EraseReasonExpired,
	})

	wrapped := &sessionSweepStore{Store: store}
	alerts := &fakeExpiredAlerts{}
	coord := &fakeExpiredCoordinator{}
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          wrapped,
		Coordinator:    coord,
		Alerts:         alerts,
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})

	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	loadSession := func(id uint) gptdomain.Session {
		var got gptdomain.Session
		if err := db.First(&got, id).Error; err != nil {
			t.Fatalf("load session %d failed: %v", id, err)
		}
		return got
	}

	// 两条到期会话：密文清零、state=expired、erase_reason=expired、erased_at 落库。
	for _, id := range []uint{expiredAttached.ID, expiredConsumed.ID} {
		got := loadSession(id)
		if got.State != gptdomain.SessionExpired {
			t.Fatalf("session %d state=%s, want expired", id, got.State)
		}
		if got.EraseReason != gptdomain.EraseReasonExpired {
			t.Fatalf("session %d erase_reason=%s, want expired", id, got.EraseReason)
		}
		if got.PayloadCiphertext != "" {
			t.Fatalf("session %d ciphertext must be cleared", id)
		}
		if got.ErasedAt == nil {
			t.Fatalf("session %d erased_at must be recorded", id)
		}
	}

	// 未到期：密文保持，状态不动。
	gotFresh := loadSession(freshAttached.ID)
	if gotFresh.State != gptdomain.SessionAttached {
		t.Fatalf("fresh session state=%s, want attached", gotFresh.State)
	}
	if gotFresh.PayloadCiphertext == "" || gotFresh.PayloadCiphertext != freshAttached.PayloadCiphertext {
		t.Fatalf("fresh session ciphertext must be preserved")
	}
	if gotFresh.EraseReason != "" {
		t.Fatalf("fresh session erase_reason=%s, want empty", gotFresh.EraseReason)
	}

	// 已 erased：终态不被扫出、不被改写。
	gotErased := loadSession(erased.ID)
	if gotErased.State != gptdomain.SessionErased || gotErased.EraseReason != gptdomain.EraseReasonBuyerDestroyed {
		t.Fatalf("erased session mutated: %+v", gotErased)
	}
	// 已 expired：终态不被二次改写。
	gotExpired := loadSession(alreadyExpired.ID)
	if gotExpired.State != gptdomain.SessionExpired || gotExpired.EraseReason != gptdomain.EraseReasonExpired {
		t.Fatalf("already-expired session mutated: %+v", gotExpired)
	}

	// 扫描集合只含两条到期行，按主键升序。
	listCalls, swept := wrapped.snapshot()
	if listCalls == 0 {
		t.Fatal("ListExpiredSessions was never called")
	}
	if len(swept) != 2 || swept[0] != expiredAttached.ID || swept[1] != expiredConsumed.ID {
		t.Fatalf("swept=%v, want [%d %d]", swept, expiredAttached.ID, expiredConsumed.ID)
	}
	if alerts.has("session_erase_failed") {
		t.Fatalf("no failure expected, alerts=%v", alerts.kinds)
	}
	if coord.alive != 1 {
		t.Fatalf("heartbeat writes=%d, want 1", coord.alive)
	}
}

// TestReconcileSkipsErasedSessions 已擦除 / 已到期终态行不在过期扫描集合内：
// 即使 expires_at 已过，ListExpiredSessions 也不得返回，回收不触碰这些行。
func TestReconcileSkipsErasedSessions(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	store := gptgormstore.New(db, "expired-scope-secret")

	due := seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant: "tenant-skip", refDigest: "digest-due", state: gptdomain.SessionAttached,
		expiresAt: past, keepCipher: true,
	})
	seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant: "tenant-skip", refDigest: "digest-erased", state: gptdomain.SessionErased,
		expiresAt: past, eraseReason: gptdomain.EraseReasonBuyerDestroyed,
	})
	seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant: "tenant-skip", refDigest: "digest-expired", state: gptdomain.SessionExpired,
		expiresAt: past, eraseReason: gptdomain.EraseReasonExpired,
	})

	wrapped := &sessionSweepStore{Store: store}
	coord := &fakeExpiredCoordinator{}
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          wrapped,
		Coordinator:    coord,
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})
	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	listCalls, swept := wrapped.snapshot()
	if listCalls == 0 {
		t.Fatal("ListExpiredSessions was never called")
	}
	if len(swept) != 1 || swept[0] != due.ID {
		t.Fatalf("swept=%v, want only due session %d", swept, due.ID)
	}
}

// recordingSubmitCoordinator 记录补偿扫描发出的建单投递任务 ID。
type recordingSubmitCoordinator struct {
	mu        sync.Mutex
	submitIDs []uint
}

func (f *recordingSubmitCoordinator) EnqueueSubmit(id uint, _ int, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitIDs = append(f.submitIDs, id)
	return nil
}
func (f *recordingSubmitCoordinator) EnqueueQuery(uint, int, time.Duration) error { return nil }
func (f *recordingSubmitCoordinator) EnqueueReconcile() error                     { return nil }
func (f *recordingSubmitCoordinator) SubmissionAllowed() bool                     { return true }
func (f *recordingSubmitCoordinator) TakeMerchantSlot(context.Context, string) (bool, error) {
	return true, nil
}
func (f *recordingSubmitCoordinator) ReleaseMerchantSlot(context.Context) {}
func (f *recordingSubmitCoordinator) MarkAlive(context.Context) error     { return nil }
func (f *recordingSubmitCoordinator) LastAlive(context.Context) (time.Time, error) {
	return time.Now().UTC(), nil
}
func (f *recordingSubmitCoordinator) QueueEnabled() bool { return true }
func (f *recordingSubmitCoordinator) RateLimiterAvailable(context.Context) (bool, error) {
	return true, nil
}

func (f *recordingSubmitCoordinator) submitted() []uint {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uint(nil), f.submitIDs...)
}

// TestReconcileResendsSessionBoundQueuedTask 守住 I1：付款后入队失败而留在 queued 的
// 会话链路任务（无 legacy grant 三字段），补偿扫描 ListDueQueued 仍能列出并补发建单投递。
func TestReconcileResendsSessionBoundQueuedTask(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := setupExpiredOrdersDB(t)
	store := gptgormstore.New(db, "expired-scope-secret")

	parentID := uint(4401)
	seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant:     "main.example.test",
		refDigest:  "digest-sess-resend",
		state:      gptdomain.SessionAttached,
		expiresAt:  now.Add(20 * time.Minute),
		orderID:    &parentID,
		keepCipher: true,
	})

	task := &gptdomain.Task{
		TenantID:      "main.example.test",
		ParentOrderID: &parentID,
		ChildOrderID:  4402,
		RequestKey:    "RK-RESEND-1",
		Status:        gptdomain.StatusQueued,
		AttemptNo:     0,
		Version:       0,
		BrowserDigest: "digest-A",
		Contact:       "buyer@example.com",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task: %v", err)
	}

	coord := &recordingSubmitCoordinator{}
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          store,
		Coordinator:    coord,
		Alerts:         &fakeExpiredAlerts{},
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})
	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	got := coord.submitted()
	for _, id := range got {
		if id == task.ID {
			return
		}
	}
	t.Fatalf("补偿扫描必须补发会话链路 queued 任务, submitted=%v task=%d", got, task.ID)
}

// recordingReconcileMerchant 记录上游 Create 调用次数；T13 路径下不应发生外呼。
type recordingReconcileMerchant struct {
	mu      sync.Mutex
	createN int
}

func (m *recordingReconcileMerchant) Create(_ context.Context, _ gptcontract.CreateInput) (gptcontract.Accepted, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createN++
	return gptcontract.Accepted{}, errors.New("must not reach upstream")
}

func (m *recordingReconcileMerchant) Query(_ context.Context, _ []string) ([]gptcontract.Result, error) {
	return nil, nil
}

func (m *recordingReconcileMerchant) creates() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createN
}

// TestExpiredSubmittingNeverReplays 租约过期的 submitting 任务经两轮补偿扫描：只冻结转人工，
// 不二次外呼、不重新入队、不退款、不放卡；绑定会话密文清零（erase_reason=manual_review）。
func TestExpiredSubmittingNeverReplays(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := setupExpiredOrdersDB(t)
	store := gptgormstore.New(db, "expired-scope-secret")

	parentID, childID := uint(4501), uint(5501)
	seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant:     "main.example.test",
		refDigest:  "digest-sess-expired-submitting",
		state:      gptdomain.SessionAttached,
		expiresAt:  now.Add(20 * time.Minute),
		orderID:    &parentID,
		keepCipher: true,
	})

	lease := now.Add(-time.Minute)
	task := &gptdomain.Task{
		TenantID:      "main.example.test",
		ParentOrderID: &parentID,
		ChildOrderID:  childID,
		RequestKey:    "RK-EXP-SUB-1",
		Status:        gptdomain.StatusSubmitting,
		AttemptNo:     0,
		Version:       0,
		BrowserDigest: "digest-A",
		Contact:       "buyer@example.com",
		NextActionAt:  &lease,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task: %v", err)
	}
	receipt := &gptdomain.Receipt{
		Provider:           "epay",
		MerchantAccount:    "merchant-001",
		ChannelTradeNo:     "trade-4501",
		FulfillmentOrderID: &parentID,
		Amount:             money.FromDecimal(decimal.NewFromInt(100)),
		Currency:           "CNY",
		Disposition:        gptdomain.ReceiptDispositionAttributed,
		EvidenceSource:     "callback",
	}
	if err := store.CreateReceipt(receipt); err != nil {
		t.Fatalf("seed receipt: %v", err)
	}

	merchant := &recordingReconcileMerchant{}
	coord := &recordingSubmitCoordinator{}
	submit := NewSubmitService(SubmitOptions{
		Store:    store,
		Merchant: merchant,
		Gate:     coord,
		Alerts:   &fakeExpiredAlerts{},
		Secret:   "expired-scope-secret",
	})
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          store,
		Submitter:      submit,
		Coordinator:    coord,
		Alerts:         &fakeExpiredAlerts{},
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})

	for round := 0; round < 2; round++ {
		if err := svc.Reconcile(ctx, now); err != nil {
			t.Fatalf("reconcile round %d failed: %v", round, err)
		}
	}

	var reloaded gptdomain.Task
	if err := db.First(&reloaded, task.ID).Error; err != nil {
		t.Fatalf("reload task: %v", err)
	}
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if reloaded.FrozenReason != UnknownOutcomeReason {
		t.Fatalf("frozen_reason=%q, want %q", reloaded.FrozenReason, UnknownOutcomeReason)
	}
	if merchant.creates() != 0 {
		t.Fatalf("租约过期不得重发建单, Create calls=%d", merchant.creates())
	}
	for _, id := range coord.submitted() {
		if id == task.ID {
			t.Fatalf("过期 submitting 不得重新入队建单, submitted=%v", coord.submitted())
		}
	}

	var receiptN int64
	db.Model(&gptdomain.Receipt{}).Count(&receiptN)
	if receiptN != 1 {
		t.Fatalf("receipts=%d, want 1", receiptN)
	}
	var refundN int64
	db.Model(&gptdomain.Task{}).Where("status = ?", gptdomain.StatusRefundPending).Count(&refundN)
	if refundN != 0 {
		t.Fatalf("refund_pending tasks=%d, want 0", refundN)
	}

	var erased gptdomain.Session
	if err := db.Where("order_id = ?", parentID).First(&erased).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if erased.PayloadCiphertext != "" {
		t.Fatalf("结局不明必须清零会话密文, payload=%q", erased.PayloadCiphertext)
	}
	if erased.EraseReason != gptdomain.EraseReasonManualReview {
		t.Fatalf("erase_reason=%q, want %q", erased.EraseReason, gptdomain.EraseReasonManualReview)
	}
}

// recordingSessionSource 记录擦除调用并把密文写回真实仓储，用于断言租约回收走 Sessions 端口
// 擦除分支（而非 store 回退分支）。
type recordingSessionSource struct {
	mu      sync.Mutex
	erased  []uint
	reasons []string
	db      *gorm.DB
	secret  string
}

func (f *recordingSessionSource) LoadForSubmit(_ context.Context, _ uint) (gptcontract.Credential, uint, error) {
	return gptcontract.Credential{}, 0, nil
}

func (f *recordingSessionSource) EraseAfterSubmit(_ context.Context, sessionID uint, reason string) error {
	f.mu.Lock()
	f.erased = append(f.erased, sessionID)
	f.reasons = append(f.reasons, reason)
	f.mu.Unlock()
	_, err := gptgormstore.New(f.db, f.secret).EraseSession(sessionID, reason, time.Now().UTC())
	return err
}

func (f *recordingSessionSource) snapshot() ([]uint, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uint(nil), f.erased...), append([]string(nil), f.reasons...)
}

// TestExpiredSubmittingErasesViaSessionPort 租约过期的 submitting 在已装配 Sessions 端口时，
// 擦除必须走 EraseAfterSubmit 端口分支（记录调用 + 密文清零），不能只靠 store 回退。
func TestExpiredSubmittingErasesViaSessionPort(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := setupExpiredOrdersDB(t)
	store := gptgormstore.New(db, "expired-scope-secret")

	parentID, childID := uint(4511), uint(5511)
	session := seedRechargeSession(t, db, seedRechargeSessionSpec{
		tenant:     "main.example.test",
		refDigest:  "digest-sess-expired-port",
		state:      gptdomain.SessionAttached,
		expiresAt:  now.Add(20 * time.Minute),
		orderID:    &parentID,
		keepCipher: true,
	})

	lease := now.Add(-time.Minute)
	task := &gptdomain.Task{
		TenantID:      "main.example.test",
		ParentOrderID: &parentID,
		ChildOrderID:  childID,
		RequestKey:    "RK-EXP-PORT-1",
		Status:        gptdomain.StatusSubmitting,
		AttemptNo:     0,
		Version:       0,
		BrowserDigest: "digest-A",
		Contact:       "buyer@example.com",
		NextActionAt:  &lease,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task: %v", err)
	}
	receipt := &gptdomain.Receipt{
		Provider:           "epay",
		MerchantAccount:    "merchant-001",
		ChannelTradeNo:     "trade-4511",
		FulfillmentOrderID: &parentID,
		Amount:             money.FromDecimal(decimal.NewFromInt(100)),
		Currency:           "CNY",
		Disposition:        gptdomain.ReceiptDispositionAttributed,
		EvidenceSource:     "callback",
	}
	if err := store.CreateReceipt(receipt); err != nil {
		t.Fatalf("seed receipt: %v", err)
	}

	source := &recordingSessionSource{db: db, secret: "expired-scope-secret"}
	merchant := &recordingReconcileMerchant{}
	coord := &recordingSubmitCoordinator{}
	submit := NewSubmitService(SubmitOptions{
		Store:    store,
		Merchant: merchant,
		Gate:     coord,
		Alerts:   &fakeExpiredAlerts{},
		Sessions: source,
		Secret:   "expired-scope-secret",
	})
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          store,
		Submitter:      submit,
		Coordinator:    coord,
		Alerts:         &fakeExpiredAlerts{},
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})

	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	var reloaded gptdomain.Task
	if err := db.First(&reloaded, task.ID).Error; err != nil {
		t.Fatalf("reload task: %v", err)
	}
	if reloaded.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", reloaded.Status)
	}
	if merchant.creates() != 0 {
		t.Fatalf("租约过期不得重发建单, Create calls=%d", merchant.creates())
	}

	erased, reasons := source.snapshot()
	if len(erased) != 1 || erased[0] != session.ID {
		t.Fatalf("EraseAfterSubmit calls=%v, want [%d]", erased, session.ID)
	}
	if reasons[0] != gptdomain.EraseReasonManualReview {
		t.Fatalf("erase reason=%q, want %q", reasons[0], gptdomain.EraseReasonManualReview)
	}

	var erasedRow gptdomain.Session
	if err := db.Where("order_id = ?", parentID).First(&erasedRow).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if erasedRow.PayloadCiphertext != "" {
		t.Fatalf("结局不明必须清零会话密文, payload=%q", erasedRow.PayloadCiphertext)
	}
	if erasedRow.EraseReason != gptdomain.EraseReasonManualReview {
		t.Fatalf("erase_reason=%q, want %q", erasedRow.EraseReason, gptdomain.EraseReasonManualReview)
	}
}

// seedPaidAwaitingAuth 造一条已付款父单 + 指定状态的任务；paidAt 落在父单不可变 paid_at，
// 任务 updatedAt 单独给出（模拟后台查看 / 事件写入刚刷新过 updated_at）。
func seedPaidAwaitingAuth(t *testing.T, db *gorm.DB, no string, paidAt time.Time, status gptdomain.Status, updatedAt time.Time) (*orderdomain.Order, *gptdomain.Task) {
	t.Helper()
	order := &orderdomain.Order{
		OrderNo:     no,
		Status:      constants.OrderStatusPaid,
		Currency:    "CNY",
		BizType:     constants.FulfillmentTypeGPTRecharge,
		TotalAmount: money.FromDecimal(decimal.NewFromInt(128)),
		PaidAt:      &paidAt,
		CreatedAt:   paidAt,
		UpdatedAt:   paidAt,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("seed order %s failed: %v", no, err)
	}
	task := &gptdomain.Task{
		TenantID:      "tenant-overdue",
		ParentOrderID: &order.ID,
		ChildOrderID:  order.ID + 900001,
		RequestKey:    fmt.Sprintf("RK-%s", no),
		Status:        status,
		BrowserDigest: "digest-overdue",
		CreatedAt:     paidAt,
		UpdatedAt:     updatedAt,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task for %s failed: %v", no, err)
	}
	return order, task
}

var overdueHoursRe = regexp.MustCompile(`overdue_hours=([0-9]+(?:\.[0-9]+)?)`)

func parseOverdueHours(t *testing.T, detail string) float64 {
	t.Helper()
	m := overdueHoursRe.FindStringSubmatch(detail)
	if m == nil {
		t.Fatalf("detail=%q missing overdue_hours", detail)
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		t.Fatalf("parse overdue_hours: %v", err)
	}
	return v
}

// TestOverdueAwaitingAuthUsesPaidAtNotUpdatedAt 守住 F07：满 3 小时的判定只认父单不可变
// paid_at，不认任务 updated_at（后台查看 / 事件写入都会刷新 updated_at）；待办与告警只覆盖
// awaiting_auth，已入队的单不在此列。
func TestOverdueAwaitingAuthUsesPaidAtNotUpdatedAt(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	store := gptgormstore.New(db, "overdue-scope-secret")

	overdueAt := now.Add(-3*time.Hour - time.Minute)
	overdueOrder, overdueTask := seedPaidAwaitingAuth(t, db, "ORD-OVERDUE", overdueAt, gptdomain.StatusAwaitingAuth, now)
	_, freshTask := seedPaidAwaitingAuth(t, db, "ORD-FRESH", now.Add(-10*time.Minute), gptdomain.StatusAwaitingAuth, now)
	_, queuedTask := seedPaidAwaitingAuth(t, db, "ORD-QUEUED", now.Add(-4*time.Hour), gptdomain.StatusQueued, now)

	alerts := &fakeExpiredAlerts{}
	coord := &fakeExpiredCoordinator{}
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          store,
		Coordinator:    coord,
		Alerts:         alerts,
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})

	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	overdue := alerts.entriesOf("awaiting_auth_overdue")
	if len(overdue) != 1 {
		t.Fatalf("overdue alerts=%v, want exactly 1; all kinds=%v", overdue, alerts.kinds)
	}
	entry := overdue[0]
	if entry.taskID != overdueTask.ID {
		t.Fatalf("alert task=%d, want %d", entry.taskID, overdueTask.ID)
	}
	// 受控字段：只带 order_id / paid_at / overdue_hours，不带凭据或上游自由文本。
	if !strings.Contains(entry.detail, fmt.Sprintf("order_id=%d", overdueOrder.ID)) {
		t.Fatalf("alert detail=%q, missing order_id", entry.detail)
	}
	if !strings.Contains(entry.detail, "paid_at=") {
		t.Fatalf("alert detail=%q, missing paid_at", entry.detail)
	}
	if hours := parseOverdueHours(t, entry.detail); hours < 3 {
		t.Fatalf("overdue_hours=%.2f, want >= 3", hours)
	}
	for _, other := range []uint{freshTask.ID, queuedTask.ID} {
		for _, e := range alerts.entriesOf("awaiting_auth_overdue") {
			if e.taskID == other {
				t.Fatalf("task %d must not be reported overdue, entry=%+v", other, e)
			}
		}
	}
}

// TestFreshAwaitingAuthNotOverdue 付款未满 3 小时的 awaiting_auth 单不产生待办 / 告警。
func TestFreshAwaitingAuthNotOverdue(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	store := gptgormstore.New(db, "overdue-scope-secret")
	seedPaidAwaitingAuth(t, db, "ORD-FRESH", now.Add(-10*time.Minute), gptdomain.StatusAwaitingAuth, now)

	alerts := &fakeExpiredAlerts{}
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          store,
		Coordinator:    &fakeExpiredCoordinator{},
		Alerts:         alerts,
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})

	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	if got := alerts.entriesOf("awaiting_auth_overdue"); len(got) != 0 {
		t.Fatalf("fresh task must not be overdue: %+v", got)
	}
}

// TestOverdueDoesNotChangeTaskState 满 3 小时只生成待办 / 告警：任务状态仍 awaiting_auth、
// 冻结原因仍为空，也不追加状态迁移事件；不冻结、不释放、不换卡、不退款。
func TestOverdueDoesNotChangeTaskState(t *testing.T) {
	ctx := context.Background()
	db := setupExpiredOrdersDB(t)
	now := time.Now().UTC()
	store := gptgormstore.New(db, "overdue-scope-secret")
	_, task := seedPaidAwaitingAuth(t, db, "ORD-STATE", now.Add(-3*time.Hour-time.Minute), gptdomain.StatusAwaitingAuth, now)

	var eventsBefore int64
	db.Model(&gptdomain.Event{}).Where("task_id = ?", task.ID).Count(&eventsBefore)

	alerts := &fakeExpiredAlerts{}
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          store,
		Coordinator:    &fakeExpiredCoordinator{},
		Alerts:         alerts,
		AuthCapability: fakeExpiredAuthCapability{ready: true},
	})

	if err := svc.Reconcile(ctx, now); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	reloaded, err := store.GetTaskByID(task.ID)
	if err != nil || reloaded == nil {
		t.Fatalf("reload task: %v", err)
	}
	if reloaded.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("status=%s, must stay awaiting_auth", reloaded.Status)
	}
	if reloaded.FrozenReason != "" {
		t.Fatalf("frozen_reason=%q, must stay empty", reloaded.FrozenReason)
	}
	var eventsAfter int64
	db.Model(&gptdomain.Event{}).Where("task_id = ?", task.ID).Count(&eventsAfter)
	if eventsAfter != eventsBefore {
		t.Fatalf("events=%d, want no new state-migration event (before=%d)", eventsAfter, eventsBefore)
	}
}

// ---------- T20 熔断：原子计数 / fail-closed / 人工恢复 ----------

// fakeBreakerStore 熔断状态的内存替身：与生产 Mutate 同一端口形状，串行化读改写，
// 用于单元层验证计数语义；真实数据库原子性由 gormstore 事务行锁保证。
type fakeBreakerStore struct {
	mu            sync.Mutex
	row           jsonmap.JSON
	getErr        error
	mutateErr     error
	mutateGate    chan struct{} // 非 nil：Mutate 调用 fn 前阻塞，用于并发交错
	mutateEntered chan struct{} // 非 nil：进入 Mutate 临界区时关闭
	gateConsumed  bool
	mutateCalls   int
}

func (f *fakeBreakerStore) GetByKey(_ string) (jsonmap.JSON, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.row == nil {
		return nil, nil
	}
	return jsonmap.JSON(f.row), nil
}

func (f *fakeBreakerStore) Mutate(_ string, fn func(current jsonmap.JSON, found bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	// 调用计数也在锁内：并发用例下这段替身本身必须无数据竞争，
	// 否则 `go test -race` 会把「替身没锁」误报成生产熔断有竞态。
	f.mu.Lock()
	f.mutateCalls++
	f.mu.Unlock()
	if f.mutateGate != nil && !f.gateConsumed {
		f.gateConsumed = true
		if f.mutateEntered != nil {
			close(f.mutateEntered)
		}
		<-f.mutateGate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mutateErr != nil {
		return nil, f.mutateErr
	}
	current := f.row
	next, err := fn(current, current != nil)
	if err != nil {
		return nil, err
	}
	f.row = next
	return next, nil
}

// seededBreakerStore 返回带合法默认行的内存替身；生产行由部署迁移一次性种下。
func seededBreakerStore() *fakeBreakerStore {
	return &fakeBreakerStore{row: defaultBreakerState().toJSON()}
}

func validBreakerStreak() jsonmap.JSON {
	return jsonmap.JSON{
		gptcontract.Signal40022:         0,
		gptcontract.Signal40012:         0,
		gptcontract.SignalUpstream5xx:   0,
		gptcontract.SignalThrottle42902: 0,
	}
}

func breakerTestAlerts() *fakeExpiredAlerts {
	return &fakeExpiredAlerts{}
}

// TestBreakerCountsAreAtomicUnderConcurrency：并发 5 次 40022 必须全部计入，
// 不能因为并发丢计数而点不亮熔断。
func TestBreakerCountsAreAtomicUnderConcurrency(t *testing.T) {
	store := seededBreakerStore()
	b := NewBreaker(store, nil, nil)

	var wg sync.WaitGroup
	for i := 0; i < breakerStreakThreshold; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = b.Trip(gptcontract.Signal40022)
		}()
	}
	wg.Wait()

	view, err := b.Status()
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if view.Streak[gptcontract.Signal40022] != breakerStreakThreshold {
		t.Fatalf("streak=%d, want %d", view.Streak[gptcontract.Signal40022], breakerStreakThreshold)
	}
	if !view.Open {
		t.Fatal("breaker must be open after threshold trips")
	}
}

// TestBreakerStaysOpenUntilAdminRecovery：分类计数、互不清零、42902 独立阈值、
// 受理成功才清零、迟到成功不解闸、人工恢复留痕。
func TestBreakerStaysOpenUntilAdminRecovery(t *testing.T) {
	ctx := context.Background()

	t.Run("fourth_trip_does_not_open", func(t *testing.T) {
		store := seededBreakerStore()
		b := NewBreaker(store, nil, nil)
		for i := 0; i < breakerStreakThreshold-1; i++ {
			_ = b.Trip(gptcontract.Signal40022)
		}
		view, _ := b.Status()
		if view.Open {
			t.Fatal("4th trip must not open breaker")
		}
		if view.Streak[gptcontract.Signal40022] != 4 {
			t.Fatalf("streak=%d, want 4", view.Streak[gptcontract.Signal40022])
		}
		_ = b.Trip(gptcontract.Signal40022)
		view, _ = b.Status()
		if !view.Open || view.Streak[gptcontract.Signal40022] != 5 {
			t.Fatalf("5th trip must open: %#v", view)
		}
		if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerOpen) {
			t.Fatalf("Open()=%v, want ErrSaleBreakerOpen", err)
		}
	})

	t.Run("other_signal_does_not_clear_streak", func(t *testing.T) {
		store := seededBreakerStore()
		b := NewBreaker(store, nil, nil)
		_ = b.Trip(gptcontract.Signal40022)
		_ = b.Trip(gptcontract.Signal40022)
		_ = b.Trip(gptcontract.Signal40022)
		_ = b.Trip(gptcontract.Signal40012)
		_ = b.Trip(gptcontract.Signal40012)
		_ = b.Trip(gptcontract.SignalUpstream5xx)
		_ = b.Trip(gptcontract.SignalUpstream5xx)
		view, _ := b.Status()
		if view.Streak[gptcontract.Signal40022] != 3 {
			t.Fatalf("40022 streak=%d, other signals must not clear it", view.Streak[gptcontract.Signal40022])
		}
		if view.Streak[gptcontract.Signal40012] != 2 || view.Streak[gptcontract.SignalUpstream5xx] != 2 {
			t.Fatalf("other streaks wrong: %#v", view.Streak)
		}
		if view.Open {
			t.Fatal("no signal reached threshold, must stay closed")
		}
	})

	t.Run("single_42902_only_alerts_third_trips", func(t *testing.T) {
		store := seededBreakerStore()
		alerts := breakerTestAlerts()
		b := NewBreaker(store, alerts, nil)
		_ = b.Trip(gptcontract.SignalThrottle42902)
		view, _ := b.Status()
		if view.Open {
			t.Fatal("single 42902 must not open breaker")
		}
		if view.Streak[gptcontract.SignalThrottle42902] != 1 {
			t.Fatalf("throttle streak=%d", view.Streak[gptcontract.SignalThrottle42902])
		}
		if !alerts.has(alertThrottle42902) {
			t.Fatal("single 42902 must raise a dedicated alert")
		}
		_ = b.Trip(gptcontract.SignalThrottle42902)
		_ = b.Trip(gptcontract.SignalThrottle42902)
		view, _ = b.Status()
		if !view.Open || view.Streak[gptcontract.SignalThrottle42902] != 3 {
			t.Fatalf("3rd consecutive 42902 must trip immediately: %#v", view)
		}
		if !alerts.has(alertBreakerTripped) {
			t.Fatal("tripped breaker must raise breaker_tripped alert")
		}
	})

	t.Run("accepted_success_clears_all_streaks", func(t *testing.T) {
		store := seededBreakerStore()
		b := NewBreaker(store, nil, nil)
		for i := 0; i < breakerStreakThreshold-1; i++ {
			_ = b.Trip(gptcontract.Signal40022)
		}
		_ = b.ClearAllStreaks()
		_ = b.Trip(gptcontract.Signal40022)
		view, _ := b.Status()
		if view.Streak[gptcontract.Signal40022] != 1 || view.Open {
			t.Fatalf("accepted success must reset streak: %#v", view)
		}
	})

	t.Run("late_success_does_not_close_open", func(t *testing.T) {
		store := seededBreakerStore()
		b := NewBreaker(store, nil, nil)
		for i := 0; i < breakerStreakThreshold; i++ {
			_ = b.Trip(gptcontract.Signal40022)
		}
		_ = b.ClearAllStreaks()
		view, _ := b.Status()
		if !view.Open {
			t.Fatal("clearing streaks after open must not close the breaker")
		}
		if view.Streak[gptcontract.Signal40022] != 0 {
			t.Fatalf("streak cleared but open retained: %#v", view)
		}
	})

	t.Run("recover_clears_state_and_records_operator", func(t *testing.T) {
		store := seededBreakerStore()
		b := NewBreaker(store, nil, nil)
		for i := 0; i < breakerStreakThreshold; i++ {
			_ = b.Trip(gptcontract.Signal40012)
		}
		recovered, err := b.Recover(7, "上游已恢复，复核通过")
		if err != nil {
			t.Fatalf("recover: %v", err)
		}
		if recovered.Open {
			t.Fatal("recovered breaker must be closed")
		}
		for signal, n := range recovered.Streak {
			if n != 0 {
				t.Fatalf("streak[%s]=%d, must be cleared", signal, n)
			}
		}
		if recovered.RecoveredBy != "admin:7" {
			t.Fatalf("recovered_by=%q", recovered.RecoveredBy)
		}
		if recovered.RecoverReason != "上游已恢复，复核通过" {
			t.Fatalf("recover_reason=%q", recovered.RecoverReason)
		}
		if recovered.RecoveredAt == "" || recovered.OpenedAt == "" {
			t.Fatalf("timestamps must persist: %#v", recovered)
		}
		// 恢复后新实例仍读到关闭态（无内存态依赖）。
		fresh := NewBreaker(store, nil, nil)
		if err := fresh.Open(ctx); err != nil {
			t.Fatalf("recovered breaker must allow sale: %v", err)
		}
	})
}

// TestBreakerFiveGateway5xxFailuresOpenBreaker：评审 B08 回归——经失败分类与
// 真实 Breaker，HTML 502、空体 503、截断 502、正常 JSON 503、矛盾码 503 五类网关
// 故障都归 upstream_5xx，第五次后持久停售；未收到 HTTP 响应的传输故障不计熔断。
func TestBreakerFiveGateway5xxFailuresOpenBreaker(t *testing.T) {
	ctx := context.Background()
	gatewayFailures := []*gptcontract.MerchantFailure{
		{Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonInvalidJSON, HTTPStatus: 502},
		{Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonInvalidJSON, HTTPStatus: 503},
		{Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonInvalidJSON, HTTPStatus: 502},
		{Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonNon2xx, HTTPStatus: 503},
		{Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonNon2xx, HTTPStatus: 503, Code: 40022},
	}

	store := seededBreakerStore()
	b := NewBreaker(store, nil, nil)
	for i, failure := range gatewayFailures {
		signal := BreakerSignalFromFailure(failure)
		if signal != gptcontract.SignalUpstream5xx {
			t.Fatalf("failure %d signal=%q, want upstream_5xx", i+1, signal)
		}
		if err := b.Trip(signal); err != nil {
			t.Fatalf("trip %d: %v", i+1, err)
		}
		view, err := b.Status()
		if err != nil {
			t.Fatalf("status %d: %v", i+1, err)
		}
		if i < breakerStreakThreshold-1 {
			if view.Open {
				t.Fatalf("failure %d must not open breaker yet", i+1)
			}
		} else if !view.Open {
			t.Fatal("fifth gateway 5xx must open breaker")
		}
	}
	if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerOpen) {
		t.Fatalf("Open()=%v, want ErrSaleBreakerOpen", err)
	}

	// 传输故障（无 HTTP 响应，HTTPStatus=0）不计任何熔断信号。
	transport := &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonTransport, HTTPStatus: 0,
	}
	if signal := BreakerSignalFromFailure(transport); signal != "" {
		t.Fatalf("transport failure signal=%q, want empty", signal)
	}
}

// TestBreakerFailClosedOnReadError：读取错误 / 损坏状态 / 缺行一律 fail-closed，
// 不得把损坏态或缺行当未熔断放行；Open 只读，缺行不得被初始化写覆盖。
func TestBreakerFailClosedOnReadError(t *testing.T) {
	ctx := context.Background()

	t.Run("read_error_is_unavailable", func(t *testing.T) {
		store := &fakeBreakerStore{getErr: errors.New("db down")}
		alerts := breakerTestAlerts()
		b := NewBreaker(store, alerts, nil)
		err := b.Open(ctx)
		if !errors.Is(err, ErrSaleBreakerUnavailable) {
			t.Fatalf("Open()=%v, want ErrSaleBreakerUnavailable", err)
		}
		if !alerts.has(alertBreakerUnavailable) {
			t.Fatal("unavailable breaker must alert breaker_unavailable")
		}
	})

	t.Run("corrupt_state_is_unavailable", func(t *testing.T) {
		store := &fakeBreakerStore{row: jsonmap.JSON{"open": "yes", "streak": "not-an-object"}}
		b := NewBreaker(store, nil, nil)
		err := b.Open(ctx)
		if !errors.Is(err, ErrSaleBreakerUnavailable) {
			t.Fatalf("corrupt state Open()=%v, want ErrSaleBreakerUnavailable", err)
		}
		if _, err := b.Status(); !errors.Is(err, ErrSaleBreakerUnavailable) {
			t.Fatalf("corrupt status=%v, want ErrSaleBreakerUnavailable", err)
		}
	})

	t.Run("missing_row_is_unavailable_without_write", func(t *testing.T) {
		store := &fakeBreakerStore{}
		b := NewBreaker(store, nil, nil)
		if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
			t.Fatalf("missing row Open()=%v, want ErrSaleBreakerUnavailable", err)
		}
		if store.row != nil {
			t.Fatal("missing row must not be initialized by Open")
		}
	})
}

// TestBreakerSurvivesRestart：熔断状态持久化在 settings，新实例（无内存态）
// 必须仍读到 open。
func TestBreakerSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	store := seededBreakerStore()
	b := NewBreaker(store, nil, nil)
	for i := 0; i < breakerStreakThreshold; i++ {
		_ = b.Trip(gptcontract.Signal40022)
	}

	fresh := NewBreaker(store, nil, nil)
	if err := fresh.Open(ctx); !errors.Is(err, ErrSaleBreakerOpen) {
		t.Fatalf("restarted breaker Open()=%v, want ErrSaleBreakerOpen", err)
	}
	view, err := fresh.Status()
	if err != nil || !view.Open {
		t.Fatalf("restarted status=%#v err=%v", view, err)
	}
}

// TestBreakerSeedOpenStopsSaleUntilAuthorizedRecover：新库迁移播种为默认停售
// （open=true），未受权恢复前 Open 拒绝；Recover(adminID, reason) 后才可售，并写恢复留痕。
func TestBreakerSeedOpenStopsSaleUntilAuthorizedRecover(t *testing.T) {
	ctx := context.Background()
	seedRow := jsonmap.JSON{
		"open":      true,
		"opened_at": "deploy_seed",
		"streak": jsonmap.JSON{
			gptcontract.Signal40022:         0,
			gptcontract.Signal40012:         0,
			gptcontract.SignalUpstream5xx:   0,
			gptcontract.SignalThrottle42902: 0,
		},
	}
	store := &fakeBreakerStore{row: seedRow}
	b := NewBreaker(store, nil, nil)

	if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerOpen) {
		t.Fatalf("seeded breaker Open()=%v, want ErrSaleBreakerOpen", err)
	}

	recovered, err := b.Recover(7, "上线人工核实通过")
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if recovered.Open {
		t.Fatal("recovered breaker must be closed")
	}
	if recovered.RecoveredBy != "admin:7" {
		t.Fatalf("recovered_by=%q", recovered.RecoveredBy)
	}
	if recovered.RecoverReason != "上线人工核实通过" {
		t.Fatalf("recover_reason=%q", recovered.RecoverReason)
	}
	if recovered.RecoveredAt == "" {
		t.Fatal("recovered_at must persist")
	}
	for signal, n := range recovered.Streak {
		if n != 0 {
			t.Fatalf("streak[%s]=%d, must be cleared", signal, n)
		}
	}
	if err := b.Open(ctx); err != nil {
		t.Fatalf("Open after recover=%v, want nil", err)
	}
	fresh := NewBreaker(store, nil, nil)
	if err := fresh.Open(ctx); err != nil {
		t.Fatalf("fresh instance after recover Open()=%v, want nil", err)
	}
}

// TestReadyForSaleReflectsRuntimeConditions：熔断判定接入 ReadyForSale，
// 既有判定全部保留；熔断开 / 不可用分别返回新哨兵，熔断关闭且其余条件满足时放行。
func TestReadyForSaleReflectsRuntimeConditions(t *testing.T) {
	ctx := context.Background()
	freshCoord := func() *fakeGateCoordinator {
		return &fakeGateCoordinator{
			queueEnabled:     true,
			limiterAvailable: true,
			heartbeat:        &sharedGateHeartbeat{at: time.Now().UTC()},
		}
	}

	build := func(breaker gptcontract.BreakerGate) *ReconcileService {
		return NewReconcileService(ReconcileOptions{
			SaleSwitch:     saleSwitchOpen{},
			Store:          gptgormstore.New(nil, "test-reconcile-secret"),
			Coordinator:    freshCoord(),
			AuthCapability: fakeAuthCapability{ready: true},
			Breaker:        breaker,
		})
	}

	t.Run("breaker_closed_allows_sale", func(t *testing.T) {
		store := seededBreakerStore()
		if err := build(NewBreaker(store, nil, nil)).ReadyForSale(ctx); err != nil {
			t.Fatalf("closed breaker must allow sale: %v", err)
		}
	})

	t.Run("breaker_open_blocks_sale", func(t *testing.T) {
		store := seededBreakerStore()
		b := NewBreaker(store, nil, nil)
		for i := 0; i < breakerStreakThreshold; i++ {
			_ = b.Trip(gptcontract.Signal40022)
		}
		err := build(b).ReadyForSale(ctx)
		if !errors.Is(err, ErrSaleBreakerOpen) {
			t.Fatalf("ReadyForSale()=%v, want ErrSaleBreakerOpen", err)
		}
	})

	t.Run("breaker_unavailable_blocks_sale", func(t *testing.T) {
		store := &fakeBreakerStore{getErr: errors.New("db down")}
		err := build(NewBreaker(store, nil, nil)).ReadyForSale(ctx)
		if !errors.Is(err, ErrSaleBreakerUnavailable) {
			t.Fatalf("ReadyForSale()=%v, want ErrSaleBreakerUnavailable", err)
		}
	})
}

// ---------- B06 回归：缺行 / 损坏 / 初始化竞争不得默认放行 ----------

// TestBreakerMissingRowIsUnavailableReadOnly：缺行是不可用态（fail-closed），
// Open 只读不得回写默认关闭态；行不存在就保持不存在，等待迁移或人工核查。
func TestBreakerMissingRowIsUnavailableReadOnly(t *testing.T) {
	ctx := context.Background()
	store := &fakeBreakerStore{}
	alerts := breakerTestAlerts()
	b := NewBreaker(store, alerts, nil)

	err := b.Open(ctx)
	if !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Open()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if store.row != nil {
		t.Fatalf("Open 不得在缺行时回写默认态: %#v", store.row)
	}
	if !alerts.has(alertBreakerUnavailable) {
		t.Fatal("缺行必须告警 breaker_unavailable")
	}
	if _, err := b.Status(); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Status()=%v, want ErrSaleBreakerUnavailable", err)
	}
}

// TestBreakerMalformedOpenRejected：open 字段类型非法不得被当 false 接受。
func TestBreakerMalformedOpenRejected(t *testing.T) {
	ctx := context.Background()
	store := &fakeBreakerStore{row: jsonmap.JSON{"open": "yes", "streak": validBreakerStreak()}}
	b := NewBreaker(store, nil, nil)

	if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("malformed open Open()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if _, err := b.Status(); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("malformed open Status()=%v, want ErrSaleBreakerUnavailable", err)
	}
}

// TestBreakerMalformedStreakRejected：streak 非对象、计数字段类型非法或为负，
// 一律不可用，不得回退默认计数。
func TestBreakerMalformedStreakRejected(t *testing.T) {
	ctx := context.Background()
	cases := map[string]jsonmap.JSON{
		"streak_not_object": {"open": false, "streak": "not-an-object"},
		"count_not_number":  {"open": false, "streak": jsonmap.JSON{gptcontract.Signal40022: "bad"}},
		"count_negative":    {"open": false, "streak": jsonmap.JSON{gptcontract.Signal40022: -1}},
		"count_fractional":  {"open": false, "streak": jsonmap.JSON{gptcontract.Signal40022: 1.5}},
		"streak_missing":    {"open": false},
	}
	for name, row := range cases {
		t.Run(name, func(t *testing.T) {
			store := &fakeBreakerStore{row: row}
			b := NewBreaker(store, nil, nil)
			if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
				t.Fatalf("Open()=%v, want ErrSaleBreakerUnavailable", err)
			}
		})
	}
}

// TestBreakerMutationCorruptRowDoesNotReset：变更路径遇坏数据必须返回错误并保留
// 原行，不得把坏行覆盖成默认态。
func TestBreakerMutationCorruptRowDoesNotReset(t *testing.T) {
	corrupt := jsonmap.JSON{"open": "yes", "streak": "not-an-object"}
	store := &fakeBreakerStore{row: corrupt}
	b := NewBreaker(store, nil, nil)

	_ = b.Trip(gptcontract.Signal40022)
	if !reflect.DeepEqual(store.row, corrupt) {
		t.Fatalf("坏行不得被覆盖成默认态: %#v", store.row)
	}
}

// readBarrierBreakerStore 在首次 GetByKey 后挂起读路径，用于屏障交错：
// A 的读被暂停期间，B 完成并发 Trip；A 恢复后必须读到 B 提交的最新状态。
type readBarrierBreakerStore struct {
	fakeBreakerStore
	readEntered chan struct{}
	resumeRead  chan struct{}
	// once 保证只关一次 readEntered；不再把字段置 nil，避免与主 goroutine 读该字段
	// 形成数据竞争（`go test -race` 会把它报成熔断有竞态，实际是替身问题）。
	once sync.Once
}

func (f *readBarrierBreakerStore) GetByKey(key string) (jsonmap.JSON, error) {
	if f.readEntered != nil {
		f.once.Do(func() { close(f.readEntered) })
		<-f.resumeRead
	}
	return f.fakeBreakerStore.GetByKey(key)
}

// TestBreakerMissingRowOpenDoesNotOverwriteConcurrentTrip：屏障交错——
// A 的读被暂停后，B 完成五次 Trip 点亮熔断；A 恢复后不得把 B 写入的打开状态
// 重置为默认关闭态，缺行 Open 也不得产生任何写。
func TestBreakerMissingRowOpenDoesNotOverwriteConcurrentTrip(t *testing.T) {
	ctx := context.Background()

	// 同一行上的读-写交错：A 读被屏障挂起，B 五次 Trip 后 A 恢复读到打开态。
	barrier := &readBarrierBreakerStore{
		fakeBreakerStore: fakeBreakerStore{row: defaultBreakerState().toJSON()},
		readEntered:      make(chan struct{}),
		resumeRead:       make(chan struct{}),
	}
	aDone := make(chan error, 1)
	go func() { aDone <- NewBreaker(barrier, nil, nil).Open(ctx) }()

	<-barrier.readEntered
	for i := 0; i < breakerStreakThreshold; i++ {
		_ = NewBreaker(&barrier.fakeBreakerStore, nil, nil).Trip(gptcontract.Signal40022)
	}
	close(barrier.resumeRead)

	if err := <-aDone; !errors.Is(err, ErrSaleBreakerOpen) {
		t.Fatalf("A 恢复后 Open()=%v, want ErrSaleBreakerOpen", err)
	}
	view, err := NewBreaker(&barrier.fakeBreakerStore, nil, nil).Status()
	if err != nil {
		t.Fatalf("Status()=%v", err)
	}
	if !view.Open {
		t.Fatalf("并发 Trip 点亮的熔断不得被 A 的读路径重置: %#v", view)
	}

	// 缺行实例：Open 只读，不产生初始化写。
	missing := &fakeBreakerStore{}
	if err := NewBreaker(missing, nil, nil).Open(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("缺行 Open()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if missing.mutateCalls != 0 {
		t.Fatalf("缺行 Open 不得写熔断行, Mutate 调用 %d 次", missing.mutateCalls)
	}
}

// ---------- B07 回归：熔断写错误必须传播，不得静默放行 ----------

// TestBreakerTripWriteFailurePropagates：Trip 写失败返回 Unavailable 并告警，
// 调用方不能把"旧行可读"当成未熔断放行。
func TestBreakerTripWriteFailurePropagates(t *testing.T) {
	store := &fakeBreakerStore{mutateErr: errors.New("db down")}
	alerts := breakerTestAlerts()
	b := NewBreaker(store, alerts, nil)

	err := b.Trip(gptcontract.Signal40022)
	if !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Trip()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if !alerts.has(alertBreakerUnavailable) {
		t.Fatal("写失败必须告警 breaker_unavailable")
	}
}

// TestBreakerFifthTripWriteFailureKeepsStreakAndErrors：前四次成功计数，
// 第五次写失败：错误传播，计数保持旧值，不得点亮熔断，也不得丢证据。写不确定期间
// Status 同样不可用；持久行未被失败写改动，用新实例回读校验计数。
func TestBreakerFifthTripWriteFailureKeepsStreakAndErrors(t *testing.T) {
	store := seededBreakerStore()
	b := NewBreaker(store, nil, nil)
	for i := 0; i < breakerStreakThreshold-1; i++ {
		if err := b.Trip(gptcontract.Signal40022); err != nil {
			t.Fatalf("trip %d: %v", i+1, err)
		}
	}
	store.mutateErr = errors.New("db down")
	if err := b.Trip(gptcontract.Signal40022); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("fifth Trip()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if _, err := b.Status(); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Status()=%v, want ErrSaleBreakerUnavailable", err)
	}
	// 持久行未被不确定写失败改动：新实例回读计数保持 4，open 仍为 false。
	fresh := NewBreaker(store, nil, nil)
	view, err := fresh.Status()
	if err != nil {
		t.Fatalf("fresh Status()=%v", err)
	}
	if view.Streak[gptcontract.Signal40022] != breakerStreakThreshold-1 {
		t.Fatalf("写失败计数=%d, want %d", view.Streak[gptcontract.Signal40022], breakerStreakThreshold-1)
	}
	if view.Open {
		t.Fatal("写不确定不得点亮熔断")
	}
}

// TestBreakerClearStreakWriteFailurePropagates：单信号计数清理写失败必须传播。
func TestBreakerClearStreakWriteFailurePropagates(t *testing.T) {
	store := &fakeBreakerStore{mutateErr: errors.New("db down")}
	b := NewBreaker(store, nil, nil)
	if err := b.ClearStreak(gptcontract.Signal40022); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("ClearStreak()=%v, want ErrSaleBreakerUnavailable", err)
	}
}

// TestBreakerClearAllStreaksWriteFailurePropagates：全量计数清理写失败必须传播。
func TestBreakerClearAllStreaksWriteFailurePropagates(t *testing.T) {
	store := &fakeBreakerStore{mutateErr: errors.New("db down")}
	alerts := breakerTestAlerts()
	b := NewBreaker(store, alerts, nil)
	if err := b.ClearAllStreaks(); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("ClearAllStreaks()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if !alerts.has(alertBreakerUnavailable) {
		t.Fatal("清理写失败必须告警 breaker_unavailable")
	}
}

// ---------- B07 回归：熔断写入结果不确定时必须 fail-closed 停售 ----------
//
// 背景：前一轮修复（Trip/ClearStreak/ClearAllStreaks 写失败返回 error 并告警）只把
// 不确定性传播给了调用方；写失败之后 Breaker 实例的 Open() 仍只读持久化旧行，旧行
// open=false 就被当成权威事实继续放行销售。B07 要求：写入状态不确定期间进程内必须
// 记一个明确的「写不确定」事实，Open()/Status()/健康门一律不可用；解除只能靠后续一次
// 成功写入或受权 Recover 成功，不得靠再读一次旧行。

// TestBreakerWriteUncertainStopsSale：第 5 次 Trip 写失败后，旧行可读也必须停售。
func TestBreakerWriteUncertainStopsSale(t *testing.T) {
	ctx := context.Background()
	store := seededBreakerStore()
	alerts := breakerTestAlerts()
	b := NewBreaker(store, alerts, nil)

	for i := 0; i < breakerStreakThreshold-1; i++ {
		if err := b.Trip(gptcontract.Signal40022); err != nil {
			t.Fatalf("trip %d: %v", i+1, err)
		}
	}
	store.mutateErr = errors.New("db down")
	if err := b.Trip(gptcontract.Signal40022); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("fifth Trip()=%v, want ErrSaleBreakerUnavailable", err)
	}

	// 旧行仍可读（open=false），但写结果不确定期间不得据此放行。
	if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Open()=%v, want ErrSaleBreakerUnavailable（写不确定必须停售）", err)
	}
	if _, err := b.Status(); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Status()=%v, want ErrSaleBreakerUnavailable（状态必须反映不可用）", err)
	}
	if !alerts.has(alertBreakerUnavailable) {
		t.Fatal("写失败必须告警 breaker_unavailable")
	}

	// 健康门同步降级：ReadyForSale 复用同一 Open 闸，不确定期间不可放行。
	svc := NewReconcileService(ReconcileOptions{
		SaleSwitch:     saleSwitchOpen{},
		Store:          gptgormstore.New(nil, "test-reconcile-secret"),
		Coordinator:    &fakeGateCoordinator{queueEnabled: true, limiterAvailable: true, heartbeat: &sharedGateHeartbeat{at: time.Now().UTC()}},
		AuthCapability: fakeAuthCapability{ready: true},
		Breaker:        b,
	})
	if err := svc.ReadyForSale(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("ReadyForSale()=%v, want ErrSaleBreakerUnavailable（健康门必须同步停售）", err)
	}
}

// TestBreakerUncertainClearedBySuccessfulWrite：后续一次成功写入使状态重新确定，
// 进程内不确定标记解除，不确定事实落持久行留痕；再读旧行不是解除依据。
func TestBreakerUncertainClearedBySuccessfulWrite(t *testing.T) {
	ctx := context.Background()
	store := seededBreakerStore()
	b := NewBreaker(store, nil, nil)

	store.mutateErr = errors.New("db down")
	if err := b.Trip(gptcontract.Signal40022); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Trip()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Open()=%v, want ErrSaleBreakerUnavailable", err)
	}

	// 仓储恢复后，下一次成功写入解除不确定。
	store.mutateErr = nil
	if err := b.Trip(gptcontract.Signal40022); err != nil {
		t.Fatalf("recovery Trip()=%v", err)
	}
	if err := b.Open(ctx); err != nil {
		t.Fatalf("成功写入后必须恢复可售: Open()=%v", err)
	}

	view, err := b.Status()
	if err != nil {
		t.Fatalf("Status()=%v", err)
	}
	if view.UncertainAt == "" || view.UncertainReason == "" || view.UncertainClearedAt == "" {
		t.Fatalf("不确定事实必须在持久行留痕: %+v", view)
	}
}

// TestBreakerUncertainClearedByRecover：受权 Recover 写入成功后解除不确定，
// 不确定事实并入恢复留痕，不得只存内存。
func TestBreakerUncertainClearedByRecover(t *testing.T) {
	ctx := context.Background()
	store := seededBreakerStore()
	b := NewBreaker(store, nil, nil)

	store.mutateErr = errors.New("db down")
	if err := b.ClearAllStreaks(); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("ClearAllStreaks()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Open()=%v, want ErrSaleBreakerUnavailable", err)
	}

	store.mutateErr = nil
	view, err := b.Recover(7, "上游已恢复，复核通过")
	if err != nil {
		t.Fatalf("Recover()=%v", err)
	}
	if err := b.Open(ctx); err != nil {
		t.Fatalf("Recover 成功后必须恢复可售: Open()=%v", err)
	}
	if view.RecoveredBy != "admin:7" || view.RecoverReason == "" {
		t.Fatalf("恢复留痕缺失: %+v", view)
	}
	if view.UncertainAt == "" || view.UncertainClearedAt == "" {
		t.Fatalf("不确定事实必须并入恢复留痕: %+v", view)
	}
}

// TestBreakerClearStreakWriteUncertainStopsSale：单信号计数清理写失败同样停售。
func TestBreakerClearStreakWriteUncertainStopsSale(t *testing.T) {
	ctx := context.Background()
	store := &fakeBreakerStore{row: defaultBreakerState().toJSON(), mutateErr: errors.New("db down")}
	b := NewBreaker(store, nil, nil)

	if err := b.ClearStreak(gptcontract.Signal40022); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("ClearStreak()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if err := b.Open(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Open()=%v, want ErrSaleBreakerUnavailable", err)
	}
}

// TestBreakerUncertainRestartReadsPersistedRow：进程内不确定标记重启即失——
// 新实例从持久行重建。本用例锁定当前口径：重启后新实例不继承旧实例的内存不确定态，
// 按持久行判读；兜住手段是写失败当时已落 durable 的 breaker_unavailable 告警 / 日志，
// 以及持久行上的不确定留痕字段（UncertainAt/UncertainClearedAt），运维按 runbook
// 核查仓储健康后再由受权 Recover 放行，不靠重启自愈。
func TestBreakerUncertainRestartReadsPersistedRow(t *testing.T) {
	ctx := context.Background()
	store := seededBreakerStore()
	first := NewBreaker(store, nil, nil)
	store.mutateErr = errors.New("db down")
	if err := first.Trip(gptcontract.Signal40022); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Trip()=%v, want ErrSaleBreakerUnavailable", err)
	}
	if err := first.Open(ctx); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("first Open()=%v, want ErrSaleBreakerUnavailable", err)
	}

	// 模拟重启：新实例无内存态，从同一持久行重建。
	fresh := NewBreaker(store, nil, nil)
	if err := fresh.Open(ctx); err != nil {
		t.Fatalf("新实例按持久行判读: Open()=%v", err)
	}
	row := store.row
	if row["open"].(bool) {
		t.Fatal("持久行未被不确定写失败改动，open 仍为 false")
	}
}

// ===== 显式开售开关（段二）=====
// 开售开关的判定、留痕与 fail-closed 口径；替身在此与闸门测试同包。

// saleSwitchOpen / saleSwitchOff / saleSwitchFail 是开售开关替身：
// 开售授权必须由测试显式声明，缺省不放行。
type saleSwitchOpen struct{}

func (saleSwitchOpen) SaleEnabled() (bool, error) { return true, nil }

type saleSwitchOff struct{}

func (saleSwitchOff) SaleEnabled() (bool, error) { return false, nil }

type saleSwitchFail struct{ err error }

func (f saleSwitchFail) SaleEnabled() (bool, error) { return false, f.err }

// breakerGateStub 熔断闸门替身：返回固定错误（nil 表示未熔断）。
type breakerGateStub struct{ err error }

func (b breakerGateStub) Open(context.Context) error { return b.err }

// saleSwitchStore 开售开关行内存替身：可注入读 / 写失败。
type saleSwitchStore struct {
	mu        sync.Mutex
	row       jsonmap.JSON
	found     bool
	readErr   error
	mutateErr error
}

func (s *saleSwitchStore) GetByKey(string) (jsonmap.JSON, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readErr != nil {
		return nil, s.readErr
	}
	if !s.found {
		return nil, nil
	}
	return s.row, nil
}

func (s *saleSwitchStore) Mutate(_ string, fn func(jsonmap.JSON, bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mutateErr != nil {
		return nil, s.mutateErr
	}
	next, err := fn(s.row, s.found)
	if err != nil {
		return nil, err
	}
	s.row, s.found = next, true
	return next, nil
}

// TestSaleSwitchDefaultsOffWhenRowMissing 缺行＝默认关闭：不报错也不放行。
func TestSaleSwitchDefaultsOffWhenRowMissing(t *testing.T) {
	gate := NewSaleSwitch(&saleSwitchStore{}, nil, nil)
	view, err := gate.State()
	if err != nil {
		t.Fatalf("missing row must not error: %v", err)
	}
	if view.Enabled {
		t.Fatal("missing row must read as disabled")
	}
	enabled, err := gate.SaleEnabled()
	if err != nil || enabled {
		t.Fatalf("SaleEnabled()=%v, err=%v; want false, nil", enabled, err)
	}
}

// TestSaleSwitchFailClosedOnBadDataAndReadError 坏数据 / 读取失败都必须报错停售。
func TestSaleSwitchFailClosedOnBadDataAndReadError(t *testing.T) {
	t.Run("malformed_enabled", func(t *testing.T) {
		gate := NewSaleSwitch(&saleSwitchStore{row: jsonmap.JSON{"enabled": "true"}, found: true}, nil, nil)
		if enabled, err := gate.SaleEnabled(); err == nil || enabled {
			t.Fatalf("malformed row must fail closed, got enabled=%v err=%v", enabled, err)
		}
	})
	t.Run("enabled_missing", func(t *testing.T) {
		gate := NewSaleSwitch(&saleSwitchStore{row: jsonmap.JSON{"operator": "admin:1"}, found: true}, nil, nil)
		if enabled, err := gate.SaleEnabled(); err == nil || enabled {
			t.Fatalf("row without enabled must fail closed, got enabled=%v err=%v", enabled, err)
		}
	})
	t.Run("read_error", func(t *testing.T) {
		gate := NewSaleSwitch(&saleSwitchStore{readErr: errors.New("db down")}, nil, nil)
		if enabled, err := gate.SaleEnabled(); err == nil || enabled {
			t.Fatalf("read error must fail closed, got enabled=%v err=%v", enabled, err)
		}
	})
	t.Run("missing_store", func(t *testing.T) {
		if enabled, err := NewSaleSwitch(nil, nil, nil).SaleEnabled(); err == nil || enabled {
			t.Fatalf("nil store must fail closed, got enabled=%v err=%v", enabled, err)
		}
	})
}

// TestSaleSwitchSetRecordsOperatorReasonAndToggles 开关写入带操作者 / 原因 / 时间留痕，
// 且开启与关闭都立即反映在读取上。
func TestSaleSwitchSetRecordsOperatorReasonAndToggles(t *testing.T) {
	// 结构化留痕：事件名 + 开关 + 操作者 + 时间 + 原因，一条变更一条日志。
	core, logs := observer.New(zap.DebugLevel)
	originalLogger := logger.L
	logger.L = zap.New(core)
	t.Cleanup(func() { logger.L = originalLogger })

	store := &saleSwitchStore{}
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	gate := NewSaleSwitch(store, nil, func() time.Time { return now })

	view, err := gate.Set(42, true, "  真付联调  ")
	if err != nil {
		t.Fatalf("set sale switch: %v", err)
	}
	if !view.Enabled || view.Operator != "admin:42" || view.Reason != "真付联调" ||
		view.UpdatedAt != "2026-12-27T10:00:00Z" {
		t.Fatalf("unexpected view: %+v", view)
	}
	row := store.row
	if row["enabled"] != true || row["operator"] != "admin:42" || row["reason"] != "真付联调" {
		t.Fatalf("row must persist audit fields: %#v", row)
	}
	if enabled, err := gate.SaleEnabled(); err != nil || !enabled {
		t.Fatalf("SaleEnabled()=%v err=%v; want true", enabled, err)
	}

	entries := logs.FilterMessage(eventSaleSwitchChanged).All()
	if len(entries) != 1 {
		t.Fatalf("open must emit exactly one audit log, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["enabled"] != true || fields["operator"] != "admin:42" ||
		fields["reason"] != "真付联调" || fields["at"] != "2026-12-27T10:00:00Z" {
		t.Fatalf("audit log fields incomplete: %#v", fields)
	}

	// 关闭立即生效：下一次读取即为关闭。
	if _, err := gate.Set(42, false, "联调结束停售"); err != nil {
		t.Fatalf("disable sale switch: %v", err)
	}
	if enabled, err := gate.SaleEnabled(); err != nil || enabled {
		t.Fatalf("SaleEnabled()=%v err=%v; want false", enabled, err)
	}
	if got := logs.FilterMessage(eventSaleSwitchChanged).Len(); got != 2 {
		t.Fatalf("disable must also emit an audit log, total=%d", got)
	}
}

// TestSaleSwitchSetRequiresOperatorAndReason 无操作者 / 无原因的写入一律拒绝，且不落库。
func TestSaleSwitchSetRequiresOperatorAndReason(t *testing.T) {
	store := &saleSwitchStore{}
	gate := NewSaleSwitch(store, nil, nil)
	if _, err := gate.Set(0, true, "开售"); err == nil {
		t.Fatal("missing operator must be rejected")
	}
	if _, err := gate.Set(7, true, "   "); err == nil {
		t.Fatal("missing reason must be rejected")
	}
	if store.found {
		t.Fatal("rejected writes must not persist")
	}
}

// TestSaleSwitchWriteFailureIsReported 写失败必须上报，不产生"以为开了"的静默态。
func TestSaleSwitchWriteFailureIsReported(t *testing.T) {
	store := &saleSwitchStore{mutateErr: errors.New("db down")}
	gate := NewSaleSwitch(store, nil, nil)
	if _, err := gate.Set(7, true, "开售"); err == nil {
		t.Fatal("write failure must be reported")
	}
	if enabled, err := gate.SaleEnabled(); err != nil || enabled {
		t.Fatalf("SaleEnabled()=%v err=%v; want false after failed write", enabled, err)
	}
}

// saleGateService 构造只关心开售判定的闸门服务。
func saleGateService(coord gptcontract.RechargeCoordinator, switchGate gptcontract.SaleSwitchGate,
	cap gptcontract.AuthCapability, breaker gptcontract.BreakerGate) *ReconcileService {
	return NewReconcileService(ReconcileOptions{
		Store:          gptgormstore.New(nil, "test-reconcile-secret"),
		Coordinator:    coord,
		AuthCapability: cap,
		Breaker:        breaker,
		SaleSwitch:     switchGate,
	})
}

// freshSaleCoordinator 返回队列启用、限流可达、心跳新鲜的协调器替身。
func freshSaleCoordinator() *fakeGateCoordinator {
	return &fakeGateCoordinator{
		queueEnabled:     true,
		limiterAvailable: true,
		heartbeat:        &sharedGateHeartbeat{at: time.Now().UTC()},
	}
}

// TestSaleGateRequiresExplicitSaleSwitch 三入口共用的开售闸门：开关未开启（关闭 / 缺失 /
// 未装配 / 读取失败）时一律停售，即使授权、熔断与运行条件全部满足。
func TestSaleGateRequiresExplicitSaleSwitch(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		gate   gptcontract.SaleSwitchGate
		expect string
	}{
		{name: "switch_off", gate: saleSwitchOff{}, expect: "switch off"},
		{name: "switch_missing", gate: nil, expect: "switch not wired"},
		{name: "switch_unreadable", gate: saleSwitchFail{err: errors.New("db down")}, expect: "switch read failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := saleGateService(freshSaleCoordinator(), tc.gate,
				fakeAuthCapability{ready: true}, breakerGateStub{}).ReadyForSale(ctx)
			if !errors.Is(err, ErrSaleSwitchOff) {
				t.Fatalf("%s: err=%v, want ErrSaleSwitchOff", tc.expect, err)
			}
		})
	}
}

// TestSaleGateOrderIsSwitchCapabilityBreakerRuntime 判定顺序固定：
// 开关未开时即使授权缺失、运行条件不满足也只报开关错误；开关开启后授权先于熔断与运行条件。
func TestSaleGateOrderIsSwitchCapabilityBreakerRuntime(t *testing.T) {
	ctx := context.Background()

	// 开关关闭 + 授权缺失 + 队列停用：只报开关。
	coord := freshSaleCoordinator()
	coord.queueEnabled = false
	if err := saleGateService(coord, saleSwitchOff{}, nil, breakerGateStub{}).ReadyForSale(ctx); !errors.Is(err, ErrSaleSwitchOff) {
		t.Fatalf("err=%v, want ErrSaleSwitchOff (switch first)", err)
	}

	// 开关开启 + 授权缺失 + 熔断打开 + 队列停用：授权缺失优先于熔断与运行条件。
	if err := saleGateService(coord, saleSwitchOpen{}, nil, breakerGateStub{err: ErrSaleBreakerOpen}).ReadyForSale(ctx); !errors.Is(err, ErrSaleAuthorizationUnavailable) {
		t.Fatalf("err=%v, want ErrSaleAuthorizationUnavailable (capability before breaker)", err)
	}

	// 开关开启 + 授权就绪 + 熔断打开 + 队列停用：熔断优先于运行条件。
	if err := saleGateService(coord, saleSwitchOpen{}, fakeAuthCapability{ready: true}, breakerGateStub{err: ErrSaleBreakerOpen}).ReadyForSale(ctx); !errors.Is(err, ErrSaleBreakerOpen) {
		t.Fatalf("err=%v, want ErrSaleBreakerOpen (breaker before runtime)", err)
	}

	// 开关开启 + 授权就绪 + 熔断未开 + 队列停用：落到运行条件。
	if err := saleGateService(coord, saleSwitchOpen{}, fakeAuthCapability{ready: true}, breakerGateStub{}).ReadyForSale(ctx); !errors.Is(err, ErrSaleDisabled) {
		t.Fatalf("err=%v, want ErrSaleDisabled (runtime)", err)
	}
}

// TestSaleGateAllowsSaleOnlyWhenEveryGatePasses 全部条件满足才放行。
func TestSaleGateAllowsSaleOnlyWhenEveryGatePasses(t *testing.T) {
	err := saleGateService(freshSaleCoordinator(), saleSwitchOpen{},
		fakeAuthCapability{ready: true}, breakerGateStub{}).ReadyForSale(context.Background())
	if err != nil {
		t.Fatalf("must allow sale when every gate passes: %v", err)
	}
}

// TestSaleGateSwitchOnStillBlocksOnBreakerHeartbeatAndRedis 开关开启后，熔断打开 /
// 心跳过期 / Redis（共享限流）不可用各自仍必须停售。
func TestSaleGateSwitchOnStillBlocksOnBreakerHeartbeatAndRedis(t *testing.T) {
	ctx := context.Background()

	t.Run("breaker_open", func(t *testing.T) {
		err := saleGateService(freshSaleCoordinator(), saleSwitchOpen{},
			fakeAuthCapability{ready: true}, breakerGateStub{err: ErrSaleBreakerOpen}).ReadyForSale(ctx)
		if !errors.Is(err, ErrSaleBreakerOpen) {
			t.Fatalf("err=%v, want ErrSaleBreakerOpen", err)
		}
	})

	t.Run("breaker_unavailable", func(t *testing.T) {
		err := saleGateService(freshSaleCoordinator(), saleSwitchOpen{},
			fakeAuthCapability{ready: true}, breakerGateStub{err: ErrSaleBreakerUnavailable}).ReadyForSale(ctx)
		if !errors.Is(err, ErrSaleBreakerUnavailable) {
			t.Fatalf("err=%v, want ErrSaleBreakerUnavailable", err)
		}
	})

	t.Run("heartbeat_stale", func(t *testing.T) {
		coord := freshSaleCoordinator()
		coord.heartbeat = &sharedGateHeartbeat{at: time.Now().UTC().Add(-4 * time.Minute)}
		err := saleGateService(coord, saleSwitchOpen{}, fakeAuthCapability{ready: true}, breakerGateStub{}).ReadyForSale(ctx)
		if !errors.Is(err, ErrSaleStale) {
			t.Fatalf("err=%v, want ErrSaleStale", err)
		}
	})

	t.Run("redis_unavailable", func(t *testing.T) {
		coord := freshSaleCoordinator()
		coord.limiterAvailable = false
		err := saleGateService(coord, saleSwitchOpen{}, fakeAuthCapability{ready: true}, breakerGateStub{}).ReadyForSale(ctx)
		if !errors.Is(err, ErrSaleNotReady) {
			t.Fatalf("err=%v, want ErrSaleNotReady", err)
		}
	})
}

// TestSaleSwitchSettingsKeyIsDedicated 开关键必须是专用键，且与常量一致。
func TestSaleSwitchSettingsKeyIsDedicated(t *testing.T) {
	if saleSwitchSettingsKey != constants.SettingKeyGptRechargeSaleSwitch {
		t.Fatalf("sale switch key drifted: %q", saleSwitchSettingsKey)
	}
	if saleSwitchSettingsKey == constants.SettingKeyGptRechargeSubmitBreaker {
		t.Fatal("sale switch must not share the breaker key")
	}
}

// task10KeyedBreakerStore 按 settings 键分别保存熔断行，并可按键注入写失败、
// 记录实际发生 Mutate 的键顺序。
type task10KeyedBreakerStore struct {
	mu          sync.Mutex
	rows        map[string]jsonmap.JSON
	errFor      map[string]error
	mutateKeys  []string
	mutateCount map[string]int
}

func newTask10KeyedBreakerStore() *task10KeyedBreakerStore {
	real := defaultBreakerState().toJSON()
	mock := defaultBreakerState().toJSON()
	// Mock 初始为关闭态；与迁移种子一致（opened_at 缺省）。
	return &task10KeyedBreakerStore{
		rows: map[string]jsonmap.JSON{
			constants.SettingKeyGptRechargeSubmitBreaker:     real,
			constants.SettingKeyGptRechargeSubmitBreakerMock: mock,
		},
		errFor:      map[string]error{},
		mutateCount: map[string]int{},
	}
}

func (s *task10KeyedBreakerStore) GetByKey(key string) (jsonmap.JSON, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[key]
	if !ok {
		return nil, nil
	}
	return row, nil
}

func (s *task10KeyedBreakerStore) Mutate(key string, fn func(jsonmap.JSON, bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mutateKeys = append(s.mutateKeys, key)
	s.mutateCount[key]++
	if err := s.errFor[key]; err != nil {
		return nil, err
	}
	current, found := s.rows[key]
	next, err := fn(current, found)
	if err != nil {
		return nil, err
	}
	s.rows[key] = next
	return next, nil
}

func (s *task10KeyedBreakerStore) streak(t *testing.T, key, signal string) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := asAnyMap(s.rows[key]["streak"])
	if !ok {
		t.Fatalf("streak malformed for %s: %#v", key, s.rows[key])
	}
	n, err := asCount(raw[signal])
	if err != nil {
		t.Fatalf("signal %s count invalid for %s: %v", signal, key, err)
	}
	return n
}

func (s *task10KeyedBreakerStore) isOpen(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	open, _ := s.rows[key]["open"].(bool)
	return open
}

func (s *task10KeyedBreakerStore) mutateCountFor(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateCount[key]
}

// TestBreakerMockConsecutiveFailuresIsolatedFromReal：Mock 连续 40012/42902
// 只写 mock 行；达到阈值后 mock 点亮，真实行计数与 Open 完全不受影响。
func TestBreakerMockConsecutiveFailuresIsolatedFromReal(t *testing.T) {
	ctx := context.Background()
	store := newTask10KeyedBreakerStore()
	b := NewBreaker(store, nil, nil)

	for i := 0; i < breakerStreakThreshold; i++ {
		if err := b.TripFor(gptcontract.ChannelMock, gptcontract.Signal40012); err != nil {
			t.Fatalf("mock 40012 trip %d: %v", i+1, err)
		}
	}
	if !store.isOpen(constants.SettingKeyGptRechargeSubmitBreakerMock) {
		t.Fatal("mock breaker must open at 40012 threshold")
	}
	if store.streak(t, constants.SettingKeyGptRechargeSubmitBreakerMock, gptcontract.Signal40012) != breakerStreakThreshold {
		t.Fatal("mock 40012 streak mismatch")
	}
	if store.isOpen(constants.SettingKeyGptRechargeSubmitBreaker) {
		t.Fatal("real breaker must stay closed when only mock fails")
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreaker, gptcontract.Signal40012); got != 0 {
		t.Fatalf("real 40012 streak must remain 0, got %d", got)
	}
	if err := b.Open(ctx); err != nil {
		t.Fatalf("real Open must stay available despite mock open: %v", err)
	}

	// 42902 独立限流阈值（3 次）也只落在 mock。
	for i := 0; i < breakerThrottleStreakThreshold; i++ {
		if err := b.TripFor(gptcontract.ChannelMock, gptcontract.SignalThrottle42902); err != nil {
			t.Fatalf("mock 42902 trip %d: %v", i+1, err)
		}
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreakerMock, gptcontract.SignalThrottle42902); got != breakerThrottleStreakThreshold {
		t.Fatalf("mock 42902 streak=%d want %d", got, breakerThrottleStreakThreshold)
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreaker, gptcontract.SignalThrottle42902); got != 0 {
		t.Fatalf("real 42902 streak must remain 0, got %d", got)
	}
}

// TestBreakerMockSuccessDoesNotClearRealStreak：Mock 受理成功只清 mock 计数，
// 真实连续故障计数保持不变；单信号清零同样按通道。
func TestBreakerMockSuccessDoesNotClearRealStreak(t *testing.T) {
	store := newTask10KeyedBreakerStore()
	b := NewBreaker(store, nil, nil)

	// 真实侧累计 2 次 40012；mock 侧累计 3 次。
	for i := 0; i < 2; i++ {
		if err := b.TripFor(gptcontract.ChannelReal, gptcontract.Signal40012); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := b.TripFor(gptcontract.ChannelMock, gptcontract.Signal40012); err != nil {
			t.Fatal(err)
		}
	}

	if err := b.ClearAllStreaksFor(gptcontract.ChannelMock); err != nil {
		t.Fatalf("clear mock all: %v", err)
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreakerMock, gptcontract.Signal40012); got != 0 {
		t.Fatalf("mock streak must be cleared, got %d", got)
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreaker, gptcontract.Signal40012); got != 2 {
		t.Fatalf("real streak must survive mock success clear, got %d", got)
	}

	// 单信号清零：只清指定通道的指定信号。
	if err := b.ClearStreakFor(gptcontract.ChannelMock, gptcontract.SignalThrottle42902); err != nil {
		t.Fatalf("clear mock throttle: %v", err)
	}
	// mock 40012 已由全量清零，这里重新制造一个不同信号并单独清。
	if err := b.TripFor(gptcontract.ChannelMock, gptcontract.SignalUpstream5xx); err != nil {
		t.Fatal(err)
	}
	if err := b.ClearStreakFor(gptcontract.ChannelMock, gptcontract.SignalUpstream5xx); err != nil {
		t.Fatal(err)
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreakerMock, gptcontract.SignalUpstream5xx); got != 0 {
		t.Fatalf("mock 5xx streak must be cleared by single-signal call, got %d", got)
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreaker, gptcontract.Signal40012); got != 2 {
		t.Fatalf("real streak must remain 2 after mock single clear, got %d", got)
	}
}

// TestBreakerMockWriteFailureUncertainIsolated：mock 写失败只置 mock 的进程内
// 不确定标记；real 的 Open/Status 不受影响。mock 后续成功写解除自己的标记。
func TestBreakerMockWriteFailureUncertainIsolated(t *testing.T) {
	ctx := context.Background()
	store := newTask10KeyedBreakerStore()
	store.errFor[constants.SettingKeyGptRechargeSubmitBreakerMock] = errors.New("mock db down")
	b := NewBreaker(store, nil, nil)

	if err := b.TripFor(gptcontract.ChannelMock, gptcontract.Signal40012); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("mock failed trip=%v want unavailable", err)
	}
	if !b.stateFor(gptcontract.ChannelMock).uncertain.Load() {
		t.Fatal("mock uncertain flag must be set")
	}
	if b.stateFor(gptcontract.ChannelReal).uncertain.Load() {
		t.Fatal("real uncertain flag must stay false")
	}
	if err := b.Open(ctx); err != nil {
		t.Fatalf("real Open must not be blocked by mock write uncertainty: %v", err)
	}
	if _, err := b.Status(); err != nil {
		t.Fatalf("real Status must remain available during mock uncertainty: %v", err)
	}

	// 真实写仍只命中 real 键。
	if err := b.TripFor(gptcontract.ChannelReal, gptcontract.Signal40022); err != nil {
		t.Fatalf("real trip during mock outage: %v", err)
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreaker, gptcontract.Signal40022); got != 1 {
		t.Fatalf("real 40022 streak=%d want 1", got)
	}

	// mock 恢复写：成功 Mutate 解除 mock 不确定，real 从未进入不确定态。
	delete(store.errFor, constants.SettingKeyGptRechargeSubmitBreakerMock)
	if err := b.ClearStreakFor(gptcontract.ChannelMock, gptcontract.Signal40012); err != nil {
		t.Fatalf("mock recovery clear: %v", err)
	}
	if b.stateFor(gptcontract.ChannelMock).uncertain.Load() {
		t.Fatal("mock uncertain must clear after a successful write")
	}
	if b.stateFor(gptcontract.ChannelReal).uncertain.Load() {
		t.Fatal("real uncertain must never be set by mock recovery")
	}
}

// TestBreakerRealFailureWritesOnlyReal：真实失败与历史兼容包装只写 real 键，
// 从不触碰 mock 行。
func TestBreakerRealFailureWritesOnlyReal(t *testing.T) {
	store := newTask10KeyedBreakerStore()
	b := NewBreaker(store, nil, nil)

	if err := b.Trip(gptcontract.Signal40012); err != nil {
		t.Fatal(err)
	}
	if err := b.ClearStreak(gptcontract.Signal40012); err != nil {
		t.Fatal(err)
	}
	if err := b.ClearAllStreaks(); err != nil {
		t.Fatal(err)
	}
	if got := store.mutateCountFor(constants.SettingKeyGptRechargeSubmitBreaker); got != 3 {
		t.Fatalf("real mutate count=%d want 3", got)
	}
	if got := store.mutateCountFor(constants.SettingKeyGptRechargeSubmitBreakerMock); got != 0 {
		t.Fatalf("mock row must not be mutated by legacy real wrappers, got %d", got)
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreaker, gptcontract.Signal40012); got != 0 {
		t.Fatalf("real 40012 streak must be cleared, got %d", got)
	}

	// 显式 real 通道与空通道（兼容默认）都路由到真实键。
	if err := b.TripFor(gptcontract.ChannelReal, gptcontract.SignalThrottle42902); err != nil {
		t.Fatal(err)
	}
	if err := b.TripFor("", gptcontract.SignalThrottle42902); err != nil {
		t.Fatal(err)
	}
	if got := store.mutateCountFor(constants.SettingKeyGptRechargeSubmitBreaker); got != 5 {
		t.Fatalf("real mutate count=%d want 5", got)
	}
}

// TestBreakerRecoverOnlyResetsReal：人工恢复仍只作用真实键；mock 计数不被
// 真实恢复动作清零（mock 有自己的写路径与审计）。
func TestBreakerRecoverOnlyResetsReal(t *testing.T) {
	store := newTask10KeyedBreakerStore()
	b := NewBreaker(store, nil, nil)
	if err := b.TripFor(gptcontract.ChannelMock, gptcontract.Signal40012); err != nil {
		t.Fatal(err)
	}
	if err := b.TripFor(gptcontract.ChannelReal, gptcontract.Signal40012); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Recover(7, "test recovery"); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if store.isOpen(constants.SettingKeyGptRechargeSubmitBreaker) {
		t.Fatal("real breaker must be closed after recover")
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreaker, gptcontract.Signal40012); got != 0 {
		t.Fatalf("real streak must reset, got %d", got)
	}
	if got := store.streak(t, constants.SettingKeyGptRechargeSubmitBreakerMock, gptcontract.Signal40012); got != 1 {
		t.Fatalf("mock streak must survive real recovery, got %d", got)
	}
}

// TestBreakerTripLogCarriesChannel：breaker_tripped 结构化日志必须带 channel
// 固定字段，且不得包含上游自由文本（本用例信号本身是受控令牌）。
func TestBreakerTripLogCarriesChannel(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	original := logger.L
	logger.L = zap.New(core)
	t.Cleanup(func() { logger.L = original })

	store := newTask10KeyedBreakerStore()
	b := NewBreaker(store, nil, nil)
	for i := 0; i < breakerStreakThreshold; i++ {
		_ = b.TripFor(gptcontract.ChannelMock, gptcontract.Signal40012)
	}
	entries := logs.FilterMessage(eventBreakerTripped).All()
	if len(entries) == 0 {
		t.Fatal("expected breaker_tripped log")
	}
	last := entries[len(entries)-1]
	var channel string
	for _, field := range last.Context {
		if field.Key == "channel" {
			channel = field.String
		}
	}
	if channel != string(gptcontract.ChannelMock) {
		t.Fatalf("breaker_tripped log must carry channel=mock, got %q", channel)
	}
}

// TestBreakerClearAllUncertainResolvesOnSuccessfulWrite：先制造真实通道的
// ClearAll 写失败（不确定），随后一次成功的 ClearAll 必须写入不确定留痕并解除标记，
// 覆盖"失败后成功清理"的 apply+resolve 组合。
func TestBreakerClearAllUncertainResolvesOnSuccessfulWrite(t *testing.T) {
	store := newTask10KeyedBreakerStore()
	b := NewBreaker(store, nil, time.Now)
	store.errFor[constants.SettingKeyGptRechargeSubmitBreaker] = errors.New("write fail")
	if err := b.ClearAllStreaksFor(gptcontract.ChannelReal); !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("failing clear-all=%v want unavailable", err)
	}
	if !b.stateFor(gptcontract.ChannelReal).uncertain.Load() {
		t.Fatal("real uncertain must be set after failed clear-all")
	}

	delete(store.errFor, constants.SettingKeyGptRechargeSubmitBreaker)
	if err := b.ClearAllStreaksFor(gptcontract.ChannelReal); err != nil {
		t.Fatalf("successful clear-all after uncertainty: %v", err)
	}
	if b.stateFor(gptcontract.ChannelReal).uncertain.Load() {
		t.Fatal("real uncertain must clear after a successful clear-all")
	}
}

// TestBreakerRecoverMutateFailureMarksUncertain：人工恢复的写入失败必须置
// real 不确定并返回不可用；mock 状态不参与。
func TestBreakerRecoverMutateFailureMarksUncertain(t *testing.T) {
	store := newTask10KeyedBreakerStore()
	b := NewBreaker(store, nil, time.Now)
	store.errFor[constants.SettingKeyGptRechargeSubmitBreaker] = errors.New("recover write fail")
	_, err := b.Recover(7, "reason")
	if !errors.Is(err, ErrSaleBreakerUnavailable) {
		t.Fatalf("Recover=%v want ErrSaleBreakerUnavailable", err)
	}
	if !b.stateFor(gptcontract.ChannelReal).uncertain.Load() {
		t.Fatal("recover write failure must mark real uncertain")
	}
	if b.stateFor(gptcontract.ChannelMock).uncertain.Load() {
		t.Fatal("mock uncertain must stay false during real recover failure")
	}
}

// TestChannelLabelUnknownPersistedKey：非 real/mock 的设置键归 unknown 日志令牌。
func TestChannelLabelUnknownPersistedKey(t *testing.T) {
	if got := channelLabel("some-legacy-or-unknown-key"); got != gptcontract.ChannelUnknown {
		t.Fatalf("channelLabel=%q want unknown", got)
	}
	if got := channelLabel(breakerMockSettingsKey); got != gptcontract.ChannelMock {
		t.Fatalf("mock label=%q", got)
	}
	if got := channelLabel(breakerSettingsKey); got != gptcontract.ChannelReal {
		t.Fatalf("real label=%q", got)
	}
}

package application

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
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

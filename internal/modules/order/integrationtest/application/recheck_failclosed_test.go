package application_test

import (
	"context"
	"errors"
	"testing"

	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	. "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"

	"github.com/dujiao-next/internal/constants"
)

// fakeRecheckChecker 关单前网关查证端口替身：返回预置的已付标记 / 错误并记录调用次数。
type fakeRecheckChecker struct {
	paid  bool
	err   error
	calls int
}

func (c *fakeRecheckChecker) RecheckRechargeOrderPending(_ context.Context, _ uint) (bool, error) {
	c.calls++
	return c.paid, c.err
}

// recheckTestService 在夹具同一库上重建订单服务，注入查证端口、查证失败留痕端口与失败上限。
func recheckTestService(t *testing.T, f rechargeFixture, checker RechargeExpiryChecker, auditor RecheckAuditor, limit int) *OrderService {
	t.Helper()
	svc := NewOrderService(OrderServiceOptions{
		OrderStore:          ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes"),
		ProductStore:        productgormstore.NewProductStore(f.db),
		ProductSKUStore:     productgormstore.NewSKUStore(f.db),
		PromotionRepo:       noopPromotionRepo{},
		Queue:               f.queue,
		ExpireMinutes:       15,
		RechargeProductID:   f.product.ID,
		RecheckFailureLimit: limit,
	})
	svc.SetRechargeCollectability(allowRechargeCollectability{})
	svc.SetRechargeExpiryChecker(checker)
	svc.SetRecheckAuditor(auditor)
	return svc
}

func (f rechargeFixture) reloadOrder(t *testing.T, id uint) *orderdomain.Order {
	t.Helper()
	var order orderdomain.Order
	if err := f.db.First(&order, id).Error; err != nil {
		t.Fatalf("reload order %d failed: %v", id, err)
	}
	return &order
}

func (f rechargeFixture) loadTask(t *testing.T, parentOrderID uint) *gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	if err := f.db.Where("parent_order_id = ?", parentOrderID).First(&task).Error; err != nil {
		t.Fatalf("load task for order %d failed: %v", parentOrderID, err)
	}
	return &task
}

func (f rechargeFixture) countRecheckFailureEvents(t *testing.T, taskID uint) int64 {
	t.Helper()
	var n int64
	if err := f.db.Model(&gptdomain.Event{}).
		Where("task_id = ? AND event = ?", taskID, gptcontract.RecheckFailureEvent).
		Count(&n).Error; err != nil {
		t.Fatalf("count recheck failure events failed: %v", err)
	}
	return n
}

// 查证返回错误（网关超时 / 上游 5xx / 缺 trade_no 等待核不明）时必须 fail-closed：
// 订单不得转 canceled、预留卡不得释放。晚到的实收仍由既有收款归属链路履约。
func TestRecheckErrorKeepsPendingOrderAndReservedCard(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "gateway_timeout", err: errors.New("gateway query timeout")},
		{name: "upstream_5xx", err: errors.New("upstream 502")},
		{name: "missing_trade_no", err: errors.New("evidence pending review: missing trade_no")},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			f := newRechargeFixture(t, 15, nil, nil)
			f.addInternalCard(t, "PLUS", "fp-recheck-"+tc.name)
			order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-recheck-"+tc.name, "buyer@example.com"))
			if err != nil {
				t.Fatalf("checkout failed: %v", err)
			}
			expireOrder(t, f, order.ID)

			auditor := gptgormstore.New(f.db, "test-guest-credential-secret-with-32-bytes")
			checker := &fakeRecheckChecker{err: tc.err}
			svc := recheckTestService(t, f, checker, auditor, 5)

			_, err = svc.CancelExpiredOrder(context.Background(), order.ID)
			if !errors.Is(err, ErrRecheckInconclusive) {
				t.Fatalf("err=%v, want ErrRecheckInconclusive (fail-closed)", err)
			}

			reloaded := f.reloadOrder(t, order.ID)
			if reloaded.Status != constants.OrderStatusPendingPayment {
				t.Fatalf("order status = %s, want pending_payment (must not cancel)", reloaded.Status)
			}
			if cards := f.reservedCards(t); len(cards) != 1 {
				t.Fatalf("reserved cards = %d, want 1 (must not release)", len(cards))
			}
			task := f.loadTask(t, order.ID)
			if task.Status != gptdomain.StatusPendingPayment {
				t.Fatalf("task status = %s, want pending_payment", task.Status)
			}
			if n := f.countRecheckFailureEvents(t, task.ID); n != 1 {
				t.Fatalf("failure events = %d, want 1", n)
			}
		})
	}
}

// 查证明确返回"未支付"时保持既有行为：允许关单并释放预留卡。
func TestRecheckExplicitUnpaidCancelsOrder(t *testing.T) {
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-recheck-unpaid")
	order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-recheck-unpaid", "buyer@example.com"))
	if err != nil {
		t.Fatalf("checkout failed: %v", err)
	}
	expireOrder(t, f, order.ID)

	auditor := gptgormstore.New(f.db, "test-guest-credential-secret-with-32-bytes")
	checker := &fakeRecheckChecker{paid: false, err: nil}
	svc := recheckTestService(t, f, checker, auditor, 5)

	updated, err := svc.CancelExpiredOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatalf("explicit unpaid must cancel, got err=%v", err)
	}
	if updated.Status != constants.OrderStatusCanceled {
		t.Fatalf("order status = %s, want canceled", updated.Status)
	}
	if cards := f.reservedCards(t); len(cards) != 0 {
		t.Fatalf("reserved cards = %d, want 0 (released)", len(cards))
	}
	task := f.loadTask(t, order.ID)
	if n := f.countRecheckFailureEvents(t, task.ID); n != 0 {
		t.Fatalf("failure events = %d, want 0 for explicit unpaid", n)
	}
}

// 查证返回"已支付"时保持既有行为：跳过关单，订单留在已付状态等待履约，卡不得释放。
func TestRecheckPaidSkipsClose(t *testing.T) {
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-recheck-paid")
	order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-recheck-paid", "buyer@example.com"))
	if err != nil {
		t.Fatalf("checkout failed: %v", err)
	}
	// 模拟实收归属链路已把订单与任务推进到已付（与 RecheckRechargePayment 命中后的落账一致）。
	if err := f.db.Model(&orderdomain.Order{}).Where("id = ?", order.ID).
		Update("status", constants.OrderStatusPaid).Error; err != nil {
		t.Fatalf("mark paid failed: %v", err)
	}
	if err := f.db.Model(&gptdomain.Task{}).Where("parent_order_id = ?", order.ID).
		Update("status", gptdomain.StatusAwaitingAuth).Error; err != nil {
		t.Fatalf("advance task failed: %v", err)
	}
	expireOrder(t, f, order.ID)

	auditor := gptgormstore.New(f.db, "test-guest-credential-secret-with-32-bytes")
	checker := &fakeRecheckChecker{paid: true, err: nil}
	svc := recheckTestService(t, f, checker, auditor, 5)

	updated, err := svc.CancelExpiredOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatalf("paid order must skip close, got err=%v", err)
	}
	if updated.Status != constants.OrderStatusPaid {
		t.Fatalf("order status = %s, want paid (must not cancel)", updated.Status)
	}
	if cards := f.reservedCards(t); len(cards) != 1 {
		t.Fatalf("reserved cards = %d, want 1 (held for fulfillment)", len(cards))
	}
}

// 连续查证失败达到上限后仍然不关单：订单与卡保持原状，任务进入既有人工复核入口
// （冻结原因标记，后台任务列表可见）；上限之后的失败依旧不得触发关单。
func TestRecheckConsecutiveFailuresEscalateAfterLimit(t *testing.T) {
	const limit = 3
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-recheck-limit")
	order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-recheck-limit", "buyer@example.com"))
	if err != nil {
		t.Fatalf("checkout failed: %v", err)
	}
	expireOrder(t, f, order.ID)

	auditor := gptgormstore.New(f.db, "test-guest-credential-secret-with-32-bytes")
	checker := &fakeRecheckChecker{err: errors.New("gateway unreachable")}
	svc := recheckTestService(t, f, checker, auditor, limit)

	for i := 1; i <= limit; i++ {
		if _, err := svc.CancelExpiredOrder(context.Background(), order.ID); !errors.Is(err, ErrRecheckInconclusive) {
			t.Fatalf("call %d: err=%v, want ErrRecheckInconclusive", i, err)
		}
		reloaded := f.reloadOrder(t, order.ID)
		if reloaded.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("call %d: order status = %s, want pending_payment", i, reloaded.Status)
		}
		if cards := f.reservedCards(t); len(cards) != 1 {
			t.Fatalf("call %d: reserved cards = %d, want 1", i, len(cards))
		}
	}

	task := f.loadTask(t, order.ID)
	if n := f.countRecheckFailureEvents(t, task.ID); n != limit {
		t.Fatalf("failure events = %d, want %d", n, limit)
	}
	if task.FrozenReason != gptcontract.FreezeReasonRecheckInconclusive {
		t.Fatalf("frozen_reason = %q, want %q (escalate to review)", task.FrozenReason, gptcontract.FreezeReasonRecheckInconclusive)
	}

	// 上限之后再失败一轮：依旧不关单、不放卡，复核标记保留。
	if _, err := svc.CancelExpiredOrder(context.Background(), order.ID); !errors.Is(err, ErrRecheckInconclusive) {
		t.Fatalf("post-limit call: err=%v, want ErrRecheckInconclusive", err)
	}
	reloaded := f.reloadOrder(t, order.ID)
	if reloaded.Status != constants.OrderStatusPendingPayment {
		t.Fatalf("post-limit order status = %s, want pending_payment", reloaded.Status)
	}
	if cards := f.reservedCards(t); len(cards) != 1 {
		t.Fatalf("post-limit reserved cards = %d, want 1", len(cards))
	}
	again := f.loadTask(t, order.ID)
	if again.FrozenReason != gptcontract.FreezeReasonRecheckInconclusive {
		t.Fatalf("frozen reason = %q, want preserved", again.FrozenReason)
	}
}

// 留痕端口未装配时查证失败仍然 fail-closed，不得因缺端口放行关单。
func TestRecheckErrorAuditorMissingStillFailClosed(t *testing.T) {
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-recheck-noauditor")
	order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-recheck-noauditor", "buyer@example.com"))
	if err != nil {
		t.Fatalf("checkout failed: %v", err)
	}
	expireOrder(t, f, order.ID)

	checker := &fakeRecheckChecker{err: errors.New("gateway down")}
	svc := recheckTestService(t, f, checker, nil, 5)

	if _, err := svc.CancelExpiredOrder(context.Background(), order.ID); !errors.Is(err, ErrRecheckInconclusive) {
		t.Fatalf("err=%v, want ErrRecheckInconclusive", err)
	}
	reloaded := f.reloadOrder(t, order.ID)
	if reloaded.Status != constants.OrderStatusPendingPayment {
		t.Fatalf("order status = %s, want pending_payment", reloaded.Status)
	}
	if cards := f.reservedCards(t); len(cards) != 1 {
		t.Fatalf("reserved cards = %d, want 1", len(cards))
	}
}

// 新下单遇到同联系方式旧待付单时，未确认旧单未付前绝不能取消它或重复开单。
func TestSupersedeBlockedWhenOldOrderPaidOrRecheckInconclusive(t *testing.T) {
	cases := []struct {
		name    string
		checker *fakeRecheckChecker
		wantErr error
	}{
		{name: "paid", checker: &fakeRecheckChecker{paid: true}, wantErr: ErrRechargeOrderAlreadyPaid},
		{name: "inconclusive", checker: &fakeRecheckChecker{err: errors.New("gateway down")}, wantErr: ErrRechargeRecheckUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRechargeFixture(t, 15, nil, nil)
			f.addInternalCard(t, "PLUS", "fp-supersede-a")
			f.addInternalCard(t, "PLUS", "fp-supersede-b")
			first, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-supersede-first", "buyer@example.com"))
			if err != nil {
				t.Fatalf("first checkout failed: %v", err)
			}
			seedSession(t, f.db, seedSessionRef2, "browser-digest-001")

			svc := recheckTestService(t, f, tc.checker, nil, 5)
			secondInput := f.checkoutInput("PLUS", "req-supersede-second", "buyer@example.com")
			secondInput.SessionRef = seedSessionRef2
			if _, err := svc.CreateRechargeOrder(secondInput); !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v, want %v", err, tc.wantErr)
			}
			if reloaded := f.reloadOrder(t, first.ID); reloaded.Status != constants.OrderStatusPendingPayment {
				t.Fatalf("old order status = %s, want pending_payment", reloaded.Status)
			}
			if cards := f.reservedCards(t); len(cards) != 1 {
				t.Fatalf("old reserved card must stay untouched, got %d", len(cards))
			}
			if f.countTasks(t) != 1 {
				t.Fatalf("must not create new task when old order cannot be cancelled, got %d", f.countTasks(t))
			}
			if tc.checker.calls == 0 {
				t.Fatal("old order payment must be rechecked before supersede decision")
			}
		})
	}
}

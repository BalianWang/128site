package application_test

import (
	"context"
	"testing"
	"time"

	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	. "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"

	"github.com/dujiao-next/internal/constants"
)

// rechargeServiceWithProduct 用同一份数据重建订单服务，只替换装配期注入的充值商品 ID，
// 模拟"下架重启（0）"与"后台换成另一个商品（≠ 原 ID）"两种当前可售配置。
func rechargeServiceWithProduct(t *testing.T, f rechargeFixture, productID uint) *OrderService {
	t.Helper()
	return NewOrderService(OrderServiceOptions{
		OrderStore:        ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes"),
		ProductStore:      productgormstore.NewProductStore(f.db),
		ProductSKUStore:   productgormstore.NewSKUStore(f.db),
		PromotionRepo:     noopPromotionRepo{},
		Queue:             f.queue,
		ExpireMinutes:     15,
		RechargeProductID: productID,
	})
}

// expireOrder 把父单与子单的到期时间推到过去，等价于排队消息送达时的超时关单。
func expireOrder(t *testing.T, f rechargeFixture, orderID uint) {
	t.Helper()
	past := time.Now().Add(-time.Minute)
	var children []orderdomain.Order
	if err := f.db.Where("parent_id = ?", orderID).Find(&children).Error; err != nil {
		t.Fatalf("list children failed: %v", err)
	}
	if err := f.db.Model(&orderdomain.Order{}).Where("id = ? OR parent_id = ?", orderID, orderID).
		Update("expires_at", past).Error; err != nil {
		t.Fatalf("expire order failed: %v", err)
	}
	if len(children) != 1 {
		t.Fatalf("expected one child order, got %d", len(children))
	}
}

// 下架重启或换商品后，历史待付单仍必须能按时关单、释放预占卡、关闭任务；
// 当前可售配置只限制新售（缺陷 N12）。重复关单不得重复释放库存。
func TestReAuditExpiredCancelSurvivesProductConfigChange(t *testing.T) {
	cases := []struct {
		name      string
		productID func(rechargeFixture) uint
	}{
		{name: "product_unlisted_restart", productID: func(rechargeFixture) uint { return 0 }},
		{name: "product_switched", productID: func(rechargeFixture) uint { return 999 }},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			f := newRechargeFixture(t, 15, nil, nil)
			f.addInternalCard(t, "PLUS", "fp-n12-"+tc.name)
			order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-n12-"+tc.name, "buyer@example.com"))
			if err != nil {
				t.Fatalf("checkout failed: %v", err)
			}
			if cards := f.reservedCards(t); len(cards) != 1 {
				t.Fatalf("expected one reserved card, got %d", len(cards))
			}
			expireOrder(t, f, order.ID)

			svc := rechargeServiceWithProduct(t, f, tc.productID(f))
			updated, err := svc.CancelExpiredOrder(context.Background(), order.ID)
			if err != nil {
				t.Fatalf("expired cancel must not be blocked by current product config: %v", err)
			}
			if updated.Status != constants.OrderStatusCanceled {
				t.Fatalf("order status = %s, want canceled", updated.Status)
			}

			var task gptdomain.Task
			if err := f.db.Where("parent_order_id = ?", order.ID).First(&task).Error; err != nil {
				t.Fatalf("reload task failed: %v", err)
			}
			if task.Status != gptdomain.StatusClosed {
				t.Fatalf("task status = %s, want closed", task.Status)
			}
			var cards []cardsecretdomain.Secret
			if err := f.db.Where("fingerprint = ?", "fp-n12-"+tc.name).Find(&cards).Error; err != nil {
				t.Fatalf("list cards failed: %v", err)
			}
			if len(cards) != 1 || cards[0].Status != cardsecretdomain.StatusAvailable || cards[0].OrderID != nil {
				t.Fatalf("reserved card must be released exactly once: %+v", cards)
			}

			// 重复关单：幂等返回，不得再次释放库存或改写订单。
			again, err := svc.CancelExpiredOrder(context.Background(), order.ID)
			if err != nil {
				t.Fatalf("repeat cancel must be idempotent: %v", err)
			}
			if again.Status != constants.OrderStatusCanceled {
				t.Fatalf("repeat cancel changed status to %s", again.Status)
			}
			var after []cardsecretdomain.Secret
			if err := f.db.Where("fingerprint = ?", "fp-n12-"+tc.name).Find(&after).Error; err != nil {
				t.Fatalf("reload cards failed: %v", err)
			}
			if len(after) != 1 || after[0].Status != cardsecretdomain.StatusAvailable {
				t.Fatalf("card released twice or mutated: %+v", after)
			}
		})
	}
}

// 关单只看订单自己的明细快照，但快照本身必须自洽：明细被改成非单品 / 数量≠1 / 无 SKU
// 时宁可冻结也不能照常释放，否则一条脏单就能把别人的库存结构带坏（缺陷 N12 守卫）。
func TestReAuditExpiredCancelRejectsDirtySnapshot(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, f rechargeFixture, childID uint)
	}{
		{
			name: "quantity_not_one",
			mutate: func(t *testing.T, f rechargeFixture, childID uint) {
				t.Helper()
				if err := f.db.Model(&orderdomain.OrderItem{}).Where("order_id = ?", childID).
					Update("quantity", 2).Error; err != nil {
					t.Fatalf("dirty quantity failed: %v", err)
				}
			},
		},
		{
			name: "missing_sku_id",
			mutate: func(t *testing.T, f rechargeFixture, childID uint) {
				t.Helper()
				if err := f.db.Model(&orderdomain.OrderItem{}).Where("order_id = ?", childID).
					Update("sku_id", 0).Error; err != nil {
					t.Fatalf("dirty sku id failed: %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			f := newRechargeFixture(t, 15, nil, nil)
			f.addInternalCard(t, "PLUS", "fp-n12-dirty-"+tc.name)
			order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-n12-dirty-"+tc.name, "buyer@example.com"))
			if err != nil {
				t.Fatalf("checkout failed: %v", err)
			}
			if len(order.Children) != 1 {
				t.Fatalf("expected one child, got %d", len(order.Children))
			}
			tc.mutate(t, f, order.Children[0].ID)
			expireOrder(t, f, order.ID)

			svc := rechargeServiceWithProduct(t, f, 0)
			if _, err := svc.CancelExpiredOrder(context.Background(), order.ID); err == nil {
				t.Fatal("dirty order snapshot must be frozen, not cancelled")
			}
			var task gptdomain.Task
			if err := f.db.Where("parent_order_id = ?", order.ID).First(&task).Error; err != nil {
				t.Fatalf("reload task failed: %v", err)
			}
			if task.Status != gptdomain.StatusPendingPayment {
				t.Fatalf("task status = %s, want pending_payment", task.Status)
			}
			if cards := f.reservedCards(t); len(cards) != 1 {
				t.Fatalf("reserved card must stay held, got %d", len(cards))
			}
		})
	}
}

// 任务已不在待付时关单必须冻结（预检查与 claim CAS 双保险都不能放行），
// 卡不得被释放（缺陷 N12 守卫）。
func TestReAuditExpiredCancelRejectsAdvanceTask(t *testing.T) {
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-n12-advanced")
	order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-n12-advanced", "buyer@example.com"))
	if err != nil {
		t.Fatalf("checkout failed: %v", err)
	}
	if err := f.db.Model(&gptdomain.Task{}).Where("parent_order_id = ?", order.ID).
		Update("status", gptdomain.StatusAwaitingAuth).Error; err != nil {
		t.Fatalf("advance task failed: %v", err)
	}
	expireOrder(t, f, order.ID)

	svc := rechargeServiceWithProduct(t, f, 0)
	if _, err := svc.CancelExpiredOrder(context.Background(), order.ID); err == nil {
		t.Fatal("advanced task must not be cancelled as expired")
	}
	var task gptdomain.Task
	if err := f.db.Where("parent_order_id = ?", order.ID).First(&task).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	if task.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("task status mutated to %s", task.Status)
	}
	if cards := f.reservedCards(t); len(cards) != 1 {
		t.Fatalf("reserved card must stay held, got %d", len(cards))
	}
}

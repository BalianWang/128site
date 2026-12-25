package application_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	. "github.com/dujiao-next/internal/modules/order/application"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"

	"github.com/dujiao-next/internal/constants"
)

// rechargeServiceWithProduct 用同一份数据重建订单服务，只替换装配期注入的充值商品 ID，
// 模拟"下架重启（0）"与"后台换成另一个商品（≠ 原 ID）"两种当前可售配置。
func rechargeServiceWithProduct(t *testing.T, f rechargeFixture, productID uint) *OrderService {
	t.Helper()
	svc := NewOrderService(OrderServiceOptions{
		OrderStore:        ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes"),
		ProductStore:      productgormstore.NewProductStore(f.db),
		ProductSKUStore:   productgormstore.NewSKUStore(f.db),
		PromotionRepo:     noopPromotionRepo{},
		Queue:             f.queue,
		ExpireMinutes:     15,
		RechargeProductID: productID,
	})
	svc.SetRechargeCollectability(allowRechargeCollectability{})
	return svc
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

// 下单事务必须拿到同序行锁端口：卡密装配不提供锁能力时必须 fail-closed，
// 不能在"没加锁"的情况下照旧按旧编码/旧价落单（缺陷 N13）。
func TestReAuditCheckoutRequiresSKULockPort(t *testing.T) {
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-n13-nolock")
	store := noLockStore{Store: ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes")}
	svc := NewOrderService(OrderServiceOptions{
		OrderStore:        store,
		ProductStore:      productgormstore.NewProductStore(f.db),
		ProductSKUStore:   productgormstore.NewSKUStore(f.db),
		PromotionRepo:     noopPromotionRepo{},
		Queue:             f.queue,
		ExpireMinutes:     15,
		RechargeProductID: f.product.ID,
	})
	svc.SetRechargeCollectability(allowRechargeCollectability{})
	if _, err := svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-n13-nolock", "buyer@example.com")); !errors.Is(err, ErrRechargeTxAdapterMissing) {
		t.Fatalf("missing SKU lock port must fail closed, got %v", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("failed checkout must not leave orders: %d", n)
	}
	if cards := f.reservedCards(t); len(cards) != 0 {
		t.Fatalf("failed checkout must not reserve cards: %d", len(cards))
	}
}

// 真实交错时序（SQLite 顺序仿真）：锁外解析读到旧编码后，并发改绑事务立即提交，
// 锁内重读必须看到新编码并拒绝——旧请求不能把"PLUS"的意图落成改绑后的套餐（缺陷 N13）。
// 第二个子例把编码改到另一条白名单内套餐：下游归一化不会拒绝，只有锁内编码一致性判定
// 能识别"旧意图被落成新套餐"，用来单独钉住这一层（复审观察 5.2）。
func TestReAuditCheckoutRejectsRecodedPlan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rebind func(f rechargeFixture, repo productcontract.SKURepository)
	}{
		{name: "renamed_off_whitelist", rebind: func(f rechargeFixture, repo productcontract.SKURepository) {
			bound := f.skus["PLUS"]
			bound.SKUCode = "PRO20-RENAMED"
			if err := repo.Update(&bound); err != nil {
				t.Fatalf("concurrent rename failed: %v", err)
			}
		}},
		{name: "rebound_to_whitelisted_plan", rebind: func(f rechargeFixture, repo productcontract.SKURepository) {
			// 先把原 PRO5 让位（避免编码唯一索引冲突），再把 PLUS 行改成 PRO5：
			// 语义等价于后台把本 SKU 改绑成另一个真实可售套餐。
			shadow := f.skus["PRO5"]
			shadow.SKUCode = "PRO5-SHADOW"
			if err := repo.Update(&shadow); err != nil {
				t.Fatalf("shadow rename failed: %v", err)
			}
			bound := f.skus["PLUS"]
			bound.SKUCode = "PRO5"
			if err := repo.Update(&bound); err != nil {
				t.Fatalf("concurrent rebind failed: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRechargeFixture(t, 15, nil, nil)
			f.addInternalCard(t, "PLUS", "fp-n13-recoded-"+tc.name)
			store := interleavedStore{
				Store: ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes"),
				skus: func(repo productcontract.SKURepository) productcontract.SKURepository {
					return &hookSKURepository{SKURepository: repo, afterLookup: func() { tc.rebind(f, repo) }}
				},
			}
			svc := NewOrderService(OrderServiceOptions{
				OrderStore:        store,
				ProductStore:      productgormstore.NewProductStore(f.db),
				ProductSKUStore:   productgormstore.NewSKUStore(f.db),
				PromotionRepo:     noopPromotionRepo{},
				Queue:             f.queue,
				ExpireMinutes:     15,
				RechargeProductID: f.product.ID,
			})
			svc.SetRechargeCollectability(allowRechargeCollectability{})
			if _, err := svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-n13-recoded-"+tc.name, "buyer@example.com")); !errors.Is(err, ErrProductSKUInvalid) {
				t.Fatalf("locked re-read must reject the recoded plan, got %v", err)
			}
			if n := f.countOrders(t); n != 0 {
				t.Fatalf("rejected checkout must not create orders: %d", n)
			}
			if cards := f.reservedCards(t); len(cards) != 0 {
				t.Fatalf("rejected checkout must not reserve cards: %d", len(cards))
			}
		})
	}
}

// 真实交错时序：锁外解析读到旧价后并发改价提交，落单必须用锁内重读的新价（缺陷 N13）。
func TestReAuditCheckoutUsesLockedPrice(t *testing.T) {
	f := newRechargeFixture(t, 15, nil, nil)
	f.addInternalCard(t, "PLUS", "fp-n13-price")
	store := interleavedStore{
		Store: ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes"),
		skus: func(repo productcontract.SKURepository) productcontract.SKURepository {
			return &hookSKURepository{SKURepository: repo, afterLookup: func() {
				bound := f.skus["PLUS"]
				bound.PriceAmount = money.FromDecimal(decimal.NewFromInt(250))
				if err := repo.Update(&bound); err != nil {
					t.Fatalf("concurrent repricing failed: %v", err)
				}
			}}
		},
	}
	svc := NewOrderService(OrderServiceOptions{
		OrderStore:        store,
		ProductStore:      productgormstore.NewProductStore(f.db),
		ProductSKUStore:   productgormstore.NewSKUStore(f.db),
		PromotionRepo:     noopPromotionRepo{},
		Queue:             f.queue,
		ExpireMinutes:     15,
		RechargeProductID: f.product.ID,
	})
	svc.SetRechargeCollectability(allowRechargeCollectability{})
	input := f.checkoutInput("", "req-n13-price", "buyer@example.com")
	input.SKUID = strconv.FormatUint(uint64(f.skus["PLUS"].ID), 10)
	order, err := svc.CreateRechargeOrder(input)
	if err != nil {
		t.Fatalf("checkout with locked repricing failed: %v", err)
	}
	if !order.TotalAmount.Equal(decimal.NewFromInt(250)) {
		t.Fatalf("order must be priced from the locked re-read (250), got %s", order.TotalAmount.String())
	}
}

// interleavedStore / hookSKURepository 在事务内第一次解析套餐之后立刻执行一个副作用，
// 用来复现"解析与加锁之间被并发事务提交"的交错，不改动被测代码路径。
type interleavedStore struct {
	ordercontract.Store
	skus func(productcontract.SKURepository) productcontract.SKURepository
}

func (s interleavedStore) WithinTransaction(fn func(ordercontract.Transaction) error) error {
	return s.Store.WithinTransaction(func(tx ordercontract.Transaction) error {
		return fn(hookTx{Transaction: tx, skus: s.skus(tx.ProductSKUs())})
	})
}

type hookTx struct {
	ordercontract.Transaction
	skus productcontract.SKURepository
}

func (t hookTx) ProductSKUs() productcontract.SKURepository { return t.skus }

// 事务窄端口断言（gptcontract.RechargeTx / rechargeSecretsTx）落在包裹后的 tx 上，
// 必须原样转发，否则会被误判成装配缺口。
func (t hookTx) Recharge() gptcontract.Store {
	return any(t.Transaction).(gptcontract.RechargeTx).Recharge()
}

func (t hookTx) RechargeSecrets() cardsecretcontract.RechargeRepository {
	return any(t.Transaction).(rechargeSecretsPort).RechargeSecrets()
}

// rechargeSecretsPort 复刻订单事务的充值卡密窄端口，用于在包裹事务上原样转发。
type rechargeSecretsPort interface {
	RechargeSecrets() cardsecretcontract.RechargeRepository
}

type hookSKURepository struct {
	productcontract.SKURepository
	afterLookup func()
	fired       bool
}

func (r *hookSKURepository) fire() {
	if r.fired {
		return
	}
	r.fired = true
	if r.afterLookup != nil {
		r.afterLookup()
	}
}

func (r *hookSKURepository) GetByProductAndCode(productID uint, skuCode string) (*productdomain.ProductSKU, error) {
	sku, err := r.SKURepository.GetByProductAndCode(productID, skuCode)
	r.fire()
	return sku, err
}

func (r *hookSKURepository) GetByID(id uint) (*productdomain.ProductSKU, error) {
	sku, err := r.SKURepository.GetByID(id)
	r.fire()
	return sku, err
}

// noLockStore / noLockTx 把同事务卡密仓储换成不提供 SKU 行锁能力的替身，
// 用来证明下单路径在装配缺口下 fail-closed。
type noLockStore struct {
	ordercontract.Store
}

func (s noLockStore) WithinTransaction(fn func(ordercontract.Transaction) error) error {
	return s.Store.WithinTransaction(func(tx ordercontract.Transaction) error {
		return fn(noLockTx{Transaction: tx})
	})
}

type noLockTx struct {
	ordercontract.Transaction
}

func (t noLockTx) CardSecrets() cardsecretcontract.Repository {
	return plainCardSecretRepo{Repository: t.Transaction.CardSecrets()}
}

// 其余窄端口原样转发：本用例只让 SKU 行锁端口缺失，避免被更早的装配断言顶掉（假绿）。
func (t noLockTx) Recharge() gptcontract.Store {
	return any(t.Transaction).(gptcontract.RechargeTx).Recharge()
}

func (t noLockTx) RechargeSecrets() cardsecretcontract.RechargeRepository {
	return any(t.Transaction).(rechargeSecretsPort).RechargeSecrets()
}

// plainCardSecretRepo 只保留基础仓储能力，不实现 SKUBindingLocker。
type plainCardSecretRepo struct {
	cardsecretcontract.Repository
}

// 隔离后的预留卡必须仍被关单看见：完整占卡关系里就是一张，必须能按时关单、释放占卡，
// 且隔离标记保留（回池不等于可售）；"隔离 + 正常"两张属存量不一致，必须拒绝关单
// 而不是把两张误判成唯一一张后只放一张（缺陷 N14）。
func TestReAuditExpiredCancelHandlesQuarantinedHold(t *testing.T) {
	cases := []struct {
		name string
		// setup 在关单前把占卡弄成目标状态；返回期望的关单结果与期望的卡状态。
		setup func(t *testing.T, f rechargeFixture, hold cardsecretdomain.Secret) (wantCancelErr bool, wantStatuses map[uint]string)
	}{
		{
			name: "only_quarantined",
			setup: func(t *testing.T, f rechargeFixture, hold cardsecretdomain.Secret) (bool, map[uint]string) {
				quarantineCard(t, f, hold.ID)
				return false, map[uint]string{hold.ID: cardsecretdomain.StatusAvailable}
			},
		},
		{
			name: "quarantined_plus_normal",
			setup: func(t *testing.T, f rechargeFixture, hold cardsecretdomain.Secret) (bool, map[uint]string) {
				quarantineCard(t, f, hold.ID)
				// 存量不一致：同一子单上还有第二张正常占卡（历史上多分配过）。
				extra := seedExtraReservedCard(t, f, hold)
				return true, map[uint]string{
					hold.ID:  cardsecretdomain.StatusReserved,
					extra.ID: cardsecretdomain.StatusReserved,
				}
			},
		},
		{
			name: "single_normal",
			setup: func(t *testing.T, f rechargeFixture, hold cardsecretdomain.Secret) (bool, map[uint]string) {
				return false, map[uint]string{hold.ID: cardsecretdomain.StatusAvailable}
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			f := newRechargeFixture(t, 15, nil, nil)
			f.addInternalCard(t, "PLUS", "fp-n14-"+tc.name)
			order, err := f.svc.CreateRechargeOrder(f.checkoutInput("PLUS", "req-n14-"+tc.name, "buyer@example.com"))
			if err != nil {
				t.Fatalf("checkout failed: %v", err)
			}
			holds := f.reservedCards(t)
			if len(holds) != 1 {
				t.Fatalf("expected one reserved card, got %d", len(holds))
			}
			wantCancelErr, wantStatuses := tc.setup(t, f, holds[0])
			expireOrder(t, f, order.ID)

			_, err = f.svc.CancelExpiredOrder(context.Background(), order.ID)
			if wantCancelErr {
				if err == nil {
					t.Fatal("ambiguous multi-hold order must be frozen, not cancelled")
				}
			} else if err != nil {
				t.Fatalf("quarantined hold must not block expiry cancel: %v", err)
			}

			for cardID, want := range wantStatuses {
				var after cardsecretdomain.Secret
				if err := f.db.Where("id = ?", cardID).First(&after).Error; err != nil {
					t.Fatalf("reload card %d failed: %v", cardID, err)
				}
				if after.Status != want {
					t.Fatalf("card %d status = %s, want %s", cardID, after.Status, want)
				}
				if want == cardsecretdomain.StatusAvailable && after.OrderID != nil {
					t.Fatalf("released card %d must drop order_id, got %v", cardID, *after.OrderID)
				}
			}

			// 隔离标记必须保留：回池不等于可售，处置依据不能丢。
			var quarantined cardsecretdomain.Secret
			if err := f.db.Where("id = ?", holds[0].ID).First(&quarantined).Error; err != nil {
				t.Fatalf("reload hold failed: %v", err)
			}
			if tc.name == "single_normal" {
				if quarantined.QuarantinedAt != nil {
					t.Fatal("normal hold must stay unquarantined")
				}
			} else if quarantined.QuarantinedAt == nil {
				t.Fatal("quarantined card must keep its quarantine marker after release")
			}

			if !wantCancelErr {
				var closed gptdomain.Task
				if err := f.db.Where("parent_order_id = ?", order.ID).First(&closed).Error; err != nil {
					t.Fatalf("reload task failed: %v", err)
				}
				if closed.Status != gptdomain.StatusClosed {
					t.Fatalf("task status = %s, want closed", closed.Status)
				}
			}
		})
	}
}

// quarantineCard 把占卡标记为隔离（后台处置动作）。
func quarantineCard(t *testing.T, f rechargeFixture, cardID uint) {
	t.Helper()
	if err := f.db.Model(&cardsecretdomain.Secret{}).Where("id = ?", cardID).
		Update("quarantined_at", time.Now().UTC()).Error; err != nil {
		t.Fatalf("quarantine card failed: %v", err)
	}
}

// seedExtraReservedCard 造一张同样挂在该子单上的正常占卡，复现"隔离 + 正常"的存量不一致。
func seedExtraReservedCard(t *testing.T, f rechargeFixture, hold cardsecretdomain.Secret) cardsecretdomain.Secret {
	t.Helper()
	now := time.Now().UTC()
	orderID := uint(0)
	if hold.OrderID != nil {
		orderID = *hold.OrderID
	}
	extra := cardsecretdomain.Secret{
		ProductID:  hold.ProductID,
		SKUID:      hold.SKUID,
		Secret:     "sealed-ciphertext-fp-n14-extra",
		Status:     cardsecretdomain.StatusReserved,
		Purpose:    cardsecretdomain.PurposeRecharge,
		OrderID:    &orderID,
		ReservedAt: &now,
		Fingerprint: func() *string {
			fp := "fp-n14-extra"
			return &fp
		}(),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := f.db.Create(&extra).Error; err != nil {
		t.Fatalf("create extra reserved card failed: %v", err)
	}
	return extra
}

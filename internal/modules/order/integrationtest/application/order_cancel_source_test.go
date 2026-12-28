package application_test

import (
	"context"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	coupongormstore "github.com/dujiao-next/internal/modules/coupon/infrastructure/gormstore"
	. "github.com/dujiao-next/internal/modules/order/application"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"

	"gorm.io/gorm"
)

// assertCancelSourceColumnExists 校验迁移后 orders.cancel_source 列存在。
func assertCancelSourceColumnExists(t *testing.T, db *gorm.DB) {
	t.Helper()
	if !db.Migrator().HasColumn(&orderdomain.Order{}, "cancel_source") {
		t.Fatalf("expected orders.cancel_source column to be migrated")
	}
}

// createCancelSourceOrderFamily 创建一个带单个子单的待支付父订单，返回父单。
func createCancelSourceOrderFamily(t *testing.T, db *gorm.DB, orderNoPrefix string, userID uint, now time.Time) *orderdomain.Order {
	t.Helper()
	parent := newPendingOrderForCancel(orderNoPrefix+"-P", userID, nil, now)
	if err := db.Create(parent).Error; err != nil {
		t.Fatalf("create parent order failed: %v", err)
	}
	child := newPendingOrderForCancel(orderNoPrefix+"-C", userID, &parent.ID, now)
	if err := db.Create(child).Error; err != nil {
		t.Fatalf("create child order failed: %v", err)
	}
	return parent
}

// newCancelSourceOrderService 装配与取消集成测试一致的订单服务与存储。
func newCancelSourceOrderService(t *testing.T, db *gorm.DB) (*OrderService, *ordergormstore.Store) {
	t.Helper()
	store := ordergormstore.New(db, "test-guest-credential-secret-with-32-bytes")
	svc := NewOrderService(OrderServiceOptions{
		OrderStore:       store,
		ProductStore:     productgormstore.NewProductStore(db),
		ProductSKUStore:  productgormstore.NewSKUStore(db),
		CouponStore:      coupongormstore.New(db),
		CouponUsageStore: coupongormstore.NewUsageStore(db),
	})
	return svc, store
}

// assertFamilyCancelSource 校验父单与全部子单的取消来源。
func assertFamilyCancelSource(t *testing.T, order *orderdomain.Order, want string) {
	t.Helper()
	if order == nil {
		t.Fatalf("expected non-nil order")
	}
	if order.CancelSource != want {
		t.Fatalf("parent order %d cancel_source = %q, want %q", order.ID, order.CancelSource, want)
	}
	for i, child := range order.Children {
		if child.CancelSource != want {
			t.Fatalf("child[%d] order %d cancel_source = %q, want %q", i, child.ID, child.CancelSource, want)
		}
	}
}

// reloadCancelSourceFamily 重新读取父单及其子单。
func reloadCancelSourceFamily(t *testing.T, store *ordergormstore.Store, orderID uint) *orderdomain.Order {
	t.Helper()
	got, err := store.GetByID(orderID)
	if err != nil {
		t.Fatalf("reload order %d failed: %v", orderID, err)
	}
	if got == nil {
		t.Fatalf("order %d not found after cancel", orderID)
	}
	return got
}

func TestCancelOrderRecordsBuyerCancelSource(t *testing.T) {
	db := setupCancelPaymentTestDB(t, "cancel_source_buyer")
	assertCancelSourceColumnExists(t, db)

	now := time.Now()
	const userID uint = 42
	parent := createCancelSourceOrderFamily(t, db, "CS-BUYER", userID, now)
	svc, store := newCancelSourceOrderService(t, db)

	updated, err := svc.CancelOrder(parent.ID, userID)
	if err != nil {
		t.Fatalf("CancelOrder failed: %v", err)
	}
	assertFamilyCancelSource(t, updated, constants.OrderCancelSourceBuyer)

	reloaded := reloadCancelSourceFamily(t, store, parent.ID)
	assertFamilyCancelSource(t, reloaded, constants.OrderCancelSourceBuyer)
}

func TestCancelExpiredOrderRecordsExpiredCancelSource(t *testing.T) {
	db := setupCancelPaymentTestDB(t, "cancel_source_expired")
	assertCancelSourceColumnExists(t, db)

	now := time.Now()
	const userID uint = 42
	parent := createCancelSourceOrderFamily(t, db, "CS-EXPIRED", userID, now)
	expiresAt := now.Add(-time.Hour)
	if err := db.Model(&orderdomain.Order{}).Where("id = ?", parent.ID).
		Update("expires_at", expiresAt).Error; err != nil {
		t.Fatalf("mark order expired failed: %v", err)
	}
	svc, store := newCancelSourceOrderService(t, db)

	updated, err := svc.CancelExpiredOrder(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("CancelExpiredOrder failed: %v", err)
	}
	assertFamilyCancelSource(t, updated, constants.OrderCancelSourceExpired)

	reloaded := reloadCancelSourceFamily(t, store, parent.ID)
	assertFamilyCancelSource(t, reloaded, constants.OrderCancelSourceExpired)
}

func TestAdminCancelRecordsAdminCancelSource(t *testing.T) {
	t.Run("parent_with_children", func(t *testing.T) {
		db := setupCancelPaymentTestDB(t, "cancel_source_admin_family")
		assertCancelSourceColumnExists(t, db)

		now := time.Now()
		parent := createCancelSourceOrderFamily(t, db, "CS-ADMIN-FAMILY", 0, now)
		svc, store := newCancelSourceOrderService(t, db)

		updated, err := svc.UpdateOrderStatus(parent.ID, constants.OrderStatusCanceled)
		if err != nil {
			t.Fatalf("UpdateOrderStatus(parent) failed: %v", err)
		}
		assertFamilyCancelSource(t, updated, constants.OrderCancelSourceAdmin)

		reloaded := reloadCancelSourceFamily(t, store, parent.ID)
		assertFamilyCancelSource(t, reloaded, constants.OrderCancelSourceAdmin)
	})

	t.Run("single_order", func(t *testing.T) {
		db := setupCancelPaymentTestDB(t, "cancel_source_admin_single")
		assertCancelSourceColumnExists(t, db)

		now := time.Now()
		order := newPendingOrderForCancel("CS-ADMIN-SINGLE", 0, nil, now)
		if err := db.Create(order).Error; err != nil {
			t.Fatalf("create single order failed: %v", err)
		}
		svc, store := newCancelSourceOrderService(t, db)

		updated, err := svc.UpdateOrderStatus(order.ID, constants.OrderStatusCanceled)
		if err != nil {
			t.Fatalf("UpdateOrderStatus(single) failed: %v", err)
		}
		assertFamilyCancelSource(t, updated, constants.OrderCancelSourceAdmin)

		reloaded := reloadCancelSourceFamily(t, store, order.ID)
		assertFamilyCancelSource(t, reloaded, constants.OrderCancelSourceAdmin)
	})
}

func TestReopenCanceledOrderClearsCancelSource(t *testing.T) {
	db := setupCancelPaymentTestDB(t, "cancel_source_reopen")
	assertCancelSourceColumnExists(t, db)

	now := time.Now()
	const userID uint = 42
	parent := createCancelSourceOrderFamily(t, db, "CS-REOPEN", userID, now)
	svc, store := newCancelSourceOrderService(t, db)

	canceled, err := svc.CancelOrder(parent.ID, userID)
	if err != nil {
		t.Fatalf("CancelOrder failed: %v", err)
	}
	assertFamilyCancelSource(t, canceled, constants.OrderCancelSourceBuyer)

	reopenAt := now.Add(time.Minute)
	if err := store.WithinTransaction(func(tx ordercontract.Transaction) error {
		return ReopenCanceledOrderInTx(tx, canceled, reopenAt)
	}); err != nil {
		t.Fatalf("ReopenCanceledOrderInTx failed: %v", err)
	}

	if canceled.CancelSource != "" {
		t.Fatalf("in-memory parent cancel_source = %q, want empty after reopen", canceled.CancelSource)
	}
	if canceled.CanceledAt != nil {
		t.Fatalf("in-memory parent canceled_at = %v, want nil after reopen", canceled.CanceledAt)
	}
	if canceled.Status != constants.OrderStatusPendingPayment {
		t.Fatalf("in-memory parent status = %q, want %q", canceled.Status, constants.OrderStatusPendingPayment)
	}
	for i, child := range canceled.Children {
		if child.CancelSource != "" {
			t.Fatalf("in-memory child[%d] cancel_source = %q, want empty", i, child.CancelSource)
		}
		if child.CanceledAt != nil {
			t.Fatalf("in-memory child[%d] canceled_at = %v, want nil", i, child.CanceledAt)
		}
		if child.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("in-memory child[%d] status = %q, want %q", i, child.Status, constants.OrderStatusPendingPayment)
		}
	}

	reloaded := reloadCancelSourceFamily(t, store, parent.ID)
	if reloaded.CancelSource != "" || reloaded.CanceledAt != nil || reloaded.Status != constants.OrderStatusPendingPayment {
		t.Fatalf("reloaded parent after reopen = source %q canceledAt %v status %q",
			reloaded.CancelSource, reloaded.CanceledAt, reloaded.Status)
	}
	for i, child := range reloaded.Children {
		if child.CancelSource != "" || child.CanceledAt != nil || child.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("reloaded child[%d] after reopen = source %q canceledAt %v status %q",
				i, child.CancelSource, child.CanceledAt, child.Status)
		}
	}
}

func TestHistoricalCanceledOrderHasEmptyCancelSource(t *testing.T) {
	db := setupCancelPaymentTestDB(t, "cancel_source_historical")
	assertCancelSourceColumnExists(t, db)

	now := time.Now()
	order := newPendingOrderForCancel("CS-HISTORICAL", 0, nil, now)
	order.Status = constants.OrderStatusCanceled
	order.CanceledAt = &now
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create historical canceled order failed: %v", err)
	}
	// 模拟升级前已存在的取消行：来源列保持空串，P1 不做回溯补写。
	if err := db.Exec("UPDATE orders SET cancel_source = '' WHERE id = ?", order.ID).Error; err != nil {
		t.Fatalf("force empty cancel_source failed: %v", err)
	}

	store := ordergormstore.New(db, "test-guest-credential-secret-with-32-bytes")
	reloaded := reloadCancelSourceFamily(t, store, order.ID)
	if reloaded.CancelSource != "" {
		t.Fatalf("historical canceled order cancel_source = %q, want empty (no backfill)", reloaded.CancelSource)
	}
}

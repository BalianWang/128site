package application_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	coupondomain "github.com/dujiao-next/internal/modules/coupon/domain"
	coupongormstore "github.com/dujiao-next/internal/modules/coupon/infrastructure/gormstore"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"

	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/gorm"
)

// setupExpireSweepDB 创建独立文件型 SQLite：WAL 与 busy_timeout 用于并发/事务测试，
// 每个用例使用 t.TempDir 下的唯一文件，避免共享内存库互相污染。
func setupExpireSweepDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "order_expire_sweep.db") +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&orderdomain.Order{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func createExpireSweepOrder(t *testing.T, db *gorm.DB, order *orderdomain.Order) {
	t.Helper()
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order %s failed: %v", order.OrderNo, err)
	}
}

func assertExpireSweepOrderIDs(t *testing.T, got, want []uint) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("order ids = %v (len %d), want %v (len %d)", got, len(got), want, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order ids = %v, want %v (mismatch at index %d: got %d want %d)",
				got, want, i, got[i], want[i])
		}
	}
}

// TestListExpiredPendingParentOrdersFiltersAndPaginates 验证游标查询的粗过滤条件、
// 游标翻页、limit 缺省钳制；SQL 不比较 expires_at 与当前时间，因此未来到期单也会被查出。
func TestListExpiredPendingParentOrdersFiltersAndPaginates(t *testing.T) {
	db := setupExpireSweepDB(t)
	now := time.Now()

	pastExpiry := now.Add(-time.Hour)
	futureExpiry := now.Add(time.Hour)

	// ID1：已过期的待支付父单。
	parentPast := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-PAST", 1001, nil, now)
	parentPast.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, parentPast)

	// ID2：未来到期的待支付父单；查询不做时间过滤，必须同样返回。
	parentFuture := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-FUTURE", 1002, nil, now)
	parentFuture.ExpiresAt = &futureExpiry
	createExpireSweepOrder(t, db, parentFuture)

	// ID3：已取消父单，状态不匹配。
	canceledParent := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-CANCELED", 1003, nil, now)
	canceledParent.Status = constants.OrderStatusCanceled
	canceledParent.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, canceledParent)

	// ID4：待支付子单，parent_id 非空。
	child := newPendingOrderForCancel("EXPIRE-SWEEP-CHILD-OF-1", 1004, &parentPast.ID, now)
	child.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, child)

	// ID5：gpt_recharge 充值专用父单，业务类型不匹配。
	gptRechargeParent := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-GPT", 1005, nil, now)
	gptRechargeParent.BizType = constants.FulfillmentTypeGPTRecharge
	gptRechargeParent.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, gptRechargeParent)

	// ID6：软删除的待支付父单。
	deletedParent := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-DELETED", 1006, nil, now)
	deletedParent.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, deletedParent)

	// Order.DeletedAt 是普通 *time.Time（非 gorm.DeletedAt），GORM 不会自动软删除，
	// db.Delete 会物理删除该行，导致 deleted_at IS NULL 断言失真；必须显式写删除时间。
	if err := db.Model(&orderdomain.Order{}).
		Where("id = ?", deletedParent.ID).
		Update("deleted_at", time.Now()).Error; err != nil {
		t.Fatalf("soft delete order %d failed: %v", deletedParent.ID, err)
	}

	store := ordergormstore.New(db, "test-expire-sweep-secret-with-32-bytes")

	// 第一页：limit=2，按 id ASC 只返回 ID1、ID2（含未来到期单，证明无 SQL 时间过滤）。
	gotFirstPage, err := store.ListExpiredPendingParentOrders(0, 2)
	if err != nil {
		t.Fatalf("first page query failed: %v", err)
	}
	assertExpireSweepOrderIDs(t, gotFirstPage, []uint{parentPast.ID, parentFuture.ID})

	// 第二页：游标推进到 ID2 后没有更多匹配行，返回空切片且不报错。
	gotSecondPage, err := store.ListExpiredPendingParentOrders(parentFuture.ID, 2)
	if err != nil {
		t.Fatalf("second page query failed: %v", err)
	}
	if len(gotSecondPage) != 0 {
		t.Fatalf("second page ids = %v, want empty", gotSecondPage)
	}

	// limit=0 必须在应用层钳制为默认值 100；GORM 直接 Limit(0) 会生成 LIMIT 0。
	gotDefaultLimit, err := store.ListExpiredPendingParentOrders(0, 0)
	if err != nil {
		t.Fatalf("default limit query failed: %v", err)
	}
	assertExpireSweepOrderIDs(t, gotDefaultLimit, []uint{parentPast.ID, parentFuture.ID})
}

// setupExpireSweepFullDB 迁移扫单取消链路会写入的订单、支付、卡密、优惠券等表。
func setupExpireSweepFullDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := setupExpireSweepDB(t)
	if err := db.AutoMigrate(
		&orderdomain.OrderItem{},
		&fulfillmentdomain.Fulfillment{},
		&paymentdomain.Payment{},
		&cardsecretdomain.Batch{},
		&cardsecretdomain.Secret{},
		&coupondomain.Coupon{},
		&coupondomain.CouponUsage{},
		&productdomain.Product{},
		&productdomain.ProductSKU{},
	); err != nil {
		t.Fatalf("auto migrate sweep related tables failed: %v", err)
	}
	return db
}

// expireSweepStore 嵌入真实 GORM 仓储；测试只覆盖需要制造的 GetByID 行为，
// 其余方法仍走真实事务和查询，避免嵌入 nil 接口导致未覆盖方法 panic。
type expireSweepStore struct {
	*ordergormstore.Store
	getByID func(uint) (*orderdomain.Order, error)
}

func (s *expireSweepStore) GetByID(id uint) (*orderdomain.Order, error) {
	if s.getByID != nil {
		return s.getByID(id)
	}
	return s.Store.GetByID(id)
}

func newExpireSweepStore(db *gorm.DB) *expireSweepStore {
	return &expireSweepStore{
		Store: ordergormstore.New(db, "test-expire-sweep-secret-with-32-bytes"),
	}
}

func newExpireSweepService(t *testing.T, db *gorm.DB, store *expireSweepStore) *orderapp.OrderService {
	t.Helper()
	return orderapp.NewOrderService(orderapp.OrderServiceOptions{
		OrderStore:       store,
		ProductStore:     productgormstore.NewProductStore(db),
		ProductSKUStore:  productgormstore.NewSKUStore(db),
		CouponStore:      coupongormstore.New(db),
		CouponUsageStore: coupongormstore.NewUsageStore(db),
	})
}

func captureExpireSweepLogs(t *testing.T) (*observer.ObservedLogs, func()) {
	t.Helper()
	core, observed := observer.New(zap.DebugLevel)
	original := logger.L
	logger.L = zap.New(core)
	return observed, func() { logger.L = original }
}

func expireSweepLogField(t *testing.T, entry observer.LoggedEntry, key string) zap.Field {
	t.Helper()
	for _, field := range entry.Context {
		if field.Key == key {
			return field
		}
	}
	t.Fatalf("log entry %q missing field %q", entry.Message, key)
	return zap.Field{}
}

func assertExpireSweepIntField(t *testing.T, entry observer.LoggedEntry, key string, want int64) {
	t.Helper()
	value, ok := entry.ContextMap()[key]
	if !ok {
		t.Fatalf("log entry %q missing field %q", entry.Message, key)
	}
	var got int64
	switch number := value.(type) {
	case int:
		got = int64(number)
	case int64:
		got = number
	case uint64:
		got = int64(number)
	default:
		t.Fatalf("log field %q type = %T, want integer", key, value)
	}
	if got != want {
		t.Fatalf("log field %q = %d, want %d", key, got, want)
	}
}

func assertExpireSweepBoolField(t *testing.T, entry observer.LoggedEntry, key string, want bool) {
	t.Helper()
	value, ok := entry.ContextMap()[key]
	if !ok {
		t.Fatalf("log entry %q missing field %q", entry.Message, key)
	}
	got, ok := value.(bool)
	if !ok {
		t.Fatalf("log field %q type = %T, want bool", key, value)
	}
	if got != want {
		t.Fatalf("log field %q = %t, want %t", key, got, want)
	}
}

func createExpireSweepPayment(t *testing.T, db *gorm.DB, orderID uint, now time.Time) *paymentdomain.Payment {
	t.Helper()
	payment := newPaymentForOrder(orderID, constants.PaymentStatusPending, now)
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment for order %d failed: %v", orderID, err)
	}
	return payment
}

func createExpireSweepReservedSecret(t *testing.T, db *gorm.DB, childID uint, now time.Time) *cardsecretdomain.Secret {
	t.Helper()
	secret := &cardsecretdomain.Secret{
		ProductID:  1,
		SKUID:      1,
		Secret:     "encrypted-test-card-secret",
		Status:     cardsecretdomain.StatusReserved,
		OrderID:    &childID,
		ReservedAt: &now,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := db.Create(secret).Error; err != nil {
		t.Fatalf("create reserved secret for child %d failed: %v", childID, err)
	}
	return secret
}

func assertExpireSweepOrderStatus(t *testing.T, db *gorm.DB, orderID uint, status, cancelSource string) {
	t.Helper()
	var order orderdomain.Order
	if err := db.First(&order, orderID).Error; err != nil {
		t.Fatalf("reload order %d failed: %v", orderID, err)
	}
	if order.Status != status {
		t.Fatalf("order %d status = %q, want %q", orderID, order.Status, status)
	}
	if order.CancelSource != cancelSource {
		t.Fatalf("order %d cancel_source = %q, want %q", orderID, order.CancelSource, cancelSource)
	}
}

func TestSweepExpiredPendingOrdersCancelsExpiredAndReleasesSecrets(t *testing.T) {
	db := setupExpireSweepFullDB(t)
	store := newExpireSweepStore(db)
	svc := newExpireSweepService(t, db, store)
	logs, restoreLogs := captureExpireSweepLogs(t)
	defer restoreLogs()

	now := time.Now()
	expiresAt := now.Add(-time.Hour)
	futureExpiresAt := now.Add(time.Hour)

	expiredParent := newPendingOrderForCancel("EXPIRE-SWEEP-CANCEL-PARENT", 1001, nil, now)
	expiredParent.ExpiresAt = &expiresAt
	createExpireSweepOrder(t, db, expiredParent)

	expiredChild := newPendingOrderForCancel("EXPIRE-SWEEP-CANCEL-CHILD", 1002, &expiredParent.ID, now)
	createExpireSweepOrder(t, db, expiredChild)
	reservedSecret := createExpireSweepReservedSecret(t, db, expiredChild.ID, now)
	pendingPayment := createExpireSweepPayment(t, db, expiredParent.ID, now)

	futureParent := newPendingOrderForCancel("EXPIRE-SWEEP-FUTURE-PARENT", 1003, nil, now)
	futureParent.ExpiresAt = &futureExpiresAt
	createExpireSweepOrder(t, db, futureParent)

	gptParent := newPendingOrderForCancel("EXPIRE-SWEEP-GPT-PARENT", 1004, nil, now)
	gptParent.BizType = constants.FulfillmentTypeGPTRecharge
	gptParent.ExpiresAt = &expiresAt
	createExpireSweepOrder(t, db, gptParent)

	result, err := svc.SweepExpiredPendingOrders(context.Background())
	if err != nil {
		t.Fatalf("SweepExpiredPendingOrders failed: %v", err)
	}
	want := orderapp.ExpireSweepResult{
		Scanned:   2,
		Canceled:  1,
		Skipped:   1,
		Failed:    0,
		Batches:   1,
		Truncated: false,
	}
	if result != want {
		t.Fatalf("sweep result = %+v, want %+v", result, want)
	}

	assertExpireSweepOrderStatus(t, db, expiredParent.ID, constants.OrderStatusCanceled, constants.OrderCancelSourceExpired)
	assertExpireSweepOrderStatus(t, db, expiredChild.ID, constants.OrderStatusCanceled, constants.OrderCancelSourceExpired)
	assertExpireSweepOrderStatus(t, db, futureParent.ID, constants.OrderStatusPendingPayment, "")
	assertExpireSweepOrderStatus(t, db, gptParent.ID, constants.OrderStatusPendingPayment, "")

	var releasedSecret cardsecretdomain.Secret
	if err := db.First(&releasedSecret, reservedSecret.ID).Error; err != nil {
		t.Fatalf("reload secret %d failed: %v", reservedSecret.ID, err)
	}
	if releasedSecret.Status != cardsecretdomain.StatusAvailable {
		t.Fatalf("secret %d status = %q, want %q", releasedSecret.ID, releasedSecret.Status, cardsecretdomain.StatusAvailable)
	}
	if releasedSecret.OrderID != nil {
		t.Fatalf("secret %d order_id = %d, want NULL after release", releasedSecret.ID, *releasedSecret.OrderID)
	}
	if releasedSecret.ReservedAt != nil {
		t.Fatalf("secret %d reserved_at = %v, want NULL after release", releasedSecret.ID, *releasedSecret.ReservedAt)
	}

	var expiredPayment paymentdomain.Payment
	if err := db.First(&expiredPayment, pendingPayment.ID).Error; err != nil {
		t.Fatalf("reload payment %d failed: %v", pendingPayment.ID, err)
	}
	if expiredPayment.Status != constants.PaymentStatusExpired || expiredPayment.ExpiredAt == nil {
		t.Fatalf("payment %d status=%q expired_at=%v, want expired with timestamp",
			expiredPayment.ID, expiredPayment.Status, expiredPayment.ExpiredAt)
	}

	startEntries := logs.FilterMessage("order_expire_sweep_start").All()
	if len(startEntries) != 1 {
		t.Fatalf("start log count = %d, want 1", len(startEntries))
	}
	assertExpireSweepIntField(t, startEntries[0], "batch_size", 100)
	assertExpireSweepIntField(t, startEntries[0], "max_batches", 10)

	finishEntries := logs.FilterMessage("order_expire_sweep_finish").All()
	if len(finishEntries) != 1 {
		t.Fatalf("finish log count = %d, want 1", len(finishEntries))
	}
	finish := finishEntries[0]
	assertExpireSweepIntField(t, finish, "scanned", 2)
	assertExpireSweepIntField(t, finish, "canceled", 1)
	assertExpireSweepIntField(t, finish, "skipped", 1)
	assertExpireSweepIntField(t, finish, "failed", 0)
	assertExpireSweepIntField(t, finish, "batches", 1)
	assertExpireSweepBoolField(t, finish, "truncated", false)

	secondResult, err := svc.SweepExpiredPendingOrders(context.Background())
	if err != nil {
		t.Fatalf("second SweepExpiredPendingOrders failed: %v", err)
	}
	secondWant := orderapp.ExpireSweepResult{
		Scanned:   1,
		Canceled:  0,
		Skipped:   1,
		Failed:    0,
		Batches:   1,
		Truncated: false,
	}
	if secondResult != secondWant {
		t.Fatalf("second sweep result = %+v, want %+v", secondResult, secondWant)
	}

	var reservedCount int64
	if err := db.Model(&cardsecretdomain.Secret{}).
		Where("order_id = ? AND status = ?", expiredChild.ID, cardsecretdomain.StatusReserved).
		Count(&reservedCount).Error; err != nil {
		t.Fatalf("count reserved secrets after second sweep failed: %v", err)
	}
	if reservedCount != 0 {
		t.Fatalf("reserved secrets for child %d = %d, want 0", expiredChild.ID, reservedCount)
	}
	if err := db.First(&expiredPayment, pendingPayment.ID).Error; err != nil {
		t.Fatalf("reload payment after second sweep failed: %v", err)
	}
	if expiredPayment.Status != constants.PaymentStatusExpired {
		t.Fatalf("payment status after second sweep = %q, want %q", expiredPayment.Status, constants.PaymentStatusExpired)
	}
}

func TestSweepExpiredPendingOrdersPaginatesMoreThanBatch(t *testing.T) {
	db := setupExpireSweepFullDB(t)
	store := newExpireSweepStore(db)
	svc := newExpireSweepService(t, db, store)

	now := time.Now()
	expiresAt := now.Add(-time.Hour)
	for i := 0; i < 150; i++ {
		order := newPendingOrderForCancel(fmt.Sprintf("EXPIRE-SWEEP-PAGE-%03d", i), uint(2000+i), nil, now)
		order.ExpiresAt = &expiresAt
		createExpireSweepOrder(t, db, order)
	}

	result, err := svc.SweepExpiredPendingOrders(context.Background())
	if err != nil {
		t.Fatalf("SweepExpiredPendingOrders failed: %v", err)
	}
	want := orderapp.ExpireSweepResult{
		Scanned:   150,
		Canceled:  150,
		Skipped:   0,
		Failed:    0,
		Batches:   2,
		Truncated: false,
	}
	if result != want {
		t.Fatalf("sweep result = %+v, want %+v", result, want)
	}

	var canceledCount int64
	if err := db.Model(&orderdomain.Order{}).
		Where("status = ? AND cancel_source = ?", constants.OrderStatusCanceled, constants.OrderCancelSourceExpired).
		Count(&canceledCount).Error; err != nil {
		t.Fatalf("count canceled orders failed: %v", err)
	}
	if canceledCount != 150 {
		t.Fatalf("expired canceled count = %d, want 150", canceledCount)
	}
}

func TestSweepExpiredPendingOrdersMarksTruncatedAtMaxBatches(t *testing.T) {
	if testing.Short() {
		t.Skip("skip 1000-order capacity test in short mode")
	}

	db := setupExpireSweepFullDB(t)
	store := newExpireSweepStore(db)
	svc := newExpireSweepService(t, db, store)
	logs, restoreLogs := captureExpireSweepLogs(t)
	defer restoreLogs()

	now := time.Now()
	futureExpiresAt := now.Add(time.Hour)
	orders := make([]orderdomain.Order, 0, 1000)
	for i := 0; i < 1000; i++ {
		order := newPendingOrderForCancel(fmt.Sprintf("EXPIRE-SWEEP-CAPACITY-%04d", i), uint(3000+i), nil, now)
		order.ExpiresAt = &futureExpiresAt
		orders = append(orders, *order)
	}
	if err := db.CreateInBatches(&orders, 100).Error; err != nil {
		t.Fatalf("create 1000 future orders failed: %v", err)
	}

	result, err := svc.SweepExpiredPendingOrders(context.Background())
	if err != nil {
		t.Fatalf("SweepExpiredPendingOrders failed: %v", err)
	}
	want := orderapp.ExpireSweepResult{
		Scanned:   1000,
		Canceled:  0,
		Skipped:   1000,
		Failed:    0,
		Batches:   10,
		Truncated: true,
	}
	if result != want {
		t.Fatalf("sweep result = %+v, want %+v", result, want)
	}

	finishEntries := logs.FilterMessage("order_expire_sweep_finish").All()
	if len(finishEntries) != 1 {
		t.Fatalf("finish log count = %d, want 1", len(finishEntries))
	}
	assertExpireSweepBoolField(t, finishEntries[0], "truncated", true)
	assertExpireSweepIntField(t, finishEntries[0], "batches", 10)
	assertExpireSweepIntField(t, finishEntries[0], "scanned", 1000)
}

func TestSweepExpiredPendingOrdersConcurrentWithTimeoutCancel(t *testing.T) {
	db := setupExpireSweepFullDB(t)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get underlying sql db failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)

	store := newExpireSweepStore(db)
	svc := newExpireSweepService(t, db, store)

	now := time.Now()
	expiresAt := now.Add(-time.Hour)
	parent := newPendingOrderForCancel("EXPIRE-SWEEP-CONCURRENT-PARENT", 4001, nil, now)
	parent.ExpiresAt = &expiresAt
	createExpireSweepOrder(t, db, parent)
	child := newPendingOrderForCancel("EXPIRE-SWEEP-CONCURRENT-CHILD", 4002, &parent.ID, now)
	createExpireSweepOrder(t, db, child)
	secret := createExpireSweepReservedSecret(t, db, child.ID, now)
	payment := createExpireSweepPayment(t, db, parent.ID, now)

	// 两个 CancelExpiredOrder 都完成初始 GetByID 后再进入事务，最大化同一过期单的锁竞争。
	var initialReads atomic.Int32
	readBarrier := make(chan struct{})
	store.getByID = func(id uint) (*orderdomain.Order, error) {
		order, getErr := store.Store.GetByID(id)
		if id == parent.ID {
			if initialReads.Add(1) == 2 {
				close(readBarrier)
			} else {
				<-readBarrier
			}
		}
		return order, getErr
	}

	var wg sync.WaitGroup
	var cancelErr error
	var sweepResult orderapp.ExpireSweepResult
	var sweepErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, cancelErr = svc.CancelExpiredOrder(context.Background(), parent.ID)
	}()
	go func() {
		defer wg.Done()
		sweepResult, sweepErr = svc.SweepExpiredPendingOrders(context.Background())
	}()
	wg.Wait()

	if sweepErr != nil {
		t.Fatalf("concurrent sweep returned error: %v", sweepErr)
	}
	if errors.Is(sweepErr, orderapp.ErrExpireSweepPartialFailure) {
		t.Fatalf("sweep error must not be partial failure: %v", sweepErr)
	}
	if sweepResult.Failed != 0 {
		t.Fatalf("sweep failed count = %d, want 0; result=%+v", sweepResult.Failed, sweepResult)
	}
	if sweepResult.Scanned != 1 {
		t.Fatalf("sweep scanned = %d, want 1; result=%+v", sweepResult.Scanned, sweepResult)
	}
	if sweepResult.Canceled+sweepResult.Skipped != 1 {
		t.Fatalf("canceled+skipped = %d, want 1; result=%+v",
			sweepResult.Canceled+sweepResult.Skipped, sweepResult)
	}
	if sweepResult.Canceled != 0 && sweepResult.Canceled != 1 {
		t.Fatalf("canceled = %d, want 0 or 1", sweepResult.Canceled)
	}
	if sweepResult.Skipped != 0 && sweepResult.Skipped != 1 {
		t.Fatalf("skipped = %d, want 0 or 1", sweepResult.Skipped)
	}
	if cancelErr != nil && !errors.Is(cancelErr, orderapp.ErrOrderCancelNotAllowed) {
		t.Fatalf("direct cancel error = %v, want nil or ErrOrderCancelNotAllowed", cancelErr)
	}

	assertExpireSweepOrderStatus(t, db, parent.ID, constants.OrderStatusCanceled, constants.OrderCancelSourceExpired)
	assertExpireSweepOrderStatus(t, db, child.ID, constants.OrderStatusCanceled, constants.OrderCancelSourceExpired)

	var secretCount int64
	if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", secret.ID).Count(&secretCount).Error; err != nil {
		t.Fatalf("count released secret failed: %v", err)
	}
	if secretCount != 1 {
		t.Fatalf("secret rows for id %d = %d, want exactly 1 (no duplicate release rows)", secret.ID, secretCount)
	}
	var released cardsecretdomain.Secret
	if err := db.First(&released, secret.ID).Error; err != nil {
		t.Fatalf("reload concurrent secret failed: %v", err)
	}
	if released.Status != cardsecretdomain.StatusAvailable || released.OrderID != nil {
		t.Fatalf("secret after concurrent cancel = status %q order_id %v, want available and NULL order_id",
			released.Status, released.OrderID)
	}

	var expiredPayments int64
	if err := db.Model(&paymentdomain.Payment{}).
		Where("id = ? AND status = ?", payment.ID, constants.PaymentStatusExpired).
		Count(&expiredPayments).Error; err != nil {
		t.Fatalf("count expired payment failed: %v", err)
	}
	if expiredPayments != 1 {
		t.Fatalf("expired payments for id %d = %d, want 1", payment.ID, expiredPayments)
	}
}

func TestSweepExpiredPendingOrdersReportsFailures(t *testing.T) {
	db := setupExpireSweepFullDB(t)
	store := newExpireSweepStore(db)
	svc := newExpireSweepService(t, db, store)
	logs, restoreLogs := captureExpireSweepLogs(t)
	defer restoreLogs()

	now := time.Now()
	expiresAt := now.Add(-time.Hour)
	parent := newPendingOrderForCancel("EXPIRE-SWEEP-FAILURE-PARENT", 5001, nil, now)
	parent.ExpiresAt = &expiresAt
	createExpireSweepOrder(t, db, parent)

	getByIDErr := errors.New("injected GetByID failure")
	store.getByID = func(id uint) (*orderdomain.Order, error) {
		if id == parent.ID {
			return nil, getByIDErr
		}
		return store.Store.GetByID(id)
	}

	result, err := svc.SweepExpiredPendingOrders(context.Background())
	if err == nil {
		t.Fatal("sweep error = nil, want partial failure sentinel")
	}
	if !errors.Is(err, orderapp.ErrExpireSweepPartialFailure) {
		t.Fatalf("sweep error = %v, want wrapping %v", err, orderapp.ErrExpireSweepPartialFailure)
	}
	want := orderapp.ExpireSweepResult{
		Scanned:   1,
		Canceled:  0,
		Skipped:   0,
		Failed:    1,
		Batches:   1,
		Truncated: false,
	}
	if result != want {
		t.Fatalf("sweep result = %+v, want %+v", result, want)
	}

	failedEntries := logs.FilterMessage("order_expire_sweep_cancel_failed").All()
	if len(failedEntries) != 1 {
		t.Fatalf("cancel-failed log count = %d, want 1", len(failedEntries))
	}
	assertExpireSweepIntField(t, failedEntries[0], "order_id", int64(parent.ID))
	errorField := expireSweepLogField(t, failedEntries[0], "error")
	if errorField.Interface == nil && errorField.String == "" {
		t.Fatalf("cancel-failed error field = %#v, want non-empty error", errorField)
	}

	finishEntries := logs.FilterMessage("order_expire_sweep_finish").All()
	if len(finishEntries) != 1 {
		t.Fatalf("finish log count = %d, want 1", len(finishEntries))
	}
	assertExpireSweepIntField(t, finishEntries[0], "failed", 1)
	assertExpireSweepIntField(t, finishEntries[0], "scanned", 1)
	assertExpireSweepIntField(t, finishEntries[0], "skipped", 0)
}

func TestSweepExpiredPendingOrdersContextCanceledBeforeFirstBatch(t *testing.T) {
	db := setupExpireSweepFullDB(t)
	store := newExpireSweepStore(db)
	svc := newExpireSweepService(t, db, store)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := svc.SweepExpiredPendingOrders(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("sweep error = %v, want context.Canceled", err)
	}
	if result.Scanned != 0 || result.Batches != 0 || result.Canceled != 0 {
		t.Fatalf("result = %+v, want zero scanned/batches/canceled", result)
	}
}

func TestSweepExpiredPendingOrdersContextCanceledBetweenOrders(t *testing.T) {
	db := setupExpireSweepFullDB(t)
	store := newExpireSweepStore(db)
	svc := newExpireSweepService(t, db, store)

	now := time.Now()
	expiresAt := now.Add(-time.Hour)
	for i := 0; i < 2; i++ {
		order := newPendingOrderForCancel(
			fmt.Sprintf("EXPIRE-SWEEP-CTX-%d", i), uint(7100+i), nil, now)
		order.ExpiresAt = &expiresAt
		createExpireSweepOrder(t, db, order)
	}

	ctx, cancel := context.WithCancel(context.Background())
	firstRead := true
	store.getByID = func(id uint) (*orderdomain.Order, error) {
		order, err := store.Store.GetByID(id)
		if err == nil && firstRead {
			firstRead = false
			// 第一单的真实取消不感知 ctx（仓储方法不接收 ctx），提交后
			// 在下一单循环顶部的 ctx.Err 检查处提前结束本轮。
			cancel()
		}
		return order, err
	}

	result, err := svc.SweepExpiredPendingOrders(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("sweep error = %v, want context.Canceled", err)
	}
	if result.Scanned != 1 || result.Canceled != 1 || result.Failed != 0 {
		t.Fatalf("result = %+v, want scanned=1 canceled=1 failed=0", result)
	}
}

func TestSweepExpiredPendingOrdersSkipsCancelNotAllowedAfterLockRace(t *testing.T) {
	db := setupExpireSweepFullDB(t)
	store := newExpireSweepStore(db)
	svc := newExpireSweepService(t, db, store)

	now := time.Now()
	expiresAt := now.Add(-time.Hour)
	parent := newPendingOrderForCancel("EXPIRE-SWEEP-NOT-ALLOWED", 7201, nil, now)
	parent.ExpiresAt = &expiresAt
	createExpireSweepOrder(t, db, parent)

	// 外层 GetByID 仍返回待支付快照；锁内读发生前并发取消已提交，
	// cancelOrderWithChildren 因此返回 ErrOrderCancelNotAllowed，
	// Sweep 必须计入 Skipped 而不是 Failed。
	store.getByID = func(id uint) (*orderdomain.Order, error) {
		order, err := store.Store.GetByID(id)
		if err == nil && id == parent.ID {
			if updateErr := db.Model(&orderdomain.Order{}).
				Where("id = ?", id).
				Update("status", constants.OrderStatusCanceled).Error; updateErr != nil {
				t.Fatalf("concurrent cancel update failed: %v", updateErr)
			}
		}
		return order, err
	}

	result, err := svc.SweepExpiredPendingOrders(context.Background())
	if err != nil {
		t.Fatalf("sweep error = %v, want nil for idempotent cancel race", err)
	}
	if result.Scanned != 1 || result.Skipped != 1 || result.Canceled != 0 || result.Failed != 0 {
		t.Fatalf("result = %+v, want scanned=1 skipped=1", result)
	}
	// 锁内状态复核失败后，Sweep 的取消更新随事务回滚：只保留注入的并发状态，
	// 不能把 cancel_source 覆盖成 expired（真实并发取消的来源由其自身事务写入）。
	var finalOrder orderdomain.Order
	if err := db.Select("status", "cancel_source").First(&finalOrder, parent.ID).Error; err != nil {
		t.Fatalf("reload raced order failed: %v", err)
	}
	if finalOrder.Status != constants.OrderStatusCanceled ||
		finalOrder.CancelSource != "" {
		t.Fatalf("raced order = status %q source %q, want canceled with untouched source",
			finalOrder.Status, finalOrder.CancelSource)
	}
}

func TestSweepExpiredPendingOrdersEmptyFirstPageBreaks(t *testing.T) {
	db := setupExpireSweepFullDB(t)
	store := newExpireSweepStore(db)
	svc := newExpireSweepService(t, db, store)

	result, err := svc.SweepExpiredPendingOrders(context.Background())
	if err != nil {
		t.Fatalf("sweep error = %v, want nil for empty page", err)
	}
	if result.Scanned != 0 || result.Canceled != 0 || result.Skipped != 0 ||
		result.Failed != 0 || result.Batches != 1 || result.Truncated {
		t.Fatalf("result = %+v, want one empty batch and no truncation", result)
	}
}

func TestListExpiredPendingParentOrdersClampsUpperLimit(t *testing.T) {
	db := setupExpireSweepDB(t)
	store := ordergormstore.New(db, "test-expire-sweep-secret-with-32-bytes")

	now := time.Now()
	expiresAt := now.Add(-time.Hour)
	const totalOrders = 501
	orders := make([]orderdomain.Order, 0, totalOrders)
	for i := 0; i < totalOrders; i++ {
		order := newPendingOrderForCancel(
			fmt.Sprintf("EXPIRE-SWEEP-LIMIT-%03d", i), uint(8000+i), nil, now)
		order.ExpiresAt = &expiresAt
		orders = append(orders, *order)
	}
	if err := db.CreateInBatches(&orders, 100).Error; err != nil {
		t.Fatalf("create %d orders failed: %v", totalOrders, err)
	}

	ids, err := store.ListExpiredPendingParentOrders(0, 1000)
	if err != nil {
		t.Fatalf("list with oversized limit failed: %v", err)
	}
	if len(ids) != 500 {
		t.Fatalf("returned ids = %d, want clamped page size 500", len(ids))
	}
	if ids[0] != orders[0].ID || ids[499] != orders[499].ID {
		t.Fatalf("clamped page must be the first 500 by id ASC: first=%d want %d, last=%d want %d",
			ids[0], orders[0].ID, ids[499], orders[499].ID)
	}
}

func TestListExpiredPendingParentOrdersWrapsDatabaseError(t *testing.T) {
	db := setupExpireSweepDB(t)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get underlying sql db failed: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close sql db failed: %v", err)
	}
	store := ordergormstore.New(db, "test-expire-sweep-secret-with-32-bytes")

	_, err = store.ListExpiredPendingParentOrders(0, 100)
	if err == nil {
		t.Fatal("closed database query error = nil, want wrapped error")
	}
	if !strings.Contains(err.Error(), "list expired pending parent orders") {
		t.Fatalf("error = %q, want wrapped prefix %q",
			err.Error(), "list expired pending parent orders")
	}
}

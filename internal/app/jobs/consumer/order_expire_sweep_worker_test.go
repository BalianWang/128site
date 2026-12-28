package consumer

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dujiao-next/internal/app/container"
	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	coupondomain "github.com/dujiao-next/internal/modules/coupon/domain"
	coupongormstore "github.com/dujiao-next/internal/modules/coupon/infrastructure/gormstore"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	notificationapp "github.com/dujiao-next/internal/modules/notification/application"
	notificationcontract "github.com/dujiao-next/internal/modules/notification/contract"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/dujiao-next/internal/queue"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/glebarez/sqlite"
	"github.com/hibiken/asynq"
	"github.com/shopspring/decimal"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/gorm"
)

// expireSweepWorkerStore 嵌入真实 GORM 订单仓储；仅覆写测试需要制造的查询/读取行为，
// 事务、更新与级联取消仍走真实实现，避免嵌入 nil 接口导致未覆写方法 panic。
type expireSweepWorkerStore struct {
	*ordergormstore.Store
	getByID     func(id uint) (*orderdomain.Order, error)
	listExpired func(afterID uint, limit int) ([]uint, error)
}

func (s *expireSweepWorkerStore) GetByID(id uint) (*orderdomain.Order, error) {
	if s.getByID != nil {
		return s.getByID(id)
	}
	return s.Store.GetByID(id)
}

func (s *expireSweepWorkerStore) ListExpiredPendingParentOrders(afterID uint, limit int) ([]uint, error) {
	if s.listExpired != nil {
		return s.listExpired(afterID, limit)
	}
	return s.Store.ListExpiredPendingParentOrders(afterID, limit)
}

// fakeExpireSweepEnqueuer 捕获告警 helper 入队的通知事件。
type fakeExpireSweepEnqueuer struct {
	inputs     []notificationcontract.EnqueueInput
	enqueueErr error
}

func (f *fakeExpireSweepEnqueuer) Enqueue(input notificationcontract.EnqueueInput) error {
	f.inputs = append(f.inputs, input)
	return f.enqueueErr
}

// fakeExpireSweepDispatchQueue 捕获真实通知服务 Enqueue 产生的分发任务载荷。
type fakeExpireSweepDispatchQueue struct {
	payloads   []queue.NotificationDispatchPayload
	enqueueErr error
}

func (q *fakeExpireSweepDispatchQueue) EnqueueNotificationDispatch(payload queue.NotificationDispatchPayload, maxRetry int) error {
	q.payloads = append(q.payloads, payload)
	return q.enqueueErr
}

func newExpireSweepWorkerDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "order_expire_sweep_worker.db") +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&orderdomain.Order{},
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
		t.Fatalf("migrate expire sweep worker tables failed: %v", err)
	}
	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func newExpireSweepWorkerStore(db *gorm.DB) *expireSweepWorkerStore {
	return &expireSweepWorkerStore{
		Store: ordergormstore.New(db, "test-expire-sweep-worker-secret-32-bytes"),
	}
}

func newExpireSweepWorkerService(t *testing.T, db *gorm.DB, store *expireSweepWorkerStore) *orderapp.OrderService {
	t.Helper()
	return orderapp.NewOrderService(orderapp.OrderServiceOptions{
		OrderStore:       store,
		ProductStore:     productgormstore.NewProductStore(db),
		ProductSKUStore:  productgormstore.NewSKUStore(db),
		CouponStore:      coupongormstore.New(db),
		CouponUsageStore: coupongormstore.NewUsageStore(db),
	})
}

func newExpiredPendingWorkerOrder(now time.Time) *orderdomain.Order {
	expiresAt := now.Add(-time.Hour)
	return &orderdomain.Order{
		OrderNo:          "EXPIRE-SWEEP-WORKER-001",
		UserID:           1,
		Status:           constants.OrderStatusPendingPayment,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		DiscountAmount:   money.FromDecimal(decimal.Zero),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		WalletPaidAmount: money.FromDecimal(decimal.Zero),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		RefundedAmount:   money.FromDecimal(decimal.Zero),
		ExpiresAt:        &expiresAt,
		CreatedAt:        now.Add(-2 * time.Hour),
		UpdatedAt:        now.Add(-2 * time.Hour),
	}
}

func expireSweepWorkerLogInt(t *testing.T, entry observer.LoggedEntry, key string) int64 {
	t.Helper()
	value, ok := entry.ContextMap()[key]
	if !ok {
		t.Fatalf("log entry %q missing field %q", entry.Message, key)
	}
	switch number := value.(type) {
	case int:
		return int64(number)
	case int64:
		return number
	case uint64:
		return int64(number)
	default:
		t.Fatalf("log field %q type = %T, want integer", key, value)
		return 0
	}
}

func expireSweepWorkerLogString(t *testing.T, entry observer.LoggedEntry, key string) string {
	t.Helper()
	value, ok := entry.ContextMap()[key]
	if !ok {
		t.Fatalf("log entry %q missing field %q", entry.Message, key)
	}
	text, ok := value.(string)
	if !ok {
		t.Fatalf("log field %q type = %T, want string", key, value)
	}
	return text
}

func newExpireSweepNotificationService(queueClient notificationcontract.DispatchQueue) *notificationapp.Service {
	return notificationapp.NewService(nil, nil, queueClient, nil, nil, nil, nil)
}

func TestNewOrderExpireSweepTask(t *testing.T) {
	if constants.TaskOrderExpireSweep != "order:expire_sweep" {
		t.Fatalf("TaskOrderExpireSweep = %q, want %q", constants.TaskOrderExpireSweep, "order:expire_sweep")
	}
	task := queue.NewOrderExpireSweepTask()
	if task == nil {
		t.Fatal("NewOrderExpireSweepTask returned nil")
	}
	if task.Type() != queue.TaskOrderExpireSweep {
		t.Fatalf("task type = %q, want %q", task.Type(), queue.TaskOrderExpireSweep)
	}
	if len(task.Payload()) != 0 {
		t.Fatalf("task payload len = %d, want 0", len(task.Payload()))
	}
}

func TestHandleOrderExpireSweepSkipsNilDependencies(t *testing.T) {
	cases := []struct {
		name string
		c    *Consumer
	}{
		{name: "zero embedded container", c: &Consumer{}},
		{name: "nil order service", c: &Consumer{Container: &container.Container{OrderService: nil}}},
		{name: "empty container", c: &Consumer{Container: &container.Container{}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs, restore := captureWorkerLogs(t)
			defer restore()

			err := tc.c.handleOrderExpireSweep(context.Background(),
				asynq.NewTask(queue.TaskOrderExpireSweep, nil))
			if err != nil {
				t.Fatalf("handler error = %v, want nil for nil dependencies", err)
			}
			entries := logs.FilterMessage("worker_order_expire_sweep_skip_nil").All()
			if len(entries) != 1 {
				t.Fatalf("skip log count = %d, want 1", len(entries))
			}
		})
	}
}

func TestHandleOrderExpireSweepCancelsExpiredOrders(t *testing.T) {
	db := newExpireSweepWorkerDB(t)
	store := newExpireSweepWorkerStore(db)
	svc := newExpireSweepWorkerService(t, db, store)

	now := time.Now()
	order := newExpiredPendingWorkerOrder(now)
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create expired order failed: %v", err)
	}

	c := &Consumer{Container: &container.Container{OrderService: svc}}
	logs, restore := captureWorkerLogs(t)
	defer restore()

	if err := c.handleOrderExpireSweep(context.Background(),
		asynq.NewTask(queue.TaskOrderExpireSweep, nil)); err != nil {
		t.Fatalf("handleOrderExpireSweep failed: %v", err)
	}

	var updated orderdomain.Order
	if err := db.First(&updated, order.ID).Error; err != nil {
		t.Fatalf("reload canceled order failed: %v", err)
	}
	if updated.Status != constants.OrderStatusCanceled {
		t.Fatalf("order status = %q, want %q", updated.Status, constants.OrderStatusCanceled)
	}
	if updated.CancelSource != constants.OrderCancelSourceExpired {
		t.Fatalf("cancel_source = %q, want %q", updated.CancelSource, constants.OrderCancelSourceExpired)
	}

	finishEntries := logs.FilterMessage("order_expire_sweep_finish").All()
	if len(finishEntries) != 1 {
		t.Fatalf("order_expire_sweep_finish count = %d, want 1", len(finishEntries))
	}
	if got := expireSweepWorkerLogInt(t, finishEntries[0], "scanned"); got != 1 {
		t.Fatalf("scanned = %d, want 1", got)
	}
	if got := expireSweepWorkerLogInt(t, finishEntries[0], "canceled"); got != 1 {
		t.Fatalf("canceled = %d, want 1", got)
	}
}

func TestEnqueueOrderExpireSweepAlertPayload(t *testing.T) {
	enqueuer := &fakeExpireSweepEnqueuer{}
	result := orderapp.ExpireSweepResult{
		Scanned:   5,
		Canceled:  2,
		Skipped:   1,
		Failed:    2,
		Batches:   1,
		Truncated: false,
	}

	enqueueOrderExpireSweepAlert(enqueuer, result, orderapp.ErrExpireSweepPartialFailure)

	if len(enqueuer.inputs) != 1 {
		t.Fatalf("enqueue count = %d, want 1", len(enqueuer.inputs))
	}
	input := enqueuer.inputs[0]
	if input.EventType != constants.NotificationEventExceptionAlert {
		t.Fatalf("EventType = %q, want %q", input.EventType, constants.NotificationEventExceptionAlert)
	}
	if input.BizType != constants.NotificationBizTypeDashboardAlert {
		t.Fatalf("BizType = %q, want %q", input.BizType, constants.NotificationBizTypeDashboardAlert)
	}
	if input.BizID != 0 {
		t.Fatalf("BizID = %d, want 0", input.BizID)
	}

	data := input.Data
	if got := data["source"]; got != "order_expire_sweep" {
		t.Fatalf("source = %v, want order_expire_sweep", got)
	}
	if got := data["alert_type"]; got != "order_expire_sweep_failed" {
		t.Fatalf("alert_type = %v, want order_expire_sweep_failed", got)
	}
	if got := data["alert_level"]; got != "error" {
		t.Fatalf("alert_level = %v, want error", got)
	}
	if got := data["failed"]; got != "2" {
		t.Fatalf("failed = %v, want \"2\"", got)
	}
	if got := data["scanned"]; got != "5" {
		t.Fatalf("scanned = %v, want \"5\"", got)
	}
	if got := data["canceled"]; got != "2" {
		t.Fatalf("canceled = %v, want \"2\"", got)
	}
	if got := data["skipped"]; got != "1" {
		t.Fatalf("skipped = %v, want \"1\"", got)
	}
	if got := data["batches"]; got != "1" {
		t.Fatalf("batches = %v, want \"1\"", got)
	}
	if got := data["truncated"]; got != "false" {
		t.Fatalf("truncated = %v, want \"false\"", got)
	}

	message, ok := data["message"].(string)
	if !ok || strings.TrimSpace(message) == "" {
		t.Fatalf("message = %v, want non-empty stable string", data["message"])
	}
	// 稳定模板不得包含计数/订单 ID/底层错误文本等动态片段，避免破坏通知去重 hash。
	if strings.ContainsAny(message, "0123456789") {
		t.Fatalf("message %q must be a stable template without dynamic digits", message)
	}
	if strings.Contains(message, "partial failure") || strings.Contains(message, "order(s) failed") {
		t.Fatalf("message %q must not embed dynamic sweep error text", message)
	}

	occurredAt, ok := data["occurred_at"].(string)
	if !ok || occurredAt == "" {
		t.Fatalf("occurred_at = %v, want formatted timestamp string", data["occurred_at"])
	}
	if _, err := time.ParseInLocation("2006-01-02 15:04:05", occurredAt, time.Local); err != nil {
		t.Fatalf("occurred_at %q is not formatted as 2006-01-02 15:04:05: %v", occurredAt, err)
	}
}

func TestHandleOrderExpireSweepAlertsPartialFailureAndReturnsNil(t *testing.T) {
	t.Run("alert once and swallow partial failure", func(t *testing.T) {
		db := newExpireSweepWorkerDB(t)
		store := newExpireSweepWorkerStore(db)
		store.getByID = func(uint) (*orderdomain.Order, error) {
			return nil, errors.New("simulated cancel failure")
		}
		svc := newExpireSweepWorkerService(t, db, store)

		order := newExpiredPendingWorkerOrder(time.Now())
		if err := db.Create(order).Error; err != nil {
			t.Fatalf("create expired order failed: %v", err)
		}

		queueClient := &fakeExpireSweepDispatchQueue{}
		c := &Consumer{Container: &container.Container{
			OrderService:        svc,
			NotificationService: newExpireSweepNotificationService(queueClient),
		}}

		err := c.handleOrderExpireSweep(context.Background(),
			asynq.NewTask(queue.TaskOrderExpireSweep, nil))
		if err != nil {
			t.Fatalf("partial failure must not be returned as asynq error, got %v", err)
		}
		if len(queueClient.payloads) != 1 {
			t.Fatalf("alert dispatch count = %d, want 1", len(queueClient.payloads))
		}
		payload := queueClient.payloads[0]
		if payload.EventType != constants.NotificationEventExceptionAlert {
			t.Fatalf("EventType = %q, want %q", payload.EventType, constants.NotificationEventExceptionAlert)
		}
		if payload.BizType != constants.NotificationBizTypeDashboardAlert {
			t.Fatalf("BizType = %q, want %q", payload.BizType, constants.NotificationBizTypeDashboardAlert)
		}
		if payload.BizID != 0 {
			t.Fatalf("BizID = %d, want 0", payload.BizID)
		}
		if payload.Data["alert_type"] != "order_expire_sweep_failed" {
			t.Fatalf("alert_type = %v, want order_expire_sweep_failed", payload.Data["alert_type"])
		}
		if payload.Data["failed"] != "1" {
			t.Fatalf("failed = %v, want \"1\"", payload.Data["failed"])
		}
	})

	t.Run("nil notification service does not panic", func(t *testing.T) {
		db := newExpireSweepWorkerDB(t)
		store := newExpireSweepWorkerStore(db)
		store.getByID = func(uint) (*orderdomain.Order, error) {
			return nil, errors.New("simulated cancel failure")
		}
		svc := newExpireSweepWorkerService(t, db, store)

		order := newExpiredPendingWorkerOrder(time.Now())
		if err := db.Create(order).Error; err != nil {
			t.Fatalf("create expired order failed: %v", err)
		}

		c := &Consumer{Container: &container.Container{OrderService: svc}}
		logs, restore := captureWorkerLogs(t)
		defer restore()

		err := c.handleOrderExpireSweep(context.Background(),
			asynq.NewTask(queue.TaskOrderExpireSweep, nil))
		if err != nil {
			t.Fatalf("partial failure with nil notifier must still return nil, got %v", err)
		}
		warnEntries := logs.FilterMessage("worker_order_expire_sweep_alert_skip_notification_nil").All()
		if len(warnEntries) != 1 {
			t.Fatalf("nil notification warn count = %d, want 1", len(warnEntries))
		}
	})
}

func TestHandleOrderExpireSweepInfrastructureErrorReturnsError(t *testing.T) {
	db := newExpireSweepWorkerDB(t)
	store := newExpireSweepWorkerStore(db)
	store.listExpired = func(uint, int) ([]uint, error) {
		return nil, errors.New("simulated list query failure")
	}
	svc := newExpireSweepWorkerService(t, db, store)

	queueClient := &fakeExpireSweepDispatchQueue{}
	c := &Consumer{Container: &container.Container{
		OrderService:        svc,
		NotificationService: newExpireSweepNotificationService(queueClient),
	}}

	logs, restore := captureWorkerLogs(t)
	defer restore()

	err := c.handleOrderExpireSweep(context.Background(),
		asynq.NewTask(queue.TaskOrderExpireSweep, nil))
	if err == nil {
		t.Fatal("infrastructure error must be returned for asynq retry")
	}
	if errors.Is(err, orderapp.ErrExpireSweepPartialFailure) {
		t.Fatalf("query error %v must not be classified as partial failure", err)
	}
	if len(queueClient.payloads) != 1 {
		t.Fatalf("alert dispatch count = %d, want 1 even on infrastructure error", len(queueClient.payloads))
	}
	if queueClient.payloads[0].Data["alert_type"] != "order_expire_sweep_failed" {
		t.Fatalf("alert_type = %v, want order_expire_sweep_failed",
			queueClient.payloads[0].Data["alert_type"])
	}
	errorEntries := logs.FilterMessage("worker_order_expire_sweep_failed").All()
	if len(errorEntries) != 1 {
		t.Fatalf("failure log count = %d, want 1", len(errorEntries))
	}
	if got := expireSweepWorkerLogString(t, errorEntries[0], "error"); got == "" {
		t.Fatal("failure log must carry non-empty error field")
	}
}

func TestEnqueueOrderExpireSweepAlertNilEnqueuerDoesNotPanic(t *testing.T) {
	// enqueuer 为 nil 时必须在构造通知输入前直接返回（具体指针判空，避免接口 nil 陷阱）。
	enqueueOrderExpireSweepAlert(nil, orderapp.ExpireSweepResult{Failed: 1}, errors.New("sweep failed"))
}

func TestEnqueueOrderExpireSweepAlertEnqueueFailureIsSwallowed(t *testing.T) {
	enqueuer := &fakeExpireSweepEnqueuer{enqueueErr: errors.New("notification channel unavailable")}
	result := orderapp.ExpireSweepResult{
		Scanned:   5,
		Canceled:  3,
		Skipped:   1,
		Failed:    1,
		Batches:   1,
		Truncated: true,
	}

	// 入队失败只记录 warn，不向上抛出，避免覆盖原始扫单错误或触发额外重试语义。
	enqueueOrderExpireSweepAlert(enqueuer, result, errors.New("sweep failed"))

	if len(enqueuer.inputs) != 1 {
		t.Fatalf("enqueue calls = %d, want 1", len(enqueuer.inputs))
	}
	input := enqueuer.inputs[0]
	if input.EventType != constants.NotificationEventExceptionAlert {
		t.Fatalf("EventType = %q, want %q", input.EventType, constants.NotificationEventExceptionAlert)
	}
	if input.BizType != constants.NotificationBizTypeDashboardAlert || input.BizID != 0 {
		t.Fatalf("BizType=%q BizID=%d, want dashboard alert with BizID=0", input.BizType, input.BizID)
	}
	wantData := map[string]string{
		"source":      "order_expire_sweep",
		"alert_type":  "order_expire_sweep_failed",
		"alert_level": "error",
		"failed":      "1",
		"scanned":     "5",
		"canceled":    "3",
		"skipped":     "1",
		"batches":     "1",
		"truncated":   "true",
		"message":     orderExpireSweepAlertMessage,
	}
	for key, want := range wantData {
		got, _ := input.Data[key].(string)
		if got != want {
			t.Fatalf("Data[%q] = %#v, want %q; full=%+v", key, input.Data[key], want, input.Data)
		}
	}
}

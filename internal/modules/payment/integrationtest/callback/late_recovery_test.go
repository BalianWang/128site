package paymentcallback_test

import (
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	coupondomain "github.com/dujiao-next/internal/modules/coupon/domain"
	fulfillmentapp "github.com/dujiao-next/internal/modules/fulfillment/application"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	fulfillmentgormstore "github.com/dujiao-next/internal/modules/fulfillment/infrastructure/gormstore"
	userdomain "github.com/dujiao-next/internal/modules/identity/user/domain"
	notificationcontract "github.com/dujiao-next/internal/modules/notification/contract"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentapp "github.com/dujiao-next/internal/modules/payment/application"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	paymentgormstore "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	settingsstore "github.com/dujiao-next/internal/modules/settings/infrastructure/gormstore"
	walletapp "github.com/dujiao-next/internal/modules/wallet/application"
	walletdomain "github.com/dujiao-next/internal/modules/wallet/domain"
	walletgormstore "github.com/dujiao-next/internal/modules/wallet/infrastructure/gormstore"

	"github.com/dujiao-next/internal/constants"
	applogger "github.com/dujiao-next/internal/logger"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/gorm"
)

type recordingNotificationEnqueuer struct {
	mu      sync.Mutex
	inputs  []notificationcontract.EnqueueInput
	enqueue error
}

func (e *recordingNotificationEnqueuer) Enqueue(input notificationcontract.EnqueueInput) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.inputs = append(e.inputs, input)
	return e.enqueue
}

func (e *recordingNotificationEnqueuer) snapshot() []notificationcontract.EnqueueInput {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]notificationcontract.EnqueueInput(nil), e.inputs...)
}

func TestHandleClosedOrderPaymentSucceededEnqueuesOperatorAlert(t *testing.T) {
	fixture := newManualConfirmFixture(t, constants.OrderStatusCanceled, 1)
	now := time.Now().UTC().Truncate(time.Second)
	fixture.order.CancelSource = constants.OrderCancelSourceAdmin
	fixture.order.CanceledAt = &now
	if err := fixture.db.Save(fixture.order).Error; err != nil {
		t.Fatalf("update canceled order failed: %v", err)
	}
	fixture.payment.Status = constants.PaymentStatusPending
	fixture.payment.ExceptionCode = ""
	fixture.payment.PaidAt = nil
	if err := fixture.db.Save(fixture.payment).Error; err != nil {
		t.Fatalf("update pending payment failed: %v", err)
	}

	enqueuer := &recordingNotificationEnqueuer{}
	secret := "test-guest-credential-secret-with-32-bytes"
	service := paymentapp.NewPaymentService(paymentapp.PaymentServiceOptions{
		OrderStore:          ordergormstore.New(fixture.db, secret),
		PaymentStore:        paymentgormstore.New(fixture.db, secret),
		ChannelStore:        paymentgormstore.NewChannelStore(fixture.db),
		ExpireMinutes:       15,
		NotificationService: enqueuer,
	})

	callbackInput := paymentapp.PaymentCallbackInput{
		PaymentID:   fixture.payment.ID,
		OrderNo:     fixture.order.OrderNo,
		ChannelID:   fixture.payment.ChannelID,
		Status:      constants.PaymentStatusSuccess,
		ProviderRef: "TX-CLOSED-ORDER-SUCCESS-001",
		Amount:      money.FromDecimal(decimal.NewFromInt(50)),
		Currency:    "CNY",
		PaidAt:      &now,
	}

	updated, err := service.HandleCallback(callbackInput)
	if err != nil {
		t.Fatalf("HandleCallback failed: %v", err)
	}
	if updated.Status != constants.PaymentStatusSuccess {
		t.Fatalf("payment status = %q, want success", updated.Status)
	}
	if updated.ExceptionCode != constants.PaymentExceptionClosedOrderSucceeded {
		t.Fatalf("exception code = %q, want %q", updated.ExceptionCode, constants.PaymentExceptionClosedOrderSucceeded)
	}

	order := fixture.reloadOrder(t)
	if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
		t.Fatalf("order must remain canceled and unpaid: status=%s paid_at=%v", order.Status, order.PaidAt)
	}

	inputs := enqueuer.snapshot()
	if len(inputs) != 1 {
		t.Fatalf("notification count = %d, want 1: %+v", len(inputs), inputs)
	}
	alert := inputs[0]
	if alert.EventType != constants.NotificationEventExceptionAlert {
		t.Fatalf("EventType = %q, want %q", alert.EventType, constants.NotificationEventExceptionAlert)
	}
	if alert.BizType != constants.NotificationBizTypePaymentCallback {
		t.Fatalf("BizType = %q, want %q", alert.BizType, constants.NotificationBizTypePaymentCallback)
	}
	if alert.BizID != updated.ID {
		t.Fatalf("BizID = %d, want %d", alert.BizID, updated.ID)
	}
	if alert.Data["alert_type"] != constants.PaymentExceptionClosedOrderSucceeded {
		t.Fatalf("alert_type = %v, want %q", alert.Data["alert_type"], constants.PaymentExceptionClosedOrderSucceeded)
	}
	if alert.Data["alert_level"] != "warning" {
		t.Fatalf("alert_level = %v, want warning", alert.Data["alert_level"])
	}
	for key, want := range map[string]any{
		"payment_id":     updated.ID,
		"order_id":       order.ID,
		"order_no":       order.OrderNo,
		"amount":         updated.Amount.String(),
		"currency":       updated.Currency,
		"exception_code": constants.PaymentExceptionClosedOrderSucceeded,
		"source":         constants.NotificationBizTypePaymentCallback,
	} {
		if alert.Data[key] != want {
			t.Fatalf("data[%q] = %#v, want %#v; full data=%+v", key, alert.Data[key], want, alert.Data)
		}
	}
	if occurredAt, ok := alert.Data["occurred_at"].(string); !ok || occurredAt == "" {
		t.Fatalf("occurred_at must be a non-empty string, got %#v", alert.Data["occurred_at"])
	}
	if message, ok := alert.Data["message"].(string); !ok || message == "" {
		t.Fatalf("message must be a non-empty string, got %#v", alert.Data["message"])
	}

	if _, err := service.HandleCallback(callbackInput); err != nil {
		t.Fatalf("idempotent HandleCallback failed: %v", err)
	}
	if got := len(enqueuer.snapshot()); got != 1 {
		t.Fatalf("notification count after idempotent callback = %d, want 1", got)
	}
}

type lateEmailTask struct {
	orderID uint
	status  string
}

type recordingLateQueue struct {
	mu            sync.Mutex
	emails        []lateEmailTask
	autoFulfills  []uint
	affiliate     []uint
	botMessages   []paymentcontract.BotNotification
	walletExpires []uint
}

func (q *recordingLateQueue) Enabled() bool { return true }
func (q *recordingLateQueue) EnqueueTimeoutCancel(uint, time.Duration) error {
	return nil
}
func (q *recordingLateQueue) EnqueueStatusEmail(orderID uint, status string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.emails = append(q.emails, lateEmailTask{orderID: orderID, status: status})
	return nil
}
func (q *recordingLateQueue) EnqueueOrderAutoFulfill(orderID uint) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.autoFulfills = append(q.autoFulfills, orderID)
	return nil
}
func (q *recordingLateQueue) EnqueueAffiliateOrderPaid(orderID uint) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.affiliate = append(q.affiliate, orderID)
	return nil
}
func (q *recordingLateQueue) EnqueueBotNotification(input paymentcontract.BotNotification) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.botMessages = append(q.botMessages, input)
	return nil
}
func (q *recordingLateQueue) EnqueueWalletRechargeExpire(paymentID uint, _ time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.walletExpires = append(q.walletExpires, paymentID)
	return nil
}
func (q *recordingLateQueue) emailStatuses() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	result := make([]string, 0, len(q.emails))
	for _, email := range q.emails {
		result = append(result, email.status)
	}
	return result
}
func (q *recordingLateQueue) countEmail(status string) int {
	var count int
	for _, got := range q.emailStatuses() {
		if got == status {
			count++
		}
	}
	return count
}

func (q *recordingLateQueue) countAutoFulfills() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.autoFulfills)
}

type lateFixtureOptions struct {
	status                   string
	cancelSource             string
	total                    int64
	wallet                   int64
	paymentAmount            int64
	itemType                 string
	quantity                 int
	manualStock              int
	stockSet                 bool
	cardCount                int
	cardSet                  bool
	superseded               bool
	paid                     bool
	enabled                  bool
	cancelSourceSet          bool
	inflateAmountAfterReopen bool
	coupon                   bool
	discount                 int64
}

type lateFixture struct {
	t         *testing.T
	db        *gorm.DB
	service   *paymentapp.PaymentService
	queue     *recordingLateQueue
	alerts    *recordingNotificationEnqueuer
	settings  *settingsapp.Service
	order     *orderdomain.Order
	payment   *paymentdomain.Payment
	coupon    *coupondomain.Coupon
	channelID uint
}

func newLateFixture(t *testing.T, opts lateFixtureOptions) *lateFixture {
	t.Helper()

	if opts.status == "" {
		opts.status = constants.OrderStatusCanceled
	}
	if !opts.cancelSourceSet && opts.cancelSource == "" && opts.status == constants.OrderStatusCanceled {
		opts.cancelSource = constants.OrderCancelSourceExpired
	}
	if opts.total == 0 {
		opts.total = 50
	}
	if opts.coupon && opts.discount == 0 {
		opts.discount = 10
	}
	payableAmount := opts.total - opts.discount
	if opts.itemType == "" {
		opts.itemType = constants.FulfillmentTypeManual
	}
	if opts.quantity == 0 {
		opts.quantity = 1
	}
	if !opts.stockSet && opts.itemType == constants.FulfillmentTypeManual {
		opts.manualStock = 1
	}
	if !opts.cardSet && opts.itemType == constants.FulfillmentTypeAuto {
		opts.cardCount = 1
	}
	if opts.paymentAmount == 0 {
		opts.paymentAmount = payableAmount
	}

	dsn := fmt.Sprintf(
		"file:late_recovery_%d?mode=memory&cache=shared&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		time.Now().UnixNano(),
	)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open late recovery sqlite failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql db failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	if err := db.AutoMigrate(
		&userdomain.User{},
		&productdomain.Product{},
		&productdomain.ProductSKU{},
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&fulfillmentdomain.Fulfillment{},
		&paymentdomain.PaymentChannel{},
		&paymentdomain.Payment{},
		&cardsecretdomain.Batch{},
		&cardsecretdomain.Secret{},
		&coupondomain.Coupon{},
		&coupondomain.CouponUsage{},
		&walletdomain.Account{},
		&walletdomain.Transaction{},
		&settingsstore.SettingRecord{},
	); err != nil {
		t.Fatalf("auto migrate late recovery tables failed: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	orderNo := fmt.Sprintf("LATE-%d", now.UnixNano())
	user := &userdomain.User{
		Email:        fmt.Sprintf("late-buyer-%d@example.com", now.UnixNano()),
		PasswordHash: "test-password-hash",
		DisplayName:  "Late Buyer",
		Status:       constants.UserStatusActive,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := db.Create(user).Error; err != nil {
		t.Fatalf("create late recovery user failed: %v", err)
	}
	if err := db.Create(&walletdomain.Account{
		UserID:    user.ID,
		Balance:   money.FromDecimal(decimal.Zero),
		CreatedAt: now,
		UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create wallet account failed: %v", err)
	}

	var coupon *coupondomain.Coupon
	var couponID *uint
	if opts.coupon {
		coupon = &coupondomain.Coupon{
			Code:         fmt.Sprintf("LATE-COUPON-%d", now.UnixNano()),
			Type:         constants.CouponTypeFixed,
			Value:        money.FromDecimal(decimal.NewFromInt(opts.discount)),
			MinAmount:    money.FromDecimal(decimal.Zero),
			MaxDiscount:  money.FromDecimal(decimal.NewFromInt(opts.discount)),
			UsageLimit:   0,
			UsedCount:    0,
			PerUserLimit: 1,
			ScopeType:    constants.ScopeTypeProduct,
			ScopeRefIDs:  "[11]",
			ScopeSKUIDs:  "[21]",
			IsActive:     true,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		if err := db.Create(coupon).Error; err != nil {
			t.Fatalf("create coupon failed: %v", err)
		}
		couponID = &coupon.ID
	}

	order := &orderdomain.Order{
		OrderNo:          orderNo,
		UserID:           user.ID,
		GuestEmail:       "buyer@example.com",
		CouponID:         couponID,
		Status:           opts.status,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(opts.total)),
		DiscountAmount:   money.FromDecimal(decimal.NewFromInt(opts.discount)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(payableAmount)),
		WalletPaidAmount: money.FromDecimal(decimal.NewFromInt(opts.wallet)),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(payableAmount - opts.wallet)),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if opts.status == constants.OrderStatusCanceled {
		order.CanceledAt = &now
	}
	if opts.paid {
		order.PaidAt = &now
	}
	if opts.cancelSource != "" || opts.status == constants.OrderStatusCanceled {
		order.CancelSource = opts.cancelSource
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create late order failed: %v", err)
	}
	if coupon != nil {
		canceledUsage := &coupondomain.CouponUsage{
			CouponID:       coupon.ID,
			UserID:         user.ID,
			OrderID:        order.ID,
			DiscountAmount: money.FromDecimal(decimal.NewFromInt(opts.discount)),
			CreatedAt:      now,
		}
		if err := db.Create(canceledUsage).Error; err != nil {
			t.Fatalf("create canceled coupon usage failed: %v", err)
		}
		if err := db.Model(&coupondomain.CouponUsage{}).
			Where("id = ?", canceledUsage.ID).
			Update("deleted_at", now).Error; err != nil {
			t.Fatalf("mark coupon usage canceled failed: %v", err)
		}
	}

	unitPrice := payableAmount / int64(opts.quantity)
	item := &orderdomain.OrderItem{
		OrderID:         order.ID,
		ProductID:       11,
		SKUID:           21,
		TitleJSON:       jsonmap.JSON{"zh-CN": "迟到支付商品"},
		Quantity:        opts.quantity,
		UnitPrice:       money.FromDecimal(decimal.NewFromInt(unitPrice)),
		TotalPrice:      money.FromDecimal(decimal.NewFromInt(payableAmount)),
		FulfillmentType: opts.itemType,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(item).Error; err != nil {
		t.Fatalf("create late order item failed: %v", err)
	}

	product := &productdomain.Product{
		ID:               11,
		Slug:             "late-recovery-product",
		TitleJSON:        jsonmap.JSON{"zh-CN": "迟到支付商品"},
		FulfillmentType:  opts.itemType,
		ManualStockTotal: opts.manualStock,
		IsActive:         true,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(product).Error; err != nil {
		t.Fatalf("create product failed: %v", err)
	}
	sku := &productdomain.ProductSKU{
		ID:               21,
		ProductID:        11,
		SKUCode:          productdomain.DefaultSKUCode,
		SpecValuesJSON:   jsonmap.JSON{"zh-CN": "默认规格"},
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(unitPrice)),
		ManualStockTotal: opts.manualStock,
		IsActive:         true,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(sku).Error; err != nil {
		t.Fatalf("create sku failed: %v", err)
	}
	if opts.itemType == constants.FulfillmentTypeAuto {
		for i := 0; i < opts.cardCount; i++ {
			if err := db.Create(&cardsecretdomain.Secret{
				ProductID: 11,
				SKUID:     21,
				Secret:    fmt.Sprintf("LATE-CARD-%s-%d", orderNo, i),
				Status:    cardsecretdomain.StatusAvailable,
				CreatedAt: now,
				UpdatedAt: now,
			}).Error; err != nil {
				t.Fatalf("create card secret failed: %v", err)
			}
		}
	}

	channel := &paymentdomain.PaymentChannel{
		Name:            "Late Recovery Channel",
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionQR,
		ConfigJSON:      jsonmap.JSON{},
		IsActive:        true,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create payment channel failed: %v", err)
	}
	payment := &paymentdomain.Payment{
		OrderID:        order.ID,
		ChannelID:      channel.ID,
		ProviderType:   channel.ProviderType,
		ChannelType:    channel.ChannelType,
		Amount:         money.FromDecimal(decimal.NewFromInt(opts.paymentAmount)),
		Currency:       "CNY",
		Status:         constants.PaymentStatusPending,
		GatewayOrderNo: order.OrderNo,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if opts.superseded {
		payment.SupersededAt = &now
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create late payment failed: %v", err)
	}

	settingsStore := settingsstore.New(db)
	settingsService := settingsapp.NewService(settingsStore)
	if _, err := settingsStore.Upsert(constants.SettingKeyPaymentRecoveryConfig, jsonmap.JSON{
		constants.SettingFieldLatePaymentAutoRecover: opts.enabled,
	}); err != nil {
		t.Fatalf("upsert recovery setting failed: %v", err)
	}
	if _, err := settingsStore.Upsert(constants.SettingKeySMTPConfig, jsonmap.JSON{
		"enabled":                    true,
		"order_notification_enabled": true,
	}); err != nil {
		t.Fatalf("upsert smtp setting failed: %v", err)
	}

	queue := &recordingLateQueue{}
	alerts := &recordingNotificationEnqueuer{}
	walletRepo := walletgormstore.New(db)
	walletService := walletapp.NewService(walletapp.Options{
		Repository:   walletRepo,
		Transactions: walletRepo,
	})
	basePaymentStore := paymentgormstore.New(db, "test-guest-credential-secret-with-32-bytes")
	var paymentStore paymentcontract.Store = basePaymentStore
	if opts.inflateAmountAfterReopen {
		paymentStore = &lateAmountChangedPaymentStore{
			Store:  basePaymentStore,
			db:     db,
			secret: "test-guest-credential-secret-with-32-bytes",
		}
	}
	service := paymentapp.NewPaymentService(paymentapp.PaymentServiceOptions{
		OrderStore:          ordergormstore.New(db, "test-guest-credential-secret-with-32-bytes"),
		ProductRepo:         productgormstore.NewProductStore(db),
		ProductSKURepo:      productgormstore.NewSKUStore(db),
		PaymentStore:        paymentStore,
		ChannelStore:        paymentgormstore.NewChannelStore(db),
		Queue:               queue,
		WalletRepo:          walletRepo,
		WalletService:       walletService,
		SettingService:      settingsService,
		NotificationService: alerts,
		ExpireMinutes:       15,
	})

	return &lateFixture{
		t:         t,
		db:        db,
		service:   service,
		queue:     queue,
		alerts:    alerts,
		settings:  settingsService,
		order:     order,
		payment:   payment,
		coupon:    coupon,
		channelID: channel.ID,
	}
}

func (f *lateFixture) callback(amount int64) (*paymentdomain.Payment, error) {
	f.t.Helper()
	now := time.Now().UTC()
	if amount == 0 {
		amount = f.payment.Amount.Decimal.IntPart()
	}
	return f.service.HandleCallback(paymentapp.PaymentCallbackInput{
		PaymentID:   f.payment.ID,
		OrderNo:     f.order.OrderNo,
		ChannelID:   f.channelID,
		Status:      constants.PaymentStatusSuccess,
		ProviderRef: fmt.Sprintf("TX-%s", f.order.OrderNo),
		Amount:      money.FromDecimal(decimal.NewFromInt(amount)),
		Currency:    "CNY",
		PaidAt:      &now,
	})
}

func (f *lateFixture) reloadOrder() orderdomain.Order {
	f.t.Helper()
	var order orderdomain.Order
	if err := f.db.First(&order, f.order.ID).Error; err != nil {
		f.t.Fatalf("reload order failed: %v", err)
	}
	return order
}

func (f *lateFixture) reloadPayment() paymentdomain.Payment {
	f.t.Helper()
	var payment paymentdomain.Payment
	if err := f.db.First(&payment, f.payment.ID).Error; err != nil {
		f.t.Fatalf("reload payment failed: %v", err)
	}
	return payment
}

func (f *lateFixture) countSecrets(status string) int64 {
	f.t.Helper()
	var count int64
	if err := f.db.Model(&cardsecretdomain.Secret{}).
		Where("product_id = ? AND sku_id = ? AND status = ?", 11, 21, status).
		Count(&count).Error; err != nil {
		f.t.Fatalf("count card secrets failed: %v", err)
	}
	return count
}

func (f *lateFixture) manualStock() (total, locked, sold int) {
	f.t.Helper()
	var sku productdomain.ProductSKU
	if err := f.db.First(&sku, 21).Error; err != nil {
		f.t.Fatalf("reload sku failed: %v", err)
	}
	return sku.ManualStockTotal, sku.ManualStockLocked, sku.ManualStockSold
}

func (f *lateFixture) walletTransactionCount() int64 {
	f.t.Helper()
	var count int64
	if err := f.db.Model(&walletdomain.Transaction{}).
		Where("user_id = ?", f.order.UserID).
		Count(&count).Error; err != nil {
		f.t.Fatalf("count wallet transactions failed: %v", err)
	}
	return count
}

func (f *lateFixture) walletBalance() money.Amount {
	f.t.Helper()
	var account walletdomain.Account
	if err := f.db.Where("user_id = ?", f.order.UserID).First(&account).Error; err != nil {
		f.t.Fatalf("load wallet account failed: %v", err)
	}
	return account.Balance
}

func (f *lateFixture) couponUsageCount(includeDeleted bool) int64 {
	f.t.Helper()
	query := f.db.Model(&coupondomain.CouponUsage{}).Where("order_id = ?", f.order.ID)
	if includeDeleted {
		query = query.Unscoped()
	} else {
		query = query.Where("deleted_at IS NULL")
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		f.t.Fatalf("count coupon usages failed: %v", err)
	}
	return count
}

func (f *lateFixture) reloadCoupon() coupondomain.Coupon {
	f.t.Helper()
	var coupon coupondomain.Coupon
	if err := f.db.First(&coupon, f.coupon.ID).Error; err != nil {
		f.t.Fatalf("reload coupon failed: %v", err)
	}
	return coupon
}

func (f *lateFixture) fulfillAuto() *fulfillmentdomain.Fulfillment {
	f.t.Helper()
	orderStore := ordergormstore.New(f.db, "test-guest-credential-secret-with-32-bytes")
	fulfillmentService := fulfillmentapp.New(fulfillmentapp.Options{
		OrderStore:       orderStore,
		FulfillmentStore: fulfillmentgormstore.New(f.db),
	})
	result, err := fulfillmentService.CreateAuto(f.order.ID)
	if err != nil {
		f.t.Fatalf("create auto fulfillment failed: %v", err)
	}
	return result
}

func (f *lateFixture) alertTypes() []string {
	f.t.Helper()
	result := make([]string, 0)
	for _, input := range f.alerts.snapshot() {
		if input.EventType != constants.NotificationEventExceptionAlert {
			continue
		}
		if alertType, ok := input.Data["alert_type"].(string); ok {
			result = append(result, alertType)
		}
	}
	return result
}

func (f *lateFixture) exceptionAlertCount(alertType string) int {
	var count int
	for _, got := range f.alertTypes() {
		if got == alertType {
			count++
		}
	}
	return count
}

func installLateLogObserver(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	oldLogger := applogger.L
	core, logs := observer.New(zap.InfoLevel)
	applogger.L = zap.New(core)
	t.Cleanup(func() { applogger.L = oldLogger })
	return logs
}

func assertLateLogContains(t *testing.T, logs *observer.ObservedLogs, event string, fields map[string]string) {
	t.Helper()
	for _, entry := range logs.All() {
		if entry.Message != event {
			continue
		}
		for key, want := range fields {
			got := ""
			for _, field := range entry.Context {
				if field.Key == key {
					got = field.String
					if got == "" {
						switch field.Type {
						case zapcore.Int8Type, zapcore.Int16Type, zapcore.Int32Type,
							zapcore.Int64Type, zapcore.Uint8Type, zapcore.Uint16Type,
							zapcore.Uint32Type, zapcore.Uint64Type:
							got = strconv.FormatInt(field.Integer, 10)
						default:
							if field.Interface != nil {
								got = fmt.Sprint(field.Interface)
							}
						}
					}
					break
				}
			}
			if got != want {
				t.Fatalf("log %s field %s = %q, want %q; entry=%+v", event, key, got, want, entry)
			}
		}
		return
	}
	messages := make([]string, 0)
	for _, entry := range logs.All() {
		messages = append(messages, entry.Message)
	}
	t.Fatalf("log event %q not found; messages=%v", event, messages)
}

func assertNoLateLog(t *testing.T, logs *observer.ObservedLogs, event string) {
	t.Helper()
	for _, entry := range logs.All() {
		if entry.Message == event {
			t.Fatalf("unexpected log event %q: %+v", event, entry)
		}
	}
}

func TestHandleCallbackLatePaymentRecoversCanceledExpiredOrderWithStock(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:     true,
		itemType:    constants.FulfillmentTypeManual,
		manualStock: 1,
		quantity:    1,
		coupon:      true,
	})
	logs := installLateLogObserver(t)

	updated, err := fixture.callback(40)
	if err != nil {
		t.Fatalf("HandleCallback failed: %v", err)
	}
	if updated.Status != constants.PaymentStatusSuccess || updated.ExceptionCode != "" {
		t.Fatalf("payment state = status:%s exception:%s, want success/empty", updated.Status, updated.ExceptionCode)
	}
	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusPaid || order.PaidAt == nil {
		t.Fatalf("order not recovered: status=%s paid_at=%v", order.Status, order.PaidAt)
	}
	if order.CancelSource != "" {
		t.Fatalf("CancelSource = %q, want empty after reopen", order.CancelSource)
	}
	if updated.SupersededAt != nil {
		t.Fatalf("SupersededAt = %v, want nil", updated.SupersededAt)
	}
	if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 1 {
		t.Fatalf("manual stock total/locked/sold = %d/%d/%d, want 1/0/1", 1, locked, sold)
	}
	if got := fixture.couponUsageCount(false); got != 1 {
		t.Fatalf("active coupon usage count = %d, want 1", got)
	}
	if got := fixture.couponUsageCount(true); got != 2 {
		t.Fatalf("coupon usage rows including canceled record = %d, want 2", got)
	}
	if coupon := fixture.reloadCoupon(); coupon.UsedCount != 1 {
		t.Fatalf("coupon used count = %d, want 1", coupon.UsedCount)
	}
	if got := fixture.queue.countEmail(constants.OrderStatusPaid); got != 1 {
		t.Fatalf("paid status email count = %d, want 1; all=%v", got, fixture.queue.emailStatuses())
	}
	if got := fixture.exceptionAlertCount(constants.PaymentExceptionClosedOrderSucceeded); got != 0 {
		t.Fatalf("closed-order alerts = %d, want 0", got)
	}
	assertLateLogContains(t, logs, "payment_late_recovered", map[string]string{
		"payment_id": fmt.Sprint(fixture.payment.ID),
		"order_id":   fmt.Sprint(fixture.order.ID),
		"order_no":   fixture.order.OrderNo,
		"amount":     "40",
		"currency":   "CNY",
	})
}

func TestHandleCallbackLatePaymentAutoCardReachesUsedAfterFulfillment(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:   true,
		itemType:  constants.FulfillmentTypeAuto,
		cardCount: 1,
		cardSet:   true,
	})

	updated, err := fixture.callback(50)
	if err != nil {
		t.Fatalf("HandleCallback failed: %v", err)
	}
	if updated.Status != constants.PaymentStatusSuccess || updated.ExceptionCode != "" {
		t.Fatalf("payment state = %+v", updated)
	}
	if order := fixture.reloadOrder(); order.Status != constants.OrderStatusPaid || order.PaidAt == nil {
		t.Fatalf("recovered order = %+v", order)
	}
	if got := fixture.countSecrets(cardsecretdomain.StatusReserved); got != 1 {
		t.Fatalf("reserved cards = %d, want 1 before fulfillment worker", got)
	}
	if got := fixture.queue.countAutoFulfills(); got != 1 {
		t.Fatalf("auto fulfillment enqueues = %d, want 1", got)
	}

	fulfillment := fixture.fulfillAuto()
	if fulfillment == nil || fulfillment.Status != constants.FulfillmentStatusDelivered {
		t.Fatalf("fulfillment = %+v, want delivered", fulfillment)
	}
	if got := fixture.countSecrets(cardsecretdomain.StatusUsed); got != 1 {
		t.Fatalf("used cards = %d, want 1 after fulfillment", got)
	}
	if got := fixture.countSecrets(cardsecretdomain.StatusReserved); got != 0 {
		t.Fatalf("reserved cards after fulfillment = %d, want 0", got)
	}
	if order := fixture.reloadOrder(); order.Status != constants.OrderStatusCompleted {
		t.Fatalf("order status after fulfillment = %s, want completed", order.Status)
	}
}

func TestHandleCallbackLatePaymentInsufficientStockKeepsPaymentSuccessAndException(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:     true,
		itemType:    constants.FulfillmentTypeManual,
		manualStock: 0,
		stockSet:    true,
	})
	logs := installLateLogObserver(t)

	updated, err := fixture.callback(50)
	if err != nil {
		t.Fatalf("stock shortage should be settled and returned as nil error, got %v", err)
	}
	if updated == nil {
		t.Fatal("settled payment is nil")
	}
	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
		t.Fatalf("order must remain canceled/unpaid: status=%s paid_at=%v", order.Status, order.PaidAt)
	}
	payment := fixture.reloadPayment()
	if payment.Status != constants.PaymentStatusSuccess ||
		payment.ExceptionCode != constants.PaymentExceptionClosedOrderSucceeded ||
		payment.PaidAt == nil || payment.CallbackAt == nil {
		t.Fatalf("payment not settled: status=%s exception=%s paid=%v callback=%v",
			payment.Status, payment.ExceptionCode, payment.PaidAt, payment.CallbackAt)
	}
	if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 0 {
		t.Fatalf("manual stock locked/sold = %d/%d, want 0/0", locked, sold)
	}
	if got := fixture.alertTypes(); len(got) != 1 || got[0] != "late_payment_recover_insufficient_stock" {
		t.Fatalf("alert types = %v, want only late stock alert", got)
	}
	if got := fixture.queue.countEmail(constants.OrderEmailStatusPaidStockShortage); got != 1 {
		t.Fatalf("stock shortage email count = %d, want 1", got)
	}
	if got := fixture.queue.countEmail(constants.OrderStatusPaid); got != 0 {
		t.Fatalf("paid email count = %d, want 0", got)
	}
	assertLateLogContains(t, logs, "payment_late_recover_insufficient_stock", map[string]string{
		"payment_id": fmt.Sprint(fixture.payment.ID),
		"order_id":   fmt.Sprint(fixture.order.ID),
		"order_no":   fixture.order.OrderNo,
	})
}

func TestHandleCallbackLatePaymentAfterStockShortageDoesNotRecoverWhenStockReplenished(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:     true,
		itemType:    constants.FulfillmentTypeManual,
		manualStock: 0,
		stockSet:    true,
	})

	if _, err := fixture.callback(50); err != nil {
		t.Fatalf("first callback failed: %v", err)
	}
	if err := fixture.db.Model(&productdomain.ProductSKU{}).
		Where("id = ?", 21).
		Update("manual_stock_total", 1).Error; err != nil {
		t.Fatalf("replenish stock failed: %v", err)
	}

	updated, err := fixture.callback(50)
	if err != nil {
		t.Fatalf("idempotent second callback failed: %v", err)
	}
	if updated.Status != constants.PaymentStatusSuccess ||
		updated.ExceptionCode != constants.PaymentExceptionClosedOrderSucceeded {
		t.Fatalf("payment changed after idempotent retry: %+v", updated)
	}
	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
		t.Fatalf("replenished stock must not reopen after one-time settlement: status=%s paid=%v", order.Status, order.PaidAt)
	}
	if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 0 {
		t.Fatalf("stock changed after idempotent retry: locked=%d sold=%d", locked, sold)
	}
	if got := len(fixture.alertTypes()); got != 1 {
		t.Fatalf("alerts = %d, want 1", got)
	}
	if got := fixture.queue.countEmail(constants.OrderEmailStatusPaidStockShortage); got != 1 {
		t.Fatalf("shortage emails = %d, want 1", got)
	}
}

func TestHandleCallbackLatePaymentSkipsRefundedOrderStatuses(t *testing.T) {
	for _, status := range []string{constants.OrderStatusRefunded, constants.OrderStatusPartiallyRefunded} {
		t.Run(status, func(t *testing.T) {
			fixture := newLateFixture(t, lateFixtureOptions{
				status:       status,
				cancelSource: constants.OrderCancelSourceExpired,
				paid:         true,
				enabled:      true,
				manualStock:  1,
				stockSet:     true,
			})
			logs := installLateLogObserver(t)

			updated, err := fixture.callback(50)
			if err != nil {
				t.Fatalf("callback failed: %v", err)
			}
			if updated.Status != constants.PaymentStatusSuccess {
				t.Fatalf("payment status = %s, want success", updated.Status)
			}
			if updated.ExceptionCode != constants.PaymentExceptionDuplicateSucceeded {
				t.Fatalf("exception code = %q, want %q", updated.ExceptionCode, constants.PaymentExceptionDuplicateSucceeded)
			}
			order := fixture.reloadOrder()
			if order.Status != status || order.PaidAt == nil {
				t.Fatalf("refunded order semantics changed: status=%s paid=%v", order.Status, order.PaidAt)
			}
			if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 0 {
				t.Fatalf("stock was consumed: locked=%d sold=%d", locked, sold)
			}
			if got := fixture.queue.emailStatuses(); len(got) != 0 {
				t.Fatalf("emails = %v, want none", got)
			}
			assertNoLateLog(t, logs, "payment_late_recovered")
			assertNoLateLog(t, logs, "payment_late_recover_skipped")
		})
	}
}

func TestHandleCallbackLatePaymentInsufficientStockConcurrentCallbacksNotifyOnce(t *testing.T) {
	tests := []struct {
		name          string
		options       lateFixtureOptions
		wantAlert     string
		wantEmails    []string
		wantStockMail int
	}{
		{
			name: "insufficient stock",
			options: lateFixtureOptions{
				enabled:     true,
				itemType:    constants.FulfillmentTypeManual,
				manualStock: 0,
				stockSet:    true,
			},
			wantAlert: "late_payment_recover_insufficient_stock",
			wantEmails: []string{
				constants.OrderEmailStatusPaidStockShortage,
			},
			wantStockMail: 1,
		},
		{
			name: "amount changed",
			options: lateFixtureOptions{
				enabled:                  true,
				itemType:                 constants.FulfillmentTypeManual,
				manualStock:              1,
				stockSet:                 true,
				inflateAmountAfterReopen: true,
			},
			wantAlert:  "late_payment_recover_amount_changed",
			wantEmails: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newLateFixture(t, tt.options)

			var wg sync.WaitGroup
			errs := make(chan error, 2)
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, err := fixture.callback(50)
					errs <- err
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatalf("concurrent callback returned error: %v", err)
				}
			}

			order := fixture.reloadOrder()
			if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
				t.Fatalf("order changed: status=%s paid=%v", order.Status, order.PaidAt)
			}
			payment := fixture.reloadPayment()
			if payment.Status != constants.PaymentStatusSuccess ||
				payment.ExceptionCode != constants.PaymentExceptionClosedOrderSucceeded ||
				payment.PaidAt == nil || payment.CallbackAt == nil {
				t.Fatalf("unexpected final payment: %+v", payment)
			}
			if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 0 {
				t.Fatalf("stock occupied: locked=%d sold=%d", locked, sold)
			}
			alerts := fixture.alertTypes()
			if len(alerts) != 1 || alerts[0] != tt.wantAlert {
				t.Fatalf("alerts = %v, want exactly one %s alert", alerts, tt.wantAlert)
			}
			if got := fixture.queue.emailStatuses(); !equalStringSlices(got, tt.wantEmails) {
				t.Fatalf("emails = %v, want %v", got, tt.wantEmails)
			}
			if got := fixture.queue.countEmail(constants.OrderEmailStatusPaidStockShortage); got != tt.wantStockMail {
				t.Fatalf("stock shortage emails = %d, want %d", got, tt.wantStockMail)
			}
		})
	}
}

func equalStringSlices(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestHandleCallbackLatePaymentUnderpaidDoesNotReopenOrder(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:       true,
		total:         100,
		paymentAmount: 80,
		manualStock:   1,
		stockSet:      true,
	})
	logs := installLateLogObserver(t)

	updated, err := fixture.callback(80)
	if err != nil {
		t.Fatalf("callback failed: %v", err)
	}
	if updated.ExceptionCode != constants.PaymentExceptionClosedOrderSucceeded {
		t.Fatalf("exception = %q, want %q", updated.ExceptionCode, constants.PaymentExceptionClosedOrderSucceeded)
	}
	if updated.ExceptionCode == constants.PaymentExceptionUnderpaidSucceeded {
		t.Fatal("canceled underpaid payment must not use wallet-credit underpaid exception")
	}
	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
		t.Fatalf("order reopened: status=%s paid=%v", order.Status, order.PaidAt)
	}
	if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 0 {
		t.Fatalf("stock changed: locked=%d sold=%d", locked, sold)
	}
	if got := fixture.walletTransactionCount(); got != 0 {
		t.Fatalf("wallet transactions = %d, want 0", got)
	}
	if balance := fixture.walletBalance(); !balance.IsZero() {
		t.Fatalf("wallet balance = %s, want zero", balance.String())
	}
	assertNoLateLog(t, logs, "payment_callback_underpaid_credited_to_wallet")
	assertLateLogContains(t, logs, "payment_late_recover_skipped", map[string]string{"reason": "underpaid"})
}

func TestHandleCallbackLatePaymentSkipsNonExpiredCancelSource(t *testing.T) {
	for _, source := range []string{
		constants.OrderCancelSourceBuyer,
		constants.OrderCancelSourceAdmin,
		constants.OrderCancelSourceSystem,
		"",
	} {
		t.Run(fmt.Sprintf("source=%q", source), func(t *testing.T) {
			fixture := newLateFixture(t, lateFixtureOptions{
				enabled:         true,
				cancelSource:    source,
				cancelSourceSet: true,
				manualStock:     1,
				stockSet:        true,
			})
			logs := installLateLogObserver(t)

			updated, err := fixture.callback(50)
			if err != nil {
				t.Fatalf("callback failed: %v", err)
			}
			if updated.ExceptionCode != constants.PaymentExceptionClosedOrderSucceeded {
				t.Fatalf("exception = %q, want closed order exception", updated.ExceptionCode)
			}
			order := fixture.reloadOrder()
			if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
				t.Fatalf("order reopened: %+v", order)
			}
			if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 0 {
				t.Fatalf("stock changed: %d/%d", locked, sold)
			}
			assertLateLogContains(t, logs, "payment_late_recover_skipped", map[string]string{
				"reason": "cancel_source_not_allowed",
			})
		})
	}
}

func TestHandleCallbackLatePaymentSkipsSupersededPayment(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:     true,
		superseded:  true,
		manualStock: 1,
		stockSet:    true,
	})
	logs := installLateLogObserver(t)

	updated, err := fixture.callback(50)
	if err != nil {
		t.Fatalf("callback failed: %v", err)
	}
	if updated.ExceptionCode != constants.PaymentExceptionSupersededSucceeded {
		t.Fatalf("exception = %q, want %q", updated.ExceptionCode, constants.PaymentExceptionSupersededSucceeded)
	}
	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
		t.Fatalf("superseded callback reopened order: %+v", order)
	}
	assertLateLogContains(t, logs, "payment_late_recover_skipped", map[string]string{"reason": "superseded"})
}

func TestHandleCallbackLatePaymentSkipsWalletNotReleased(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:     true,
		wallet:      10,
		total:       50,
		manualStock: 1,
		stockSet:    true,
	})
	logs := installLateLogObserver(t)

	updated, err := fixture.callback(50)
	if err != nil {
		t.Fatalf("callback failed: %v", err)
	}
	if updated.ExceptionCode != constants.PaymentExceptionClosedOrderSucceeded {
		t.Fatalf("exception = %q, want closed order exception", updated.ExceptionCode)
	}
	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
		t.Fatalf("wallet-dirty canceled order was reopened: %+v", order)
	}
	if got := fixture.walletTransactionCount(); got != 0 {
		t.Fatalf("wallet transactions = %d, want 0", got)
	}
	assertLateLogContains(t, logs, "payment_late_recover_skipped", map[string]string{"reason": "wallet_not_released"})
}

func TestHandleCallbackLatePaymentDisabledBySwitchMatchesLegacyBehavior(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:     false,
		manualStock: 1,
		stockSet:    true,
	})
	logs := installLateLogObserver(t)

	updated, err := fixture.callback(50)
	if err != nil {
		t.Fatalf("callback failed: %v", err)
	}
	if updated.ExceptionCode != constants.PaymentExceptionClosedOrderSucceeded {
		t.Fatalf("exception = %q, want %q", updated.ExceptionCode, constants.PaymentExceptionClosedOrderSucceeded)
	}
	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
		t.Fatalf("disabled recovery changed order: %+v", order)
	}
	if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 0 {
		t.Fatalf("stock changed: locked=%d sold=%d", locked, sold)
	}
	if got := fixture.exceptionAlertCount(constants.PaymentExceptionClosedOrderSucceeded); got != 1 {
		t.Fatalf("closed alerts = %d, want 1", got)
	}
	if got := fixture.queue.countEmail(constants.OrderEmailStatusPaidStockShortage); got != 0 {
		t.Fatalf("shortage emails = %d, want 0", got)
	}
	assertNoLateLog(t, logs, "payment_late_recovered")
	assertNoLateLog(t, logs, "payment_late_recover_skipped")
}

func TestHandleCallbackLatePaymentDuplicateCallbackIsIdempotent(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:     true,
		manualStock: 1,
		stockSet:    true,
	})

	first, err := fixture.callback(50)
	if err != nil {
		t.Fatalf("first callback failed: %v", err)
	}
	if first.Status != constants.PaymentStatusSuccess || first.ExceptionCode != "" {
		t.Fatalf("unexpected first payment: %+v", first)
	}
	if _, err := fixture.callback(50); err != nil {
		t.Fatalf("duplicate callback failed: %v", err)
	}
	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusPaid || order.PaidAt == nil {
		t.Fatalf("idempotent callback changed order: %+v", order)
	}
	if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 1 {
		t.Fatalf("stock changed by duplicate: locked=%d sold=%d", locked, sold)
	}
	if got := fixture.queue.countEmail(constants.OrderStatusPaid); got != 1 {
		t.Fatalf("paid emails = %d, want 1", got)
	}
	if got := len(fixture.alertTypes()); got != 0 {
		t.Fatalf("alerts = %v, want none", fixture.alertTypes())
	}
}

func TestHandleCallbackLatePaymentInfrastructureErrorReturnsErrorForRetry(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:   true,
		itemType:  constants.FulfillmentTypeAuto,
		cardCount: 1,
		cardSet:   true,
	})
	if err := fixture.db.Exec(`
		CREATE TRIGGER fail_late_recover_order_update
		BEFORE UPDATE ON orders
		BEGIN
			SELECT RAISE(ABORT, 'injected late recovery failure');
		END;
	`).Error; err != nil {
		t.Fatalf("create trigger failed: %v", err)
	}

	if _, err := fixture.callback(50); err == nil {
		t.Fatal("infrastructure error must be returned for gateway retry")
	}
	payment := fixture.reloadPayment()
	if payment.Status != constants.PaymentStatusPending ||
		payment.ExceptionCode != "" ||
		payment.PaidAt != nil ||
		payment.CallbackAt != nil {
		t.Fatalf("failed transaction must roll back payment: %+v", payment)
	}
	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
		t.Fatalf("failed transaction changed order: %+v", order)
	}
	if got := fixture.countSecrets(cardsecretdomain.StatusReserved); got != 0 {
		t.Fatalf("reserved cards = %d, want 0 after rollback", got)
	}

	if err := fixture.db.Exec("DROP TRIGGER IF EXISTS fail_late_recover_order_update").Error; err != nil {
		t.Fatalf("drop trigger failed: %v", err)
	}
	updated, err := fixture.callback(50)
	if err != nil {
		t.Fatalf("retry after trigger removal failed: %v", err)
	}
	if updated.Status != constants.PaymentStatusSuccess || updated.ExceptionCode != "" {
		t.Fatalf("retry payment = %+v", updated)
	}
	order = fixture.reloadOrder()
	if order.Status != constants.OrderStatusPaid || order.PaidAt == nil {
		t.Fatalf("retry did not recover order: %+v", order)
	}
	if got := fixture.countSecrets(cardsecretdomain.StatusReserved); got != 1 {
		t.Fatalf("reserved cards after retry = %d, want 1 before fulfillment", got)
	}
	if got := fixture.queue.countAutoFulfills(); got != 1 {
		t.Fatalf("auto fulfillment enqueues = %d, want 1", got)
	}
	fixture.fulfillAuto()
	if got := fixture.countSecrets(cardsecretdomain.StatusUsed); got != 1 {
		t.Fatalf("used cards after fulfillment = %d, want 1", got)
	}
}

func TestHandleCallbackLatePaymentAmountChangedAfterReopenSettlesAndAlerts(t *testing.T) {
	fixture := newLateFixture(t, lateFixtureOptions{
		enabled:                  true,
		itemType:                 constants.FulfillmentTypeManual,
		manualStock:              1,
		stockSet:                 true,
		inflateAmountAfterReopen: true,
	})
	logs := installLateLogObserver(t)

	updated, err := fixture.callback(50)
	if err != nil {
		t.Fatalf("amount-changed settlement must return nil error, got %v", err)
	}
	if updated == nil || updated.Status != constants.PaymentStatusSuccess ||
		updated.ExceptionCode != constants.PaymentExceptionClosedOrderSucceeded {
		t.Fatalf("settled payment = %+v", updated)
	}

	order := fixture.reloadOrder()
	if order.Status != constants.OrderStatusCanceled || order.PaidAt != nil {
		t.Fatalf("amount-changed order must remain canceled: %+v", order)
	}
	if _, locked, sold := fixture.manualStock(); locked != 0 || sold != 0 {
		t.Fatalf("stock must roll back: locked=%d sold=%d", locked, sold)
	}
	if got := fixture.alertTypes(); len(got) != 1 ||
		got[0] != "late_payment_recover_amount_changed" {
		t.Fatalf("alerts = %v, want only amount-changed alert", got)
	}
	if got := fixture.queue.countEmail(constants.OrderEmailStatusPaidStockShortage); got != 0 {
		t.Fatalf("stock shortage emails = %d, want 0", got)
	}
	if got := fixture.queue.countEmail(constants.OrderStatusPaid); got != 0 {
		t.Fatalf("paid emails = %d, want 0", got)
	}
	assertLateLogContains(t, logs, "payment_late_recover_amount_changed", map[string]string{
		"payment_id": fmt.Sprint(fixture.payment.ID),
		"order_id":   fmt.Sprint(fixture.order.ID),
		"order_no":   fixture.order.OrderNo,
	})
}

type lateAmountChangedPaymentStore struct {
	*paymentgormstore.Store
	db     *gorm.DB
	secret string
}

func (s *lateAmountChangedPaymentStore) WithinTransaction(
	fn func(paymentcontract.Transaction) error,
) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		baseTx := paymentgormstore.UseTransaction(tx, s.secret)
		orderStore := &lateAmountChangedOrderStore{
			Store:   baseTx.Orders(),
			db:      tx,
			current: nil,
		}
		return fn(&lateAmountChangedTransaction{
			Transaction: baseTx,
			orders:      orderStore,
		})
	})
}

type lateAmountChangedTransaction struct {
	paymentcontract.Transaction
	orders ordercontract.Store
}

func (tx *lateAmountChangedTransaction) Orders() ordercontract.Store {
	return tx.orders
}

type lateAmountChangedOrderStore struct {
	ordercontract.Store
	db      *gorm.DB
	current *orderdomain.Order
}

func (s *lateAmountChangedOrderStore) GetByIDForUpdateWithChildren(
	id uint,
) (*orderdomain.Order, error) {
	order, err := s.Store.GetByIDForUpdateWithChildren(id)
	if err == nil {
		s.current = order
	}
	return order, err
}

func (s *lateAmountChangedOrderStore) UpdateStatus(
	id uint,
	status string,
	updates map[string]interface{},
) error {
	if err := s.Store.UpdateStatus(id, status, updates); err != nil {
		return err
	}
	if status == constants.OrderStatusPendingPayment &&
		s.current != nil && s.current.ID == id {
		s.current.TotalAmount = money.FromDecimal(decimal.NewFromInt(100))
		if err := s.db.Model(&orderdomain.Order{}).
			Where("id = ?", id).
			Update("total_amount", 100).Error; err != nil {
			return err
		}
	}
	return nil
}

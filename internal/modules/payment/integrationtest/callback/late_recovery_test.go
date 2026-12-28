package paymentcallback_test

import (
	"sync"
	"testing"
	"time"

	notificationcontract "github.com/dujiao-next/internal/modules/notification/contract"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentapp "github.com/dujiao-next/internal/modules/payment/application"
	paymentgormstore "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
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

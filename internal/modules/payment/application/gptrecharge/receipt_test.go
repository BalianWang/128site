package gptrecharge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/gorm"
)

type fakeRechargeEnqueue struct {
	taskID  uint
	attempt int
	delay   time.Duration
}

type fakeRechargeQueue struct {
	mu     sync.Mutex
	submit []fakeRechargeEnqueue
	query  []fakeRechargeEnqueue
}

func (f *fakeRechargeQueue) EnqueueSubmit(taskID uint, attempt int, delay time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submit = append(f.submit, fakeRechargeEnqueue{taskID: taskID, attempt: attempt, delay: delay})
	return nil
}

func (f *fakeRechargeQueue) EnqueueQuery(taskID uint, attempt int, delay time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.query = append(f.query, fakeRechargeEnqueue{taskID: taskID, attempt: attempt, delay: delay})
	return nil
}

func (f *fakeRechargeQueue) EnqueueReconcile() error { return nil }

func (f *fakeRechargeQueue) submitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.submit)
}

type fakeRechargeAlerts struct {
	mu      sync.Mutex
	kinds   []string
	details []string
}

func (f *fakeRechargeAlerts) AlertRecharge(kind string, taskID uint, attemptNo int, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kinds = append(f.kinds, kind)
	f.details = append(f.details, detail)
}

func (f *fakeRechargeAlerts) has(kind string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range f.kinds {
		if k == kind {
			return true
		}
	}
	return false
}

func seedRechargeSession(t *testing.T, db *gorm.DB, orderID uint, state gptdomain.SessionState, expiresAt time.Time) {
	t.Helper()
	now := time.Now().UTC()
	boundOrder := orderID
	session := &gptdomain.Session{
		TenantID:          testRechargeSiteID,
		RefDigest:         "ref-digest-" + fmt.Sprint(orderID),
		BrowserDigest:     testRechargeDigest,
		PayloadCiphertext: "ciphertext-not-plaintext",
		EmailIndex:        "email-index-" + fmt.Sprint(orderID),
		State:             state,
		OrderID:           &boundOrder,
		ExpiresAt:         expiresAt,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := db.Create(session).Error; err != nil {
		t.Fatalf("create recharge session failed: %v", err)
	}
}

func receiptEvidence(tradeNo, gatewayNo, amountRaw, source, proofKind string) paymentcontract.EpayEvidence {
	return paymentcontract.EpayEvidence{
		MerchantID:     testRechargeMerchant,
		GatewayOrderNo: gatewayNo,
		TradeNo:        tradeNo,
		PaymentType:    constants.PaymentChannelTypeAlipay,
		AmountRaw:      amountRaw,
		Currency:       "CNY",
		Source:         source,
		ProofKind:      proofKind,
		Status:         constants.EpayTradeStatusSuccess,
	}
}

func seedRechargeAttempt(t *testing.T, db *gorm.DB, orderID, channelID uint, gatewayNo, status string, mutate func(*paymentdomain.Payment)) uint {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	key := gatewayNo
	p := &paymentdomain.Payment{
		OrderID:           orderID,
		ChannelID:         channelID,
		ProviderType:      constants.PaymentProviderEpay,
		ChannelType:       constants.PaymentChannelTypeAlipay,
		InteractionMode:   constants.PaymentInteractionRedirect,
		Amount:            money.FromDecimal(decimal.NewFromInt(100)),
		Currency:          "CNY",
		Status:            status,
		GatewayOrderNo:    gatewayNo,
		PaymentAttemptKey: &key,
		CreatedAt:         now,
		UpdatedAt:         now,
		ProviderPayload: jsonmap.JSON{
			"merchant_id":  testRechargeMerchant,
			"epay_version": "v1",
			"biz_type":     constants.FulfillmentTypeGPTRecharge,
		},
	}
	if mutate != nil {
		mutate(p)
	}
	if err := db.Create(p).Error; err != nil {
		t.Fatalf("seed recharge attempt failed: %v", err)
	}
	return p.ID
}

func loadTestTask(t *testing.T, db *gorm.DB, childOrderID uint) *gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	if err := db.Where("child_order_id = ? AND deleted_at IS NULL", childOrderID).First(&task).Error; err != nil {
		t.Fatalf("load task failed: %v", err)
	}
	return &task
}

func loadTestTaskByParent(t *testing.T, db *gorm.DB, parentOrderID uint) *gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	if err := db.Where("parent_order_id = ? AND deleted_at IS NULL", parentOrderID).First(&task).Error; err != nil {
		t.Fatalf("load task failed: %v", err)
	}
	return &task
}

func assertReceiptAttributed(t *testing.T, db *gorm.DB, paymentID, orderID uint, tradeNo string) {
	t.Helper()
	receipt := loadTestReceipt(t, db, tradeNo)
	if receipt == nil {
		t.Fatalf("receipt for trade %s not found", tradeNo)
	}
	if receipt.Disposition != gptdomain.ReceiptDispositionAttributed {
		t.Fatalf("receipt disposition=%s, want attributed", receipt.Disposition)
	}
	if receipt.PaymentID == nil || *receipt.PaymentID != paymentID {
		t.Fatalf("receipt payment_id=%v, want %d", receipt.PaymentID, paymentID)
	}
	if receipt.OrderID == nil || *receipt.OrderID != orderID {
		t.Fatalf("receipt order_id=%v, want %d", receipt.OrderID, orderID)
	}
	if receipt.FulfillmentOrderID == nil || *receipt.FulfillmentOrderID != orderID {
		t.Fatalf("receipt fulfillment_order_id=%v, want %d", receipt.FulfillmentOrderID, orderID)
	}
}

func assertReceiptCount(t *testing.T, db *gorm.DB, paymentID uint, want int64) {
	t.Helper()
	var count int64
	if err := db.Model(&gptdomain.Receipt{}).Where("payment_id = ?", paymentID).Count(&count).Error; err != nil {
		t.Fatalf("count receipts failed: %v", err)
	}
	if count != want {
		t.Fatalf("receipts=%d, want %d", count, want)
	}
}

func assertReceiptDisposition(t *testing.T, db *gorm.DB, tradeNo, want string) {
	t.Helper()
	receipt := loadTestReceipt(t, db, tradeNo)
	if receipt == nil {
		t.Fatalf("receipt for trade %s not found", tradeNo)
	}
	if receipt.Disposition != want {
		t.Fatalf("receipt disposition=%s, want %s", receipt.Disposition, want)
	}
}

func loadTestReceipt(t *testing.T, db *gorm.DB, tradeNo string) *gptdomain.Receipt {
	t.Helper()
	var receipt gptdomain.Receipt
	if err := db.Where("channel_trade_no = ? AND deleted_at IS NULL", tradeNo).First(&receipt).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		t.Fatalf("load receipt failed: %v", err)
	}
	return &receipt
}

func assertPaymentStatus(t *testing.T, db *gorm.DB, paymentID uint, want string) {
	t.Helper()
	var payment paymentdomain.Payment
	if err := db.First(&payment, paymentID).Error; err != nil {
		t.Fatalf("load payment failed: %v", err)
	}
	if payment.Status != want {
		t.Fatalf("payment status=%s, want %s", payment.Status, want)
	}
}

func loadPayment(t *testing.T, db *gorm.DB, paymentID uint) *paymentdomain.Payment {
	t.Helper()
	var payment paymentdomain.Payment
	if err := db.First(&payment, paymentID).Error; err != nil {
		t.Fatalf("load payment failed: %v", err)
	}
	return &payment
}

func assertPaymentException(t *testing.T, db *gorm.DB, paymentID uint, want string) {
	t.Helper()
	var payment paymentdomain.Payment
	if err := db.First(&payment, paymentID).Error; err != nil {
		t.Fatalf("load payment failed: %v", err)
	}
	if payment.ExceptionCode != want {
		t.Fatalf("payment exception=%s, want %s", payment.ExceptionCode, want)
	}
}

func assertOrderPaid(t *testing.T, db *gorm.DB, orderID uint) {
	t.Helper()
	var order orderdomain.Order
	if err := db.First(&order, orderID).Error; err != nil {
		t.Fatalf("load order failed: %v", err)
	}
	if order.Status != constants.OrderStatusPaid || order.PaidAt == nil {
		t.Fatalf("order status=%s paid_at=%v, want paid", order.Status, order.PaidAt)
	}
}

func assertOrderUnpaid(t *testing.T, db *gorm.DB, orderID uint) {
	t.Helper()
	var order orderdomain.Order
	if err := db.First(&order, orderID).Error; err != nil {
		t.Fatalf("load order failed: %v", err)
	}
	if order.PaidAt != nil || order.Status == constants.OrderStatusPaid {
		t.Fatalf("order must stay unpaid: status=%s paid_at=%v", order.Status, order.PaidAt)
	}
}

func assertOrderCanceled(t *testing.T, db *gorm.DB, orderID uint) {
	t.Helper()
	var order orderdomain.Order
	if err := db.First(&order, orderID).Error; err != nil {
		t.Fatalf("load order failed: %v", err)
	}
	if order.Status != constants.OrderStatusCanceled {
		t.Fatalf("order status=%s, want canceled", order.Status)
	}
}

func assertTaskClosed(t *testing.T, db *gorm.DB, parentOrderID uint) {
	t.Helper()
	var child orderdomain.Order
	if err := db.Where("parent_id = ?", parentOrderID).First(&child).Error; err != nil {
		t.Fatalf("load child failed: %v", err)
	}
	task := loadTestTask(t, db, child.ID)
	if task.Status != gptdomain.StatusClosed {
		t.Fatalf("task status=%s, want closed", task.Status)
	}
}

func closeRechargeOrderForTest(t *testing.T, db *gorm.DB, orderID uint) {
	t.Helper()
	now := time.Now()
	if err := db.Model(&orderdomain.Order{}).Where("id = ?", orderID).Updates(map[string]any{
		"status":      constants.OrderStatusCanceled,
		"canceled_at": now,
	}).Error; err != nil {
		t.Fatalf("close parent order failed: %v", err)
	}
	var child orderdomain.Order
	if err := db.Where("parent_id = ?", orderID).First(&child).Error; err != nil {
		t.Fatalf("load child failed: %v", err)
	}
	if err := db.Model(&orderdomain.Order{}).Where("id = ?", child.ID).Updates(map[string]any{
		"status":      constants.OrderStatusCanceled,
		"canceled_at": now,
	}).Error; err != nil {
		t.Fatalf("close child order failed: %v", err)
	}
	task := loadTestTask(t, db, child.ID)
	if _, err := testRechargeStore(db).Claim(task.ID, task.Version, gptdomain.StatusPendingPayment, gptdomain.StatusClosed, now); err != nil {
		t.Fatalf("claim task closed failed: %v", err)
	}
	if err := testRechargeStore(db).ClearPendingSlot(task.ID, now); err != nil {
		t.Fatalf("clear slot failed: %v", err)
	}
}

// testRechargeStore 返回绑定测试数据库的充值仓储，供关单/任务断言复用。
func testRechargeStore(db *gorm.DB) gptRechargeStore {
	return gptRechargeStore{db: db}
}

type gptRechargeStore struct {
	db *gorm.DB
}

func (s gptRechargeStore) Claim(id uint, version uint64, from, to gptdomain.Status, now time.Time) (bool, error) {
	if !gptdomain.CanTransition(from, to) {
		return false, nil
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND status = ? AND deleted_at IS NULL", id, version, string(from)).
		Updates(map[string]any{"status": string(to), "version": version + 1, "updated_at": now})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

func (s gptRechargeStore) ClearPendingSlot(id uint, now time.Time) error {
	return s.db.Model(&gptdomain.Task{}).Where("id = ? AND deleted_at IS NULL", id).
		Updates(map[string]any{"pending_slot": nil, "updated_at": now}).Error
}

func TestEpayRechargeReceipt(t *testing.T) {
	t.Run("callback_then_query_one_attributed_receipt", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R1", constants.PaymentStatusInitiated, nil)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		callback := receiptEvidence("T1", "RGP-R1", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), callback); err != nil {
			t.Fatalf("callback receipt failed: %v", err)
		}

		assertReceiptAttributed(t, db, attemptID, orderID, "T1")
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusSuccess)
		assertOrderPaid(t, db, orderID)
		first := loadTestReceipt(t, db, "T1")
		if first.ProofKind != paymentcontract.EpayProofCallbackMD5Signed {
			t.Fatalf("receipt proof_kind=%s, want %s", first.ProofKind, paymentcontract.EpayProofCallbackMD5Signed)
		}

		query := receiptEvidence("T1", "RGP-R1", "100.00",
			paymentcontract.EpayEvidenceSourceQuery, paymentcontract.EpayProofQueryKeyAuthenticated)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), query); err != nil {
			t.Fatalf("query replay failed: %v", err)
		}
		assertReceiptCount(t, db, attemptID, 1)
		replayed := loadTestReceipt(t, db, "T1")
		if replayed.ProofKind != paymentcontract.EpayProofCallbackMD5Signed {
			t.Fatalf("replay must not overwrite original proof_kind=%s", replayed.ProofKind)
		}
	})

	t.Run("legacy_local_provider_ref_is_rebound", func(t *testing.T) {
		// 历史跳转建单没有渠道 trade_no，曾把本站网关单号兜底写进 ProviderRef。首次可信
		// 证据到达时必须能认款，并把 ProviderRef 逐笔纠正成真实渠道流水，而不是判成
		// "原交易号被改"（缺陷 N01）。这条分支只在该笔归属事务内生效，不做批量清空。
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-LEGACY", constants.PaymentStatusPending, func(row *paymentdomain.Payment) {
			row.ProviderRef = "RGP-LEGACY"
		})
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		if _, err := svc.ApplyRechargeReceipt(context.Background(), receiptEvidence("TP-REAL", "RGP-LEGACY", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)); err != nil {
			t.Fatalf("legacy local ref must not block attribution: %v", err)
		}
		assertReceiptAttributed(t, db, attemptID, orderID, "TP-REAL")
		if ref := loadPayment(t, db, attemptID).ProviderRef; ref != "TP-REAL" {
			t.Fatalf("provider_ref=%q, want rebound to real channel trade no", ref)
		}
	})

	t.Run("bound_channel_ref_still_strict", func(t *testing.T) {
		// 已经绑定过真实渠道流水的支付（还没有 attributed 收款行时也一样），换成另一条
		// 流水必须继续拒绝：boundChannelRef 的回退只针对"本站单号兜底值"，不能变成放行开关。
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-BOUND", constants.PaymentStatusInitiated, func(row *paymentdomain.Payment) {
			row.ProviderRef = "TP-FIRST"
		})
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		_, _ = svc.ApplyRechargeReceipt(context.Background(), receiptEvidence("TP-OTHER", "RGP-BOUND", "100.00",
			paymentcontract.EpayEvidenceSourceQuery, paymentcontract.EpayProofQueryKeyAuthenticated))
		if got := countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed); got != 0 {
			t.Fatalf("attributed receipts=%d, want 0: bound channel ref became a bypass", got)
		}
		if ref := loadPayment(t, db, attemptID).ProviderRef; ref != "TP-FIRST" {
			t.Fatalf("provider_ref=%q, want TP-FIRST preserved", ref)
		}
	})

	t.Run("orphan_child_canceled_parent_pending", func(t *testing.T) {
		// 存量不一致：子单已取消、父单与任务仍待付。缺收款行不能当成补归属的理由。
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-CHILD-OFF", constants.PaymentStatusSuccess, nil)
		if err := db.Model(&orderdomain.Order{}).Where("parent_id = ?", orderID).Update("status", constants.OrderStatusCanceled).Error; err != nil {
			t.Fatal(err)
		}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), receiptEvidence("TP-CHILD-OFF", "RGP-CHILD-OFF", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)); err != nil {
			t.Fatalf("inconsistent legacy state must be recorded, not error: %v", err)
		}
		if got := countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed); got != 0 {
			t.Fatalf("attributed receipts=%d, want 0 for canceled child", got)
		}
		if task := loadTestTaskByParent(t, db, orderID); task.Status != gptdomain.StatusPendingPayment {
			t.Fatalf("task status=%q, want untouched pending_payment", task.Status)
		}
		var parent orderdomain.Order
		if err := db.First(&parent, orderID).Error; err != nil {
			t.Fatal(err)
		}
		if parent.Status != constants.OrderStatusPendingPayment {
			t.Fatalf("parent status=%q, want untouched pending_payment", parent.Status)
		}
		// 子单取消属"存量不一致"，落冻结待核而不是闭单已付。
		assertPaymentException(t, db, attemptID, constants.PaymentExceptionRechargeFrozen)
	})

	t.Run("orphan_parent_paid_is_not_replayed", func(t *testing.T) {
		// 父子单已付、任务已推进，但收款行缺失：只留待核，不得二次推进/二次履约。
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		paidAttempt := seedRechargeAttempt(t, db, orderID, channelID, "RGP-PAID", constants.PaymentStatusSuccess, nil)
		paidAt := time.Now().Add(-time.Minute).UTC()
		if err := db.Model(&orderdomain.Order{}).Where("id = ?", orderID).
			Updates(map[string]any{"status": constants.OrderStatusPaid, "paid_at": paidAt}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&gptdomain.Task{}).Where("parent_order_id = ?", orderID).
			Update("status", gptdomain.StatusAwaitingAuth).Error; err != nil {
			t.Fatal(err)
		}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), receiptEvidence("TP-PAID", "RGP-PAID", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)); err != nil {
			t.Fatalf("paid parent must be recorded, not error: %v", err)
		}
		if got := countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed); got != 0 {
			t.Fatalf("attributed receipts=%d, want 0 for already paid parent", got)
		}
		if task := loadTestTaskByParent(t, db, orderID); task.Status != gptdomain.StatusAwaitingAuth {
			t.Fatalf("task status=%q, want awaiting_auth preserved", task.Status)
		}
		assertPaymentException(t, db, paidAttempt, constants.PaymentExceptionRechargeDuplicate)
	})

	t.Run("orphan_after_other_trade_attributed", func(t *testing.T) {
		// 另一条流水已完成归属并推进任务，本笔第二笔成功尝试只能留待核。
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		seedRechargeAttempt(t, db, orderID, channelID, "RGP-A1", constants.PaymentStatusPending, nil)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), receiptEvidence("TP-A1", "RGP-A1", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)); err != nil {
			t.Fatalf("first trade failed: %v", err)
		}
		second := seedRechargeAttempt(t, db, orderID, channelID, "RGP-A2", constants.PaymentStatusSuccess, nil)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), receiptEvidence("TP-A2", "RGP-A2", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)); err != nil {
			t.Fatalf("second trade must be recorded: %v", err)
		}
		if got := countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed); got != 1 {
			t.Fatalf("attributed receipts=%d, want exactly the first trade", got)
		}
		assertPaymentException(t, db, second, constants.PaymentExceptionRechargeDuplicate)
	})

	t.Run("second_trade_no_independent_exception", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R2", constants.PaymentStatusInitiated, nil)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		first := receiptEvidence("T1", "RGP-R2", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), first); err != nil {
			t.Fatalf("first receipt failed: %v", err)
		}
		assertReceiptAttributed(t, db, attemptID, orderID, "T1")
		firstPayment := loadPayment(t, db, attemptID)
		if firstPayment.ProviderRef != "T1" || firstPayment.PaidAt == nil {
			t.Fatalf("first payment ref=%q paid_at=%v, want T1 with paid_at", firstPayment.ProviderRef, firstPayment.PaidAt)
		}
		firstPaidAt := *firstPayment.PaidAt

		second := receiptEvidence("T2", "RGP-R2", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), second); err != nil {
			t.Fatalf("second trade receipt should be recorded as exception: %v", err)
		}
		assertReceiptCount(t, db, attemptID, 2)
		assertReceiptDisposition(t, db, "T2", gptdomain.ReceiptDispositionException)
		assertReceiptAttributed(t, db, attemptID, orderID, "T1")
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusSuccess)
		assertPaymentException(t, db, attemptID, constants.PaymentExceptionRechargeDuplicate)
		// T2 不得覆盖首笔流水事实：provider_ref 与 paid_at 保持 T1 原值。
		secondPayment := loadPayment(t, db, attemptID)
		if secondPayment.ProviderRef != "T1" {
			t.Fatalf("provider_ref=%q, want preserved T1", secondPayment.ProviderRef)
		}
		if secondPayment.PaidAt == nil || !secondPayment.PaidAt.Equal(firstPaidAt) {
			t.Fatalf("paid_at=%v, want preserved %v", secondPayment.PaidAt, firstPaidAt)
		}
	})

	t.Run("ambiguous_gateway_no_rejected", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		first := seedRechargeAttempt(t, db, orderID, channelID, "RGP-AMB", constants.PaymentStatusInitiated, nil)
		now := time.Now().UTC().Truncate(time.Second)
		second := &paymentdomain.Payment{
			OrderID:         orderID,
			ChannelID:       channelID,
			ProviderType:    constants.PaymentProviderEpay,
			ChannelType:     constants.PaymentChannelTypeAlipay,
			InteractionMode: constants.PaymentInteractionRedirect,
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			Status:          constants.PaymentStatusInitiated,
			GatewayOrderNo:  "RGP-AMB",
			CreatedAt:       now,
			UpdatedAt:       now,
			ProviderPayload: jsonmap.JSON{"biz_type": constants.FulfillmentTypeGPTRecharge},
		}
		if err := db.Create(second).Error; err != nil {
			t.Fatalf("seed second ambiguous payment failed: %v", err)
		}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		ev := receiptEvidence("T1", "RGP-AMB", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		_, err := svc.ApplyRechargeReceipt(context.Background(), ev)
		if !errors.Is(err, ErrRechargeAttemptAmbiguous) {
			t.Fatalf("err=%v, want ErrRechargeAttemptAmbiguous", err)
		}
		assertReceiptCount(t, db, first, 0)
		assertPaymentStatus(t, db, first, constants.PaymentStatusInitiated)
	})

	t.Run("trade_no_attributed_elsewhere_frozen", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderA := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1, OrderNo: "DJRGP-A"})
		orderB := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1, OrderNo: "DJRGP-B", Digest: "digest-b"})
		attemptA := seedRechargeAttempt(t, db, orderA, channelID, "RGP-A", constants.PaymentStatusInitiated, nil)
		attemptB := seedRechargeAttempt(t, db, orderB, channelID, "RGP-B", constants.PaymentStatusInitiated, nil)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		if _, err := svc.ApplyRechargeReceipt(context.Background(), receiptEvidence("T1", "RGP-A", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)); err != nil {
			t.Fatalf("order A receipt failed: %v", err)
		}
		assertReceiptAttributed(t, db, attemptA, orderA, "T1")

		ev := receiptEvidence("T1", "RGP-B", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), ev); err != nil {
			t.Fatalf("frozen conflict should still persist exception: %v", err)
		}
		assertPaymentStatus(t, db, attemptB, constants.PaymentStatusInitiated)
		assertOrderUnpaid(t, db, orderB)
		assertReceiptCount(t, db, attemptB, 0)
		assertPaymentException(t, db, attemptB, constants.PaymentExceptionRechargeFrozen)
		// 原归属实收记录不被第二笔改动。
		assertReceiptAttributed(t, db, attemptA, orderA, "T1")
	})

	t.Run("stale_pending_does_not_override_success", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R5", constants.PaymentStatusSuccess, nil)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		first := receiptEvidence("T1", "RGP-R5", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), first); err != nil {
			t.Fatalf("seed receipt failed: %v", err)
		}
		second := receiptEvidence("T1", "RGP-R5", "99.99",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), second); err != nil {
			t.Fatalf("conflict receipt should be recorded: %v", err)
		}
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusSuccess)
		assertReceiptCount(t, db, attemptID, 1)
	})

	t.Run("closed_order_not_reopened", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R6", constants.PaymentStatusExpired, nil)
		closeRechargeOrderForTest(t, db, orderID)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		ev := receiptEvidence("T1", "RGP-R6", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), ev); err != nil {
			t.Fatalf("late closed-order receipt should be recorded: %v", err)
		}
		assertOrderCanceled(t, db, orderID)
		assertTaskClosed(t, db, orderID)
		assertPaymentException(t, db, attemptID, constants.PaymentExceptionClosedOrderSucceeded)
		assertReceiptDisposition(t, db, "T1", gptdomain.ReceiptDispositionException)
	})

	t.Run("amount_mismatch_underpaid_superseded_not_fulfilled", func(t *testing.T) {
		cases := []struct {
			name          string
			amountRaw     string
			mutate        func(*paymentdomain.Payment)
			exceptionCode string
		}{
			{name: "off_by_cent", amountRaw: "100.01", exceptionCode: constants.PaymentExceptionRechargeAmountMismatch},
			{name: "underpaid", amountRaw: "99.00", exceptionCode: constants.PaymentExceptionUnderpaidSucceeded},
			{
				name:      "superseded",
				amountRaw: "100.00",
				mutate: func(p *paymentdomain.Payment) {
					now := time.Now()
					p.SupersededAt = &now
				},
				exceptionCode: constants.PaymentExceptionSupersededSucceeded,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db := setupRechargePaymentDB(t)
				channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
				orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
				gatewayNo := "RGP-R7-" + tc.name
				attemptID := seedRechargeAttempt(t, db, orderID, channelID, gatewayNo, constants.PaymentStatusInitiated, tc.mutate)
				svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

				ev := receiptEvidence("T1", gatewayNo, tc.amountRaw,
					paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
				if _, err := svc.ApplyRechargeReceipt(context.Background(), ev); err != nil {
					t.Fatalf("exception receipt should persist: %v", err)
				}
				assertOrderUnpaid(t, db, orderID)
				assertPaymentException(t, db, attemptID, tc.exceptionCode)
				assertReceiptDisposition(t, db, "T1", gptdomain.ReceiptDispositionException)
			})
		}
	})

	t.Run("unknown_attempt_rejected_no_success_ack", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		_ = seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		ev := receiptEvidence("T1", "RGP-MISSING", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), ev); !errors.Is(err, ErrRechargeAttemptNotFound) {
			t.Fatalf("err=%v, want ErrRechargeAttemptNotFound", err)
		}
	})

	t.Run("wrong_purpose_attempt_rejected", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: "", Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		now := time.Now().UTC().Truncate(time.Second)
		key := "RGP-WRONG"
		p := &paymentdomain.Payment{
			OrderID:           orderID,
			ChannelID:         channelID,
			ProviderType:      constants.PaymentProviderEpay,
			ChannelType:       constants.PaymentChannelTypeAlipay,
			Amount:            money.FromDecimal(decimal.NewFromInt(100)),
			Currency:          "CNY",
			Status:            constants.PaymentStatusInitiated,
			GatewayOrderNo:    key,
			PaymentAttemptKey: &key,
			CreatedAt:         now,
			UpdatedAt:         now,
			ProviderPayload:   jsonmap.JSON{"biz_type": ""},
		}
		if err := db.Create(p).Error; err != nil {
			t.Fatalf("seed wrong-purpose payment failed: %v", err)
		}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		ev := receiptEvidence("T1", "RGP-WRONG", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), ev); !errors.Is(err, ErrRechargeInvalid) {
			t.Fatalf("err=%v, want ErrRechargeInvalid", err)
		}
	})

	t.Run("recheck_queries_gateway_no_and_attributes", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R8", constants.PaymentStatusInitiated, nil)
		verifier := &fakeVerifier{evidence: paymentcontract.EpayEvidence{
			MerchantID:     testRechargeMerchant,
			GatewayOrderNo: "RGP-R8",
			TradeNo:        "T1",
			PaymentType:    constants.PaymentChannelTypeAlipay,
			AmountRaw:      "100.00",
			Currency:       "CNY",
			Source:         paymentcontract.EpayEvidenceSourceQuery,
			ProofKind:      paymentcontract.EpayProofQueryKeyAuthenticated,
			Status:         constants.EpayTradeStatusSuccess,
		}}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)

		if err := svc.RecheckRechargePayment(context.Background(), attemptID); err != nil {
			t.Fatalf("recheck failed: %v", err)
		}
		assertReceiptAttributed(t, db, attemptID, orderID, "T1")
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusSuccess)
		if len(verifier.queried) != 1 || verifier.queried[0] != "RGP-R8" {
			t.Fatalf("verifier queried=%v, want gateway no RGP-R8", verifier.queried)
		}
	})

	t.Run("recheck_treats_explicit_unpaid_as_not_paid", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-UNPAID", constants.PaymentStatusInitiated, nil)
		verifier := &fakeVerifier{err: fmt.Errorf("%w: gateway order RGP-UNPAID", paymentcontract.ErrRechargeOrderUnpaid)}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)

		if err := svc.RecheckRechargePayment(context.Background(), attemptID); err != nil {
			t.Fatalf("explicit unpaid must not be a recheck error: %v", err)
		}
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusInitiated)
	})

	t.Run("db_failure_rolls_back_entire_transaction", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R9", constants.PaymentStatusInitiated, nil)
		// 实收行写入中途失败：触发器在 INSERT 落库前报错，模拟持久层故障。
		if err := db.Exec("CREATE TRIGGER fail_receipt_insert BEFORE INSERT ON gpt_recharge_receipts BEGIN SELECT RAISE(ABORT, 'injected receipt write failure'); END;").Error; err != nil {
			t.Fatalf("create trigger failed: %v", err)
		}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		ev := receiptEvidence("T1", "RGP-R9", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), ev); err == nil {
			t.Fatal("expected persisted receipt write failure, got nil")
		}

		// 事务整体回滚：支付、订单、任务状态与占位均未推进，实收行未落库。
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusInitiated)
		rolledBackPayment := loadPayment(t, db, attemptID)
		if rolledBackPayment.ProviderRef != "" || rolledBackPayment.PaidAt != nil || rolledBackPayment.ExceptionCode != "" {
			t.Fatalf("payment facts leaked after rollback: ref=%q paid_at=%v exception=%q",
				rolledBackPayment.ProviderRef, rolledBackPayment.PaidAt, rolledBackPayment.ExceptionCode)
		}
		assertOrderUnpaid(t, db, orderID)
		var child orderdomain.Order
		if err := db.Where("parent_id = ?", orderID).First(&child).Error; err != nil {
			t.Fatalf("load child order failed: %v", err)
		}
		task := loadTestTask(t, db, child.ID)
		if task.Status != gptdomain.StatusPendingPayment || task.PendingSlot == nil {
			t.Fatalf("task status=%s slot=%v, want pending_payment with slot", task.Status, task.PendingSlot)
		}
		assertReceiptCount(t, db, attemptID, 0)
	})

	t.Run("missing_ip_evidence_records_audit_reason", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R10", constants.PaymentStatusInitiated, nil)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		// 证据未携带付款人 IP：不阻断履约，实收行只记录缺 IP 审计原因，不写 IP 明文。
		ev := receiptEvidence("T1", "RGP-R10", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), ev); err != nil {
			t.Fatalf("receipt failed: %v", err)
		}
		assertReceiptAttributed(t, db, attemptID, orderID, "T1")
		receipt := loadTestReceipt(t, db, "T1")
		if receipt.AuditReason != paymentcontract.EpayAuditIPEvidenceAbsent {
			t.Fatalf("audit_reason=%q, want %q", receipt.AuditReason, paymentcontract.EpayAuditIPEvidenceAbsent)
		}
		if receipt.EvidenceSource == "" || receipt.ProofKind == "" {
			t.Fatal("receipt evidence source/proof kind must persist")
		}
	})

	// 渠道停用只拦"新单"：已发生的支付尝试仍要能按原渠道身份核对入账（缺陷 14）。
	t.Run("recheck_verifies_inactive_channel_inflight", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: false})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R11", constants.PaymentStatusInitiated, nil)
		verifier := &fakeVerifier{evidence: paymentcontract.EpayEvidence{
			MerchantID:     testRechargeMerchant,
			GatewayOrderNo: "RGP-R11",
			TradeNo:        "T-R11",
			PaymentType:    constants.PaymentChannelTypeAlipay,
			AmountRaw:      "100.00",
			Currency:       "CNY",
			Source:         paymentcontract.EpayEvidenceSourceQuery,
			ProofKind:      paymentcontract.EpayProofQueryKeyAuthenticated,
			Status:         constants.EpayTradeStatusSuccess,
		}}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)

		if err := svc.RecheckRechargePayment(context.Background(), attemptID); err != nil {
			t.Fatalf("recheck failed: %v", err)
		}
		if len(verifier.queried) != 1 || verifier.queried[0] != "RGP-R11" {
			t.Fatalf("verifier queried=%v, want RGP-R11", verifier.queried)
		}
		assertReceiptAttributed(t, db, attemptID, orderID, "T-R11")
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusSuccess)
	})

	// 渠道类型不符仍 fail-closed：停用不等于放宽渠道身份校验。
	t.Run("recheck_rejects_mismatched_channel", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeUsdt, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R12", constants.PaymentStatusInitiated, nil)
		verifier := &fakeVerifier{}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)

		if err := svc.RecheckRechargePayment(context.Background(), attemptID); !errors.Is(err, ErrRechargeChannelMismatch) {
			t.Fatalf("err=%v, want ErrRechargeChannelMismatch", err)
		}
		if len(verifier.queried) != 0 {
			t.Fatalf("verifier outbound=%v, must not query mismatched channel", verifier.queried)
		}
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusInitiated)
	})

	// 总开关关闭后，已发出链接的在途实收仍必须能核对入账（缺陷 14）。
	t.Run("sale_off_still_attributes_inflight_receipt", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R13", constants.PaymentStatusInitiated, nil)

		cfg := defaultConfig(channelID)
		cfg.Enabled = false
		verifier := &fakeVerifier{evidence: paymentcontract.EpayEvidence{
			MerchantID:     testRechargeMerchant,
			GatewayOrderNo: "RGP-R13",
			TradeNo:        "T-R13",
			PaymentType:    constants.PaymentChannelTypeAlipay,
			AmountRaw:      "100.00",
			Currency:       "CNY",
			Source:         paymentcontract.EpayEvidenceSourceQuery,
			ProofKind:      paymentcontract.EpayProofQueryKeyAuthenticated,
			Status:         constants.EpayTradeStatusSuccess,
		}}
		svc := newTestService(db, cfg, &fakeCreator{}, verifier)

		// 新收款仍被拒绝。
		if _, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest)); !errors.Is(err, ErrRechargeDisabled) {
			t.Fatalf("start err=%v, want ErrRechargeDisabled", err)
		}
		// 存量核对与回调入账照常。
		if err := svc.RecheckRechargePayment(context.Background(), attemptID); err != nil {
			t.Fatalf("recheck under sale-off failed: %v", err)
		}
		assertReceiptAttributed(t, db, attemptID, orderID, "T-R13")
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusSuccess)
	})

	t.Run("duplicate_receipt_rejected_by_unique_index", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		store := gptgormstore.New(db)
		base := &gptdomain.Receipt{
			Provider:        constants.PaymentProviderEpay,
			MerchantAccount: testRechargeMerchant,
			ChannelTradeNo:  "T-DUP",
			GatewayOrderNo:  "RGP-DUP",
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			Disposition:     gptdomain.ReceiptDispositionAttributed,
			EvidenceSource:  paymentcontract.EpayEvidenceSourceCallback,
			ProofKind:       paymentcontract.EpayProofCallbackMD5Signed,
			AuditReason:     paymentcontract.EpayAuditIPEvidenceAbsent,
		}
		if err := store.CreateReceipt(base); err != nil {
			t.Fatalf("first receipt insert failed: %v", err)
		}
		// 同一渠道交易号二次落库：唯一索引拒绝。
		dupTrade := *base
		dupTrade.ID = 0
		if err := store.CreateReceipt(&dupTrade); err == nil {
			t.Fatal("duplicate trade_no must be rejected by unique index")
		}
		// 同一归属父单二次归属：fulfillment_order_id 唯一索引拒绝。
		fulfillmentOrderID := uint(42)
		first := *base
		first.ID = 0
		first.ChannelTradeNo = "T-FUL-1"
		first.FulfillmentOrderID = &fulfillmentOrderID
		if err := store.CreateReceipt(&first); err != nil {
			t.Fatalf("first fulfillment receipt failed: %v", err)
		}
		second := *base
		second.ID = 0
		second.ChannelTradeNo = "T-FUL-2"
		second.FulfillmentOrderID = &fulfillmentOrderID
		if err := store.CreateReceipt(&second); err == nil {
			t.Fatal("duplicate fulfillment_order_id must be rejected by unique index")
		}
	})
}

func countTestReceipts(t *testing.T, db *gorm.DB, disposition string) int64 {
	t.Helper()
	var count int64
	q := db.Model(&gptdomain.Receipt{})
	if disposition != "" {
		q = q.Where("disposition = ?", disposition)
	}
	if err := q.Count(&count).Error; err != nil {
		t.Fatalf("count receipts failed: %v", err)
	}
	return count
}

func loadTestReceiptByReason(t *testing.T, db *gorm.DB, reason string) *gptdomain.Receipt {
	t.Helper()
	var receipt gptdomain.Receipt
	if err := db.Where("audit_reason = ? AND deleted_at IS NULL", reason).First(&receipt).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		t.Fatalf("load pending evidence receipt failed: %v", err)
	}
	return &receipt
}

// 验签通过但缺交易号的可信通知：先落待核证据行（脱敏、指纹去重），不产生 attributed
// 收款行；重复通知不重复落行。
func TestEpayRechargePendingEvidenceMissingTradeNo(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	seedRechargeAttempt(t, db, orderID, channelID, "RGP-M1", constants.PaymentStatusInitiated, nil)
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

	evidence := receiptEvidence("", "RGP-M1", "100.00",
		paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
	if _, err := svc.ApplyRechargeReceipt(context.Background(), evidence); !errors.Is(err, ErrRechargeReceiptInvalid) {
		t.Fatalf("err=%v, want ErrRechargeReceiptInvalid", err)
	}

	pending := loadTestReceiptByReason(t, db, "missing_trade_no")
	if pending == nil {
		t.Fatal("missing trade_no callback must persist a pending evidence row")
	}
	if pending.Disposition != gptdomain.ReceiptDispositionPendingEvidence {
		t.Fatalf("disposition=%q, want pending_evidence", pending.Disposition)
	}
	if pending.PaymentID != nil || pending.OrderID != nil {
		t.Fatalf("pending evidence must not bind payment/order: payment=%v order=%v", pending.PaymentID, pending.OrderID)
	}
	if !strings.HasPrefix(pending.ChannelTradeNo, "FP:") {
		t.Fatalf("channel_trade_no=%q, want FP: fingerprint", pending.ChannelTradeNo)
	}
	if !pending.Amount.Decimal.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("amount=%s, want 100.00", pending.Amount.Decimal)
	}
	if countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed) != 0 {
		t.Fatal("pending evidence must not produce attributed receipt")
	}

	// 指纹去重：重复通知只落一条待核行。
	if _, err := svc.ApplyRechargeReceipt(context.Background(), evidence); !errors.Is(err, ErrRechargeReceiptInvalid) {
		t.Fatalf("replay err=%v, want ErrRechargeReceiptInvalid", err)
	}
	if countTestReceipts(t, db, gptdomain.ReceiptDispositionPendingEvidence) != 1 {
		t.Fatal("duplicate pending evidence must not create a second row")
	}
}

// 验签通过但无法归单（网关单号无本地尝试）：先落待核证据行再拒绝，不产生实收归属。
func TestEpayRechargePendingEvidenceUnmatched(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

	evidence := receiptEvidence("T-X", "RGP-M1-UNKNOWN", "100.00",
		paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
	if _, err := svc.ApplyRechargeReceipt(context.Background(), evidence); !errors.Is(err, ErrRechargeAttemptNotFound) {
		t.Fatalf("err=%v, want ErrRechargeAttemptNotFound", err)
	}

	pending := loadTestReceiptByReason(t, db, "unmatched")
	if pending == nil {
		t.Fatal("unmatched callback must persist a pending evidence row")
	}
	if pending.Disposition != gptdomain.ReceiptDispositionPendingEvidence {
		t.Fatalf("disposition=%q, want pending_evidence", pending.Disposition)
	}
	if countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed) != 0 {
		t.Fatal("unmatched evidence must not produce attributed receipt")
	}
}

// 孤儿回收：支付已 Success 但无 attributed 收款行的记录，走同一归属事务落一条实收行
// 并推进任务；重复扫描不重复归属；已正常归属的不被误处理。
func TestEpayRechargeOrphanReceiptRecovery(t *testing.T) {
	// 关闭总开关后仍要能补扫孤儿收款行（缺陷 14：停售不得截断存量核对）。
	t.Run("sale_off_still_recovers", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: false})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		orphanID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-ORPHAN-OFF", constants.PaymentStatusSuccess, nil)
		verifier := &fakeVerifier{evidence: receiptEvidence("T-ORPHAN-OFF", "RGP-ORPHAN-OFF", "100.00",
			paymentcontract.EpayEvidenceSourceQuery, paymentcontract.EpayProofQueryKeyAuthenticated)}

		cfg := defaultConfig(channelID)
		cfg.Enabled = false
		svc := newTestService(db, cfg, &fakeCreator{}, verifier)

		if err := svc.RecoverOrphanReceipts(context.Background()); err != nil {
			t.Fatalf("orphan recovery under sale-off failed: %v", err)
		}
		assertReceiptAttributed(t, db, orphanID, orderID, "T-ORPHAN-OFF")
	})

	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	orphanID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-ORPHAN", constants.PaymentStatusSuccess, nil)
	verifier := &fakeVerifier{evidence: receiptEvidence("T-ORPHAN", "RGP-ORPHAN", "100.00",
		paymentcontract.EpayEvidenceSourceQuery, paymentcontract.EpayProofQueryKeyAuthenticated)}
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)

	if err := svc.RecoverOrphanReceipts(context.Background()); err != nil {
		t.Fatalf("orphan recovery failed: %v", err)
	}
	assertReceiptAttributed(t, db, orphanID, orderID, "T-ORPHAN")
	if countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed) != 1 {
		t.Fatal("orphan recovery must write exactly one attributed receipt")
	}
	task := loadTestTaskByParent(t, db, orderID)
	if task.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("task status=%q, want awaiting_auth", task.Status)
	}

	// 幂等可重入：第二轮扫描该孤儿已有归属行，不再查询、不再落行。
	queriedFirst := len(verifier.queried)
	if err := svc.RecoverOrphanReceipts(context.Background()); err != nil {
		t.Fatalf("second orphan recovery failed: %v", err)
	}
	if countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed) != 1 {
		t.Fatal("second scan must not duplicate attributed receipt")
	}
	if len(verifier.queried) != queriedFirst {
		t.Fatal("already attributed payment must not be re-queried")
	}
}

// 已正常归属的支付不被孤儿扫描误处理：既有归属行保持不变。
func TestEpayRechargeOrphanRecoverySkipsAttributed(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-OK", constants.PaymentStatusInitiated, nil)
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

	callback := receiptEvidence("T-OK", "RGP-OK", "100.00",
		paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
	if _, err := svc.ApplyRechargeReceipt(context.Background(), callback); err != nil {
		t.Fatalf("attribution failed: %v", err)
	}
	before := countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed)

	if err := svc.RecoverOrphanReceipts(context.Background()); err != nil {
		t.Fatalf("orphan recovery failed: %v", err)
	}
	if countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed) != before {
		t.Fatal("attributed payment must not be touched by orphan scan")
	}
	_ = attemptID
}

// V2 RSA 渠道：回调与查单证据等级同样可归属实收；实收层只做类型与事实校验，
// RSA 验签语义由适配器决定。
func TestEpayRechargeV2RSAAttribution(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-V2", constants.PaymentStatusInitiated, nil)
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

	callback := receiptEvidence("T-V2", "RGP-V2", "100.00",
		paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackRSASigned)
	if _, err := svc.ApplyRechargeReceipt(context.Background(), callback); err != nil {
		t.Fatalf("v2 callback receipt failed: %v", err)
	}
	assertReceiptAttributed(t, db, attemptID, orderID, "T-V2")

	query := receiptEvidence("T-V2", "RGP-V2", "100.00",
		paymentcontract.EpayEvidenceSourceQuery, paymentcontract.EpayProofQueryRSASigned)
	if _, err := svc.ApplyRechargeReceipt(context.Background(), query); err != nil {
		t.Fatalf("v2 query replay failed: %v", err)
	}
	assertReceiptCount(t, db, attemptID, 1)
	replayed := loadTestReceipt(t, db, "T-V2")
	if replayed.ProofKind != paymentcontract.EpayProofCallbackRSASigned {
		t.Fatalf("replay must not overwrite original proof_kind=%s", replayed.ProofKind)
	}
}

// 实收层金额定点纵深校验：指数、超长小数、负数、零额一律拒绝。
func TestEpayRechargeReceiptAmountRejected(t *testing.T) {
	cases := []string{"1e2", "100.001", "-100", "0", "100.000"}
	for _, amountRaw := range cases {
		t.Run(amountRaw, func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			seedRechargeAttempt(t, db, orderID, channelID, "RGP-AMT-"+amountRaw, constants.PaymentStatusInitiated, nil)
			svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

			ev := receiptEvidence("T-AMT", "RGP-AMT-"+amountRaw, amountRaw,
				paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
			if _, err := svc.ApplyRechargeReceipt(context.Background(), ev); !errors.Is(err, ErrRechargeReceiptInvalid) {
				t.Fatalf("amount %q: err=%v, want ErrRechargeReceiptInvalid", amountRaw, err)
			}
		})
	}
}

// 待核证据登记后返回独立哨兵：调用方可区分"已登记待核"与"真未找到"。
func TestEpayRechargePendingEvidenceSentinel(t *testing.T) {
	t.Run("unmatched_attempt_pending", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		ev := receiptEvidence("T-X", "RGP-MISSING-SENTINEL", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		_, err := svc.ApplyRechargeReceipt(context.Background(), ev)
		if !errors.Is(err, paymentcontract.ErrRechargeEvidencePending) {
			t.Fatalf("err=%v, want wrapped ErrRechargeEvidencePending", err)
		}
		if !errors.Is(err, ErrRechargeAttemptNotFound) {
			t.Fatalf("err=%v, want wrapped ErrRechargeAttemptNotFound", err)
		}
		if loadTestReceiptByReason(t, db, "unmatched") == nil {
			t.Fatal("unmatched evidence must persist a pending row")
		}
	})

	t.Run("missing_trade_no_pending", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		seedRechargeAttempt(t, db, orderID, channelID, "RGP-SENTINEL", constants.PaymentStatusInitiated, nil)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		ev := receiptEvidence("", "RGP-SENTINEL", "100.00",
			paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
		_, err := svc.ApplyRechargeReceipt(context.Background(), ev)
		if !errors.Is(err, paymentcontract.ErrRechargeEvidencePending) {
			t.Fatalf("err=%v, want wrapped ErrRechargeEvidencePending", err)
		}
		if loadTestReceiptByReason(t, db, "missing_trade_no") == nil {
			t.Fatal("missing trade_no evidence must persist a pending row")
		}
	})
}

// 归属 / 异常登记写结构化审计日志：必备字段齐全，且不落 key / 联系方式 / 验签原文 / IP 明文。
func TestEpayRechargeReceiptAuditLogFields(t *testing.T) {
	core, observed := observer.New(zap.DebugLevel)
	original := logger.L
	logger.L = zap.New(core)
	defer func() { logger.L = original }()

	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-LOG", constants.PaymentStatusInitiated, nil)
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

	callback := receiptEvidence("T-LOG", "RGP-LOG", "100.00",
		paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
	callback.PayerIP = "203.0.113.99"
	if _, err := svc.ApplyRechargeReceipt(context.Background(), callback); err != nil {
		t.Fatalf("attribution failed: %v", err)
	}
	// 第二笔不同交易号登记异常。
	second := receiptEvidence("T-LOG2", "RGP-LOG", "100.00",
		paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
	if _, err := svc.ApplyRechargeReceipt(context.Background(), second); err != nil {
		t.Fatalf("exception receipt failed: %v", err)
	}

	required := []string{"order_no", "task_id", "receipt_id", "trade_no"}
	sensitive := map[string]bool{
		"payer_ip": true, "ip": true, "secret": true, "key": true,
		"sign": true, "signature": true, "contact": true, "email": true, "phone": true,
	}
	checkMessage := func(msg string) {
		entries := observed.FilterMessage(msg).All()
		if len(entries) == 0 {
			t.Fatalf("log %q missing", msg)
		}
		for _, e := range entries {
			fields := e.ContextMap()
			for _, key := range required {
				if _, ok := fields[key]; !ok {
					t.Errorf("message %q missing field %q", msg, key)
				}
			}
			for key := range fields {
				if sensitive[strings.ToLower(key)] {
					t.Errorf("message %q leaks sensitive field %q", msg, key)
				}
			}
		}
	}
	checkMessage("gpt_recharge_receipt_attributed")
	checkMessage("gpt_recharge_receipt_exception")
	_ = attemptID
}

func TestReviewOrphan99(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	_ = seedRechargeAttempt(t, db, orderID, channelID, "RGP-ORPHAN", constants.PaymentStatusSuccess, nil)
	verifier := &fakeVerifier{evidence: receiptEvidence("T-ORPHAN", "RGP-ORPHAN", "99.00",
		paymentcontract.EpayEvidenceSourceQuery, paymentcontract.EpayProofQueryKeyAuthenticated)}
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)

	if err := svc.RecoverOrphanReceipts(context.Background()); err != nil {
		t.Fatalf("orphan recovery failed: %v", err)
	}

	task := loadTestTaskByParent(t, db, orderID)
	if countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed) != 0 || task.Status == gptdomain.StatusAwaitingAuth {
		t.Errorf("underpayment accepted, task=%s", task.Status)
	}
}
func TestReviewConflict(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-R1", constants.PaymentStatusInitiated, nil)
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

	callback := receiptEvidence("T1", "RGP-R1", "100.00",
		paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
	if _, err := svc.ApplyRechargeReceipt(context.Background(), callback); err != nil {
		t.Fatalf("callback receipt failed: %v", err)
	}

	assertReceiptAttributed(t, db, attemptID, orderID, "T1")

	query := receiptEvidence("T1", "RGP-R1", "99.00", paymentcontract.EpayEvidenceSourceQuery, paymentcontract.EpayProofQueryKeyAuthenticated)
	_, err := svc.ApplyRechargeReceipt(context.Background(), query)
	task := loadTestTaskByParent(t, db, orderID)
	if task.FrozenReason == "" && task.Status == gptdomain.StatusAwaitingAuth && countTestReceipts(t, db, gptdomain.ReceiptDispositionAttributed) == 1 {
		t.Errorf("conflicting amount but task=%s frozen=%q payment.exception=%s err=%v", task.Status, task.FrozenReason, loadPayment(t, db, attemptID).ExceptionCode, err)
	}
}

// TestRecheckRechargeByOrderRequiresOwnership 守住缺陷 36：按父单号主动查单必须先过
// 归属校验——非持有人与匿名调用一律拒绝，且一行网关请求都不发；持单人正常查单一次。
func TestRecheckRechargeByOrderRequiresOwnership(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{
		ProviderType: constants.PaymentProviderEpay,
		ChannelType:  constants.PaymentChannelTypeAlipay,
		Active:       true,
		MerchantID:   testRechargeMerchant,
	})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{
		BizType:   constants.FulfillmentTypeGPTRecharge,
		ExpiresAt: time.Now().Add(time.Hour),
		ProductID: 1,
	})
	seedRechargeAttempt(t, db, orderID, channelID, "RGP-RECHECK-1", constants.PaymentStatusInitiated, func(p *paymentdomain.Payment) {
		p.ProviderPayload = jsonmap.JSON{
			"biz_type":     constants.FulfillmentTypeGPTRecharge,
			"merchant_id":  testRechargeMerchant,
			"epay_version": "v1",
		}
	})
	verifier := &fakeVerifier{evidence: paidQueryEvidence(testRechargeMerchant)}
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)

	// 他人的浏览器：拒绝，零外呼。
	if err := svc.RecheckRechargePaymentByOrder(context.Background(), orderID, []byte("browser-digest-foreign")); !errors.Is(err, ErrRechargeAccessVersion) {
		t.Fatalf("non-owner recheck err=%v, want ErrRechargeAccessVersion", err)
	}
	// 匿名（空 / 纯空白摘要）：拒绝，零外呼。
	for _, digest := range [][]byte{nil, []byte("   ")} {
		if err := svc.RecheckRechargePaymentByOrder(context.Background(), orderID, digest); !errors.Is(err, ErrRechargeAccessVersion) {
			t.Fatalf("blank digest %q err=%v, want ErrRechargeAccessVersion", digest, err)
		}
	}
	if len(verifier.queried) != 0 {
		t.Fatalf("unauthorized recheck must not query gateway, got %v", verifier.queried)
	}

	// 持单人：真的查单一次（同一尝试，不产生第二条）。
	if err := svc.RecheckRechargePaymentByOrder(context.Background(), orderID, []byte(testRechargeDigest)); err != nil {
		t.Fatalf("owner recheck err=%v", err)
	}
	if len(verifier.queried) != 1 || verifier.queried[0] != "RGP-RECHECK-1" {
		t.Fatalf("queried=%v, want exactly one query for RGP-RECHECK-1", verifier.queried)
	}

	// 不存在的父单：与服务端错误口径分开——按无效订单拒绝，同样零外呼。
	before := len(verifier.queried)
	if err := svc.RecheckRechargePaymentByOrder(context.Background(), 999999, []byte(testRechargeDigest)); err == nil {
		t.Fatal("recheck for unknown order must fail")
	}
	if len(verifier.queried) != before {
		t.Fatalf("unknown order must not query gateway, got %v", verifier.queried)
	}

	// 零值订单号：前置拒绝，不落库、不外呼。这条早退分支必须自己有用例，
	// 否则删掉它不会有任何测试变红（复审 N2）。
	if err := svc.RecheckRechargePaymentByOrder(context.Background(), 0, []byte(testRechargeDigest)); !errors.Is(err, ErrRechargeInvalid) {
		t.Fatalf("order id 0 err=%v, want ErrRechargeInvalid", err)
	}
	if len(verifier.queried) != before {
		t.Fatalf("order id 0 must not query gateway, got %v", verifier.queried)
	}

	// 脏数据：库里任务摘要为空时，任何请求（含空摘要）都必须 fail-closed，不得因
	// "空 == 空"放行，也不得按"查无此单"之外的路径走到网关（复审 N1，同 35 的 M5）。
	if err := db.Model(&gptdomain.Task{}).Where("parent_order_id = ?", orderID).
		Update("browser_digest", "").Error; err != nil {
		t.Fatalf("blank stored digest: %v", err)
	}
	// 白盒直调归属函数：端到端入口已对空摘要早退，只有直调才能把"库里空 + 入参空"
	// 这一对同时送到比较处，从而钉住 assertOwnsRechargeOrder 自己的 fail-closed
	// （只留 `!=` 会退化成"空 == 空"放行；删掉这层就靠这里变红）。
	if err := svc.assertOwnsRechargeOrder(orderID, ""); !errors.Is(err, ErrRechargeAccessVersion) {
		t.Fatalf("blank stored digest + blank actor must be rejected, err=%v", err)
	}
	for _, digest := range [][]byte{nil, []byte("   "), []byte(testRechargeDigest)} {
		if err := svc.RecheckRechargePaymentByOrder(context.Background(), orderID, digest); !errors.Is(err, ErrRechargeAccessVersion) {
			t.Fatalf("blank stored digest, request %q: err=%v, want ErrRechargeAccessVersion", digest, err)
		}
	}
	if len(verifier.queried) != before {
		t.Fatalf("blank stored digest must not query gateway, got %v", verifier.queried)
	}
	// 复原摘要后同一持单人仍能查单：证明上面的拒绝确实来自空摘要，不是别的副作用。
	if err := db.Model(&gptdomain.Task{}).Where("parent_order_id = ?", orderID).
		Update("browser_digest", testRechargeDigest).Error; err != nil {
		t.Fatalf("restore digest: %v", err)
	}
}

// TestPaidTaskQueuesWhenSessionStillValid 付款确认且会话仍 attached 未过期：
// 任务 pending_payment → queued，事务提交后投建单消息（delay 0）；密文尚未提交上游。
func TestPaidTaskQueuesWhenSessionStillValid(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-QUEUED", constants.PaymentStatusInitiated, nil)
	seedRechargeSession(t, db, orderID, gptdomain.SessionAttached, time.Now().Add(20*time.Minute))

	queue := &fakeRechargeQueue{}
	alerts := &fakeRechargeAlerts{}
	svc := newTestServiceWithHooks(db, defaultConfig(channelID), &fakeCreator{}, nil, queue, alerts)

	if _, err := svc.ApplyRechargeReceipt(context.Background(), receiptEvidence("T-Q1", "RGP-QUEUED", "100.00",
		paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)); err != nil {
		t.Fatalf("receipt failed: %v", err)
	}
	assertReceiptAttributed(t, db, attemptID, orderID, "T-Q1")
	task := loadTestTaskByParent(t, db, orderID)
	if task.Status != gptdomain.StatusQueued {
		t.Fatalf("task status=%s, want queued", task.Status)
	}
	if queue.submitCount() != 1 {
		t.Fatalf("submit enqueues=%d, want 1", queue.submitCount())
	}
	enq := queue.submit[0]
	if enq.taskID != task.ID || enq.attempt != task.AttemptNo || enq.delay != 0 {
		t.Fatalf("enqueue=%+v, want task=%d attempt=%d delay=0", enq, task.ID, task.AttemptNo)
	}
	if alerts.has("session_missing_at_payment") {
		t.Error("valid session must not emit session_missing_at_payment")
	}
	var session gptdomain.Session
	if err := db.Where("order_id = ?", orderID).First(&session).Error; err != nil {
		t.Fatalf("load session failed: %v", err)
	}
	if session.PayloadCiphertext == "" {
		t.Error("payload ciphertext must remain until submit upstream")
	}
}

// TestPaidTaskAwaitsAuthWhenSessionUnavailable 会话过期 / 已消费 / 已擦除 / 缺失时，
// 付款确认后任务落 awaiting_auth 并告警 session_missing_at_payment，不投建单消息。
func TestPaidTaskAwaitsAuthWhenSessionUnavailable(t *testing.T) {
	cases := []struct {
		name      string
		state     gptdomain.SessionState
		expiresAt time.Time
		missing   bool
	}{
		{name: "expired", state: gptdomain.SessionAttached, expiresAt: time.Now().Add(-time.Minute)},
		{name: "consumed", state: gptdomain.SessionConsumed, expiresAt: time.Now().Add(20 * time.Minute)},
		{name: "erased", state: gptdomain.SessionErased, expiresAt: time.Now().Add(20 * time.Minute)},
		{name: "missing", missing: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			seedRechargeAttempt(t, db, orderID, channelID, "RGP-AWAIT-"+tc.name, constants.PaymentStatusInitiated, nil)
			if !tc.missing {
				seedRechargeSession(t, db, orderID, tc.state, tc.expiresAt)
			}
			queue := &fakeRechargeQueue{}
			alerts := &fakeRechargeAlerts{}
			svc := newTestServiceWithHooks(db, defaultConfig(channelID), &fakeCreator{}, nil, queue, alerts)

			if _, err := svc.ApplyRechargeReceipt(context.Background(), receiptEvidence("T-A-"+tc.name, "RGP-AWAIT-"+tc.name, "100.00",
				paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)); err != nil {
				t.Fatalf("receipt failed: %v", err)
			}
			task := loadTestTaskByParent(t, db, orderID)
			if task.Status != gptdomain.StatusAwaitingAuth {
				t.Fatalf("task status=%s, want awaiting_auth", task.Status)
			}
			if !alerts.has("session_missing_at_payment") {
				t.Error("unavailable session must alert session_missing_at_payment")
			}
			if queue.submitCount() != 0 {
				t.Fatalf("submit enqueues=%d, want 0 (awaiting_auth must not queue)", queue.submitCount())
			}
			// 告警 detail 不得携带会话密文 / ref 摘要。
			for _, detail := range alerts.details {
				if strings.Contains(detail, "ciphertext-not-plaintext") || strings.Contains(detail, "ref-digest-") {
					t.Fatalf("alert detail leaks session material: %q", detail)
				}
			}
		})
	}
}

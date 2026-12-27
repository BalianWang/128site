package refund_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	. "github.com/dujiao-next/internal/modules/order/application/refund"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	paymentgormstore "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const testRechargeRefundSecret = "test-guest-credential-secret-with-32-bytes"

type rechargeRefundFixture struct {
	db         *gorm.DB
	svc        *RechargeRefundService
	orderStore ordercontract.Store
	payments   *paymentgormstore.Store
}

func setupRechargeRefundDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:recharge_refund_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&orderdomain.OrderRefundRecord{},
		&fulfillmentdomain.Fulfillment{},
		&paymentdomain.Payment{},
		&gptdomain.Task{},
		&gptdomain.Receipt{},
		&gptdomain.Event{},
		&gptdomain.Session{},
		&cardsecretdomain.Secret{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

func newRechargeRefundFixture(t *testing.T, db *gorm.DB) *rechargeRefundFixture {
	t.Helper()
	orderStore := ordergormstore.New(db, testRechargeRefundSecret).
		WithPaymentTxStore(func(tx *gorm.DB) ordercontract.PaymentReader {
			return paymentgormstore.New(tx, testRechargeRefundSecret)
		})
	paymentStore := paymentgormstore.New(db, testRechargeRefundSecret)
	svc := NewRechargeRefundService(RechargeRefundOptions{
		OrderStore: orderStore,
		Payments:   paymentStore,
		Sessions:   gptgormstore.New(db, testRechargeRefundSecret),
		Now:        func() time.Time { return time.Now().UTC().Truncate(time.Second) },
	})
	return &rechargeRefundFixture{db: db, svc: svc, orderStore: orderStore, payments: paymentStore}
}

type seedRefundReceiptInput struct {
	ParentStatus  string
	TaskStatus    gptdomain.Status
	PaymentAmount decimal.Decimal
	FeeAmount     decimal.Decimal
	FeePolicy     string
	ReceiptAmount decimal.Decimal
	Disposition   string
	ExceptionCode string
	UpstreamUUID  *string
	GrantRef      string
}

func seedRechargeRefundScenario(t *testing.T, db *gorm.DB, in seedRefundReceiptInput) (*orderdomain.Order, *gptdomain.Receipt, *gptdomain.Task) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	if in.ParentStatus == "" {
		in.ParentStatus = constants.OrderStatusPaid
	}
	if in.TaskStatus == "" {
		in.TaskStatus = gptdomain.StatusAwaitingAuth
	}
	parent := &orderdomain.Order{
		OrderNo:          "RGP-REFUND-PARENT",
		BizType:          constants.FulfillmentTypeGPTRecharge,
		Status:           in.ParentStatus,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(in.PaymentAmount),
		TotalAmount:      money.FromDecimal(in.PaymentAmount),
		OnlinePaidAmount: money.FromDecimal(in.PaymentAmount),
		RefundedAmount:   money.FromDecimal(decimal.Zero),
		PaidAt:           &now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(parent).Error; err != nil {
		t.Fatalf("create parent order failed: %v", err)
	}
	child := &orderdomain.Order{
		OrderNo:          "RGP-REFUND-CHILD",
		ParentID:         &parent.ID,
		BizType:          constants.FulfillmentTypeGPTRecharge,
		Status:           in.ParentStatus,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(in.PaymentAmount),
		TotalAmount:      money.FromDecimal(in.PaymentAmount),
		OnlinePaidAmount: money.FromDecimal(in.PaymentAmount),
		RefundedAmount:   money.FromDecimal(decimal.Zero),
		PaidAt:           &now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(child).Error; err != nil {
		t.Fatalf("create child order failed: %v", err)
	}
	payload := jsonmap.JSON{"biz_type": constants.FulfillmentTypeGPTRecharge}
	payment := &paymentdomain.Payment{
		OrderID:           parent.ID,
		ChannelID:         1,
		ProviderType:      constants.PaymentProviderEpay,
		ChannelType:       constants.PaymentChannelTypeAlipay,
		InteractionMode:   constants.PaymentInteractionRedirect,
		Amount:            money.FromDecimal(in.PaymentAmount),
		FeeAmount:         money.FromDecimal(in.FeeAmount),
		FeePolicy:         in.FeePolicy,
		Currency:          "CNY",
		Status:            constants.PaymentStatusSuccess,
		ExceptionCode:     in.ExceptionCode,
		GatewayOrderNo:    "RGP-GW-001",
		PaymentAttemptKey: strPtr("RGP-GW-001"),
		ProviderPayload:   payload,
		PaidAt:            &now,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}
	task := &gptdomain.Task{
		TenantID:           "test-tenant",
		ParentOrderID:      &parent.ID,
		ChildOrderID:       child.ID,
		RequestKey:         "RGP-REFUND-KEY-001",
		Status:             in.TaskStatus,
		Version:            0,
		BrowserDigest:      "digest",
		UpstreamUUID:       in.UpstreamUUID,
		GrantRefCiphertext: in.GrantRef,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("create task failed: %v", err)
	}
	disposition := in.Disposition
	if disposition == "" {
		disposition = gptdomain.ReceiptDispositionAttributed
	}
	receipt := &gptdomain.Receipt{
		Provider:           constants.PaymentProviderEpay,
		MerchantAccount:    "merchant-001",
		ChannelTradeNo:     "RGP-TRADE-001",
		GatewayOrderNo:     "RGP-GW-001",
		PaymentID:          &payment.ID,
		OrderID:            &parent.ID,
		FulfillmentOrderID: &parent.ID,
		Amount:             money.FromDecimal(in.ReceiptAmount),
		Currency:           "CNY",
		Disposition:        disposition,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := db.Create(receipt).Error; err != nil {
		t.Fatalf("create receipt failed: %v", err)
	}
	return parent, receipt, task
}

func strPtr(s string) *string { return &s }

func refundProofFor(receipt *gptdomain.Receipt, adminID uint, amount decimal.Decimal, channelRefundNo string) gptcontract.RefundProof {
	proof := gptcontract.RefundProof{
		RefundRequestNo: strValue(receipt.RefundRequestNo),
		OperatorID:      adminID,
		OriginalTradeNo: receipt.ChannelTradeNo,
		Amount:          money.FromDecimal(amount),
		Currency:        receipt.Currency,
		VerifiedAt:      time.Now().UTC().Truncate(time.Second),
		EvidenceRef:     "epay后台截图(脱敏):RGP-TRADE-001",
	}
	if channelRefundNo != "" {
		proof.ChannelRefundNo = &channelRefundNo
	}
	return proof
}

func strValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func loadReceipt(t *testing.T, db *gorm.DB, id uint) *gptdomain.Receipt {
	t.Helper()
	var receipt gptdomain.Receipt
	if err := db.First(&receipt, id).Error; err != nil {
		t.Fatalf("load receipt failed: %v", err)
	}
	return &receipt
}

func loadTask(t *testing.T, db *gorm.DB, id uint) *gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	if err := db.First(&task, id).Error; err != nil {
		t.Fatalf("load task failed: %v", err)
	}
	return &task
}

func lastRefundRecord(t *testing.T, db *gorm.DB, orderID uint) *orderdomain.OrderRefundRecord {
	t.Helper()
	var records []orderdomain.OrderRefundRecord
	if err := db.Where("order_id = ?", orderID).Order("id DESC").Find(&records).Error; err != nil {
		t.Fatalf("list refund records failed: %v", err)
	}
	if len(records) == 0 {
		t.Fatalf("no refund record for order %d", orderID)
	}
	return &records[0]
}

// TestRechargeRefund 充值专用原路退款、冲正与解冻全链路用例。
func TestRechargeRefund(t *testing.T) {
	t.Run("buyer_paid_fee_refunds_gross", TestRechargeRefundBuyerPaidFeeRefundsGross)
	t.Run("merchant_absorbed_fee_refunds_principal", TestRechargeRefundMerchantAbsorbedFeeRefundsPrincipal)
	t.Run("other_payment_not_aggregated", TestRechargeRefundOtherPaymentNotAggregated)
	t.Run("exception_receipt_independent_refund", TestRechargeRefundExceptionReceiptIndependentRefund)
	t.Run("mutex_with_active_attempt", TestRechargeRefundMutexWithActiveAttempt)
	t.Run("confirm_idempotent_no_double_ledger", TestRechargeRefundConfirmIdempotentNoDoubleLedger)
	t.Run("record_reversal_freezes_task", TestRechargeRefundRecordReversalFreezesTask)
	t.Run("reversal_rejects_refunded_receipt", TestRechargeRefundReversalRejectsRefundedReceipt)
	t.Run("reversal_dedup_by_channel_no", TestRechargeRefundReversalDedupByChannelNo)
	t.Run("resolve_unpaid_restores_without_reviving_grant", TestRechargeRefundResolveUnpaidRestoresWithoutRevivingGrant)
	t.Run("resolve_requires_termination_evidence", TestRechargeRefundResolveRequiresTerminationEvidence)
	t.Run("partial_refund_rejected", TestRechargeRefundPartialRefundRejected)
	t.Run("blocks_settlement_while_in_flight", TestRechargeRefundBlocksSettlementWhileInFlight)
	t.Run("generic_refund_paths_rejected", TestRechargeRefundGenericPathsRejected)
	t.Run("fee_update_rejected", TestRechargeRefundFeeUpdateRejected)
	t.Run("frozen_task_refund_blocked", TestRechargeRefundFrozenTaskRefundBlocked)
	t.Run("cumulative_refund_cap_blocks_second", TestRechargeRefundCumulativeCapBlocksSecond)
	t.Run("reversal_rejects_in_flight_receipt", TestRechargeRefundReversalRejectsInFlightReceipt)
	t.Run("confirm_rejects_reversed_receipt", TestRechargeRefundConfirmRejectsReversedReceipt)
}

// 本金 100、买家另付 2 元手续费：原路退买家实付 102，手续费单列退还。
func TestRechargeRefundBuyerPaidFeeRefundsGross(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(102),
		FeeAmount:     decimal.NewFromInt(2),
		FeePolicy:     constants.PaymentFeePolicyCustomerSurcharge,
		ReceiptAmount: decimal.NewFromInt(102),
	})

	requestNo, err := fx.svc.BeginRefund(receipt.ID, 7)
	if err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	if requestNo == "" {
		t.Fatal("expected stable refund request no")
	}

	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(102), "RF-EPAY-001")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("confirm refund failed: %v", err)
	}

	refreshed := loadReceipt(t, db, receipt.ID)
	if refreshed.Disposition != gptcontract.ReceiptDispositionRefunded {
		t.Fatalf("receipt disposition=%s, want refunded", refreshed.Disposition)
	}
	if refreshed.ChannelRefundNo == nil || *refreshed.ChannelRefundNo != "RF-EPAY-001" {
		t.Fatalf("channel refund no not persisted: %+v", refreshed.ChannelRefundNo)
	}
	record := lastRefundRecord(t, db, *refreshed.OrderID)
	// 账本 Amount 记本金 100，手续费 2 单列；refunded_amount 按实付总额 102 累加。
	if !record.Amount.Decimal.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("refund principal=%s, want 100", record.Amount.String())
	}
	if !record.PaymentFeeRefunded || !record.PaymentFeeRefundedAmount.Decimal.Equal(decimal.NewFromInt(2)) {
		t.Fatalf("buyer-paid fee must be refunded: %+v", record)
	}
	refreshedParent, err := fx.orderStore.GetByID(*refreshed.OrderID)
	if err != nil {
		t.Fatalf("reload parent failed: %v", err)
	}
	if !refreshedParent.RefundedAmount.Decimal.Equal(decimal.NewFromInt(102)) {
		t.Fatalf("refunded_amount=%s, want gross 102", refreshedParent.RefundedAmount.String())
	}
	refreshedTask := loadTask(t, db, task.ID)
	if refreshedTask.Status != gptdomain.StatusClosed {
		t.Fatalf("task status=%s, want closed", refreshedTask.Status)
	}
}

// TestRechargeRefundErasesBoundSession BeginRefund 认领成功后，绑定到子单的会话立即擦除，
// 原因 refunded；退款事务与认领结果不被擦除动作影响。
func TestRechargeRefundErasesBoundSession(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(102),
		FeeAmount:     decimal.NewFromInt(2),
		FeePolicy:     constants.PaymentFeePolicyCustomerSurcharge,
		ReceiptAmount: decimal.NewFromInt(102),
	})

	session := gptdomain.Session{
		TenantID:          "test-tenant",
		RefDigest:         "digest-erase-refund",
		BrowserDigest:     "digest",
		PayloadCiphertext: "seed-ciphertext",
		EmailIndex:        "seed-index",
		State:             gptdomain.SessionAttached,
		OrderID:           task.ParentOrderID,
		ExpiresAt:         time.Now().Add(10 * time.Minute),
		CreatedAt:         time.Now(),
		UpdatedAt:         time.Now(),
	}
	if err := db.Create(&session).Error; err != nil {
		t.Fatalf("seed session failed: %v", err)
	}

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}

	var got gptdomain.Session
	if err := db.First(&got, session.ID).Error; err != nil {
		t.Fatalf("load session failed: %v", err)
	}
	if got.State != gptdomain.SessionErased {
		t.Fatalf("session state=%s, want erased", got.State)
	}
	if got.EraseReason != gptdomain.EraseReasonRefunded {
		t.Fatalf("erase_reason=%s, want %s", got.EraseReason, gptdomain.EraseReasonRefunded)
	}
	if got.PayloadCiphertext != "" {
		t.Fatalf("session ciphertext must be cleared after erase")
	}
	if got.ErasedAt == nil {
		t.Fatalf("session erased_at must be recorded")
	}
}

// 商户承担 2 元手续费：买家实付 100，手续费是商户成本，不得加给买家退还。
func TestRechargeRefundMerchantAbsorbedFeeRefundsPrincipal(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(100),
		FeeAmount:     decimal.NewFromInt(2),
		FeePolicy:     constants.PaymentFeePolicyMerchantAbsorbed,
		ReceiptAmount: decimal.NewFromInt(100),
	})

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("confirm refund failed: %v", err)
	}
	record := lastRefundRecord(t, db, *receipt.OrderID)
	if !record.Amount.Decimal.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("refund principal=%s, want 100", record.Amount.String())
	}
	if record.PaymentFeeRefunded || !record.PaymentFeeRefundedAmount.Decimal.IsZero() {
		t.Fatalf("merchant-absorbed fee must not be refunded to buyer: %+v", record)
	}
	refreshedParent, err := fx.orderStore.GetByID(*receipt.OrderID)
	if err != nil {
		t.Fatalf("reload parent failed: %v", err)
	}
	if !refreshedParent.RefundedAmount.Decimal.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("refunded_amount=%s, want 100", refreshedParent.RefundedAmount.String())
	}
}

// 同单另一笔成功支付的手续费不得计入本笔退款快照；只取收款行绑定的 payment_id。
func TestRechargeRefundOtherPaymentNotAggregated(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	parent, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(102),
		FeeAmount:     decimal.NewFromInt(2),
		FeePolicy:     constants.PaymentFeePolicyCustomerSurcharge,
		ReceiptAmount: decimal.NewFromInt(102),
	})
	// 同单第二笔成功支付：商户承担 5 元手续费，不得被汇总进本笔退款。
	other := &paymentdomain.Payment{
		OrderID:           parent.ID,
		ChannelID:         1,
		ProviderType:      constants.PaymentProviderEpay,
		ChannelType:       constants.PaymentChannelTypeAlipay,
		Amount:            money.FromDecimal(decimal.NewFromInt(100)),
		FeeAmount:         money.FromDecimal(decimal.NewFromInt(5)),
		FeePolicy:         constants.PaymentFeePolicyMerchantAbsorbed,
		Currency:          "CNY",
		Status:            constants.PaymentStatusSuccess,
		GatewayOrderNo:    "RGP-GW-002",
		PaymentAttemptKey: strPtr("RGP-GW-002"),
		ProviderPayload:   jsonmap.JSON{"biz_type": constants.FulfillmentTypeGPTRecharge},
		CreatedAt:         time.Now(),
		UpdatedAt:         time.Now(),
	}
	if err := db.Create(other).Error; err != nil {
		t.Fatalf("create other payment failed: %v", err)
	}

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(102), "")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("confirm refund failed: %v", err)
	}
	record := lastRefundRecord(t, db, parent.ID)
	if !record.PaymentFeeRefundedAmount.Decimal.Equal(decimal.NewFromInt(2)) {
		t.Fatalf("fee refunded=%s, want bound payment fee 2; other payment must not be aggregated", record.PaymentFeeRefundedAmount.String())
	}
}

// 重复款（异常收款行）独立原路退款：不冲订单、不动有效任务与预留卡。
func TestRechargeRefundExceptionReceiptIndependentRefund(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	parent, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(102),
		FeeAmount:     decimal.NewFromInt(2),
		FeePolicy:     constants.PaymentFeePolicyCustomerSurcharge,
		ReceiptAmount: decimal.NewFromInt(102),
		Disposition:   gptdomain.ReceiptDispositionException,
		ExceptionCode: constants.PaymentExceptionRechargeDuplicate,
	})

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin exception refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(102), "")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("confirm exception refund failed: %v", err)
	}

	refreshedParent, err := fx.orderStore.GetByID(parent.ID)
	if err != nil {
		t.Fatalf("reload parent failed: %v", err)
	}
	if refreshedParent.Status == constants.OrderStatusRefunded {
		t.Fatalf("exception refund must not reverse valid order: %s", refreshedParent.Status)
	}
	refreshedTask := loadTask(t, db, task.ID)
	if refreshedTask.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("exception refund must not touch valid task: %s", refreshedTask.Status)
	}
	var records []orderdomain.OrderRefundRecord
	if err := db.Where("order_id = ?", parent.ID).Find(&records).Error; err != nil {
		t.Fatalf("list records failed: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("exception refund must not write order refund ledger: %+v", records)
	}
}

// 抢占与退款互斥：在途提交 / 已成功 / 终态任务不得发起普通退款。
func TestRechargeRefundMutexWithActiveAttempt(t *testing.T) {
	for _, status := range []gptdomain.Status{
		gptdomain.StatusSubmitting, gptdomain.StatusProcessing, gptdomain.StatusVerification,
		gptdomain.StatusSucceeded, gptdomain.StatusClosed,
	} {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			TaskStatus:    status,
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
			t.Fatalf("status %s: expected ErrRefundNotEligible, got %v", status, err)
		}
	}
}

// 渠道已退、本地中断：补账只写一次退款记录，重复确认幂等，不重复打款。
func TestRechargeRefundConfirmIdempotentNoDoubleLedger(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	parent, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-DUP-1")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("first confirm failed: %v", err)
	}
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("idempotent confirm failed: %v", err)
	}
	var records []orderdomain.OrderRefundRecord
	if err := db.Where("order_id = ?", parent.ID).Find(&records).Error; err != nil {
		t.Fatalf("list records failed: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("expected exactly one refund record, got %d", len(records))
	}
}

// 外部冲正：冻结任务、保留已交付事实、隔离已耗卡（不回池），不改动历史成功。
func TestRechargeRefundRecordReversalFreezesTask(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	upstream := "UP-1001"
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusProcessing,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
		UpstreamUUID:  &upstream,
	})
	now := time.Now().UTC().Truncate(time.Second)
	reserved := &cardsecretdomain.Secret{
		ProductID:   1,
		SKUID:       1,
		Secret:      "reserved-card-001",
		Status:      cardsecretdomain.StatusReserved,
		OrderID:     &task.ChildOrderID,
		Purpose:     cardsecretdomain.PurposeRecharge,
		ReservedAt:  &now,
		Fingerprint: strPtr("fp-rev-001"),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := db.Create(reserved).Error; err != nil {
		t.Fatalf("seed reserved card failed: %v", err)
	}

	proof := gptcontract.RefundProof{
		RefundRequestNo: "REV-001",
		OperatorID:      7,
		OriginalTradeNo: receipt.ChannelTradeNo,
		Amount:          money.FromDecimal(decimal.NewFromInt(100)),
		Currency:        receipt.Currency,
		VerifiedAt:      now,
		EvidenceRef:     "渠道对账冲正记录(脱敏):RGP-TRADE-001",
		ChannelRefundNo: strPtr("RF-REV-1"),
	}
	if err := fx.svc.RecordReversal(receipt.ID, 7, proof); err != nil {
		t.Fatalf("record reversal failed: %v", err)
	}
	refreshed := loadReceipt(t, db, receipt.ID)
	if refreshed.Disposition != gptcontract.ReceiptDispositionReversed {
		t.Fatalf("receipt disposition=%s, want reversed", refreshed.Disposition)
	}
	refreshedTask := loadTask(t, db, task.ID)
	if refreshedTask.Status != gptdomain.StatusManualReview || refreshedTask.FrozenReason == "" {
		t.Fatalf("task must be frozen to manual_review: %+v", refreshedTask)
	}
	// 已受理 UUID 保留，历史成功事实不被冲掉。
	if refreshedTask.UpstreamUUID == nil || *refreshedTask.UpstreamUUID != upstream {
		t.Fatalf("upstream UUID must be preserved: %+v", refreshedTask.UpstreamUUID)
	}
	// 预留卡隔离不回池：冲正不释放占用，卡密仍为 reserved。
	var card cardsecretdomain.Secret
	if err := db.Where("order_id = ?", task.ChildOrderID).First(&card).Error; err != nil {
		t.Fatalf("load reserved card failed: %v", err)
	}
	if card.Status != cardsecretdomain.StatusReserved {
		t.Fatalf("reserved card must stay reserved after reversal, status=%s", card.Status)
	}
}

// 已正常退款的收款行不得再被冲正凭证改写；源处置守卫拒绝且行不变。
func TestRechargeRefundReversalRejectsRefundedReceipt(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusProcessing,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	if err := db.Model(&gptdomain.Receipt{}).Where("id = ?", receipt.ID).
		Update("disposition", gptcontract.ReceiptDispositionRefunded).Error; err != nil {
		t.Fatalf("seed refunded receipt failed: %v", err)
	}

	proof := gptcontract.RefundProof{
		RefundRequestNo: "REV-002",
		OperatorID:      7,
		OriginalTradeNo: receipt.ChannelTradeNo,
		Amount:          money.FromDecimal(decimal.NewFromInt(100)),
		Currency:        receipt.Currency,
		VerifiedAt:      time.Now().UTC().Truncate(time.Second),
		EvidenceRef:     "渠道对账冲正记录(脱敏):RGP-TRADE-001",
		ChannelRefundNo: strPtr("RF-REV-2"),
	}
	if err := fx.svc.RecordReversal(receipt.ID, 7, proof); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
		t.Fatalf("reversal on refunded receipt must be rejected, got %v", err)
	}
	refreshed := loadReceipt(t, db, receipt.ID)
	if refreshed.Disposition != gptcontract.ReceiptDispositionRefunded {
		t.Fatalf("receipt must stay refunded, disposition=%s", refreshed.Disposition)
	}
	if refreshed.ChannelRefundNo != nil {
		t.Fatalf("channel refund no must not be overwritten: %+v", refreshed.ChannelRefundNo)
	}
}

// 同一渠道退款流水重复冲正通知按流水去重，第二次幂等返回、不重复冻结。
func TestRechargeRefundReversalDedupByChannelNo(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusProcessing,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	proof := gptcontract.RefundProof{
		RefundRequestNo: "REV-003",
		OperatorID:      7,
		OriginalTradeNo: receipt.ChannelTradeNo,
		Amount:          money.FromDecimal(decimal.NewFromInt(100)),
		Currency:        receipt.Currency,
		VerifiedAt:      time.Now().UTC().Truncate(time.Second),
		EvidenceRef:     "渠道对账冲正记录(脱敏):RGP-TRADE-001",
		ChannelRefundNo: strPtr("RF-REV-3"),
	}
	if err := fx.svc.RecordReversal(receipt.ID, 7, proof); err != nil {
		t.Fatalf("first reversal failed: %v", err)
	}
	if err := fx.svc.RecordReversal(receipt.ID, 7, proof); err != nil {
		t.Fatalf("duplicate reversal must be idempotent, got %v", err)
	}
	refreshedTask := loadTask(t, db, task.ID)
	if refreshedTask.Status != gptdomain.StatusManualReview {
		t.Fatalf("task status=%s, want manual_review", refreshedTask.Status)
	}
}

// 未决退款核实终止且确证未退后解冻：无外发历史回 awaiting_auth，已撤销授权不复活。
func TestRechargeRefundResolveUnpaidRestoresWithoutRevivingGrant(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusQueued,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
		GrantRef:      "",
	})

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "")
	proof.ChannelTerminated = true
	proof.TerminationRef = "epay终止单号(脱敏):RGP-TERM-001"
	if err := fx.svc.ResolveUnpaidRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("resolve unpaid refund failed: %v", err)
	}
	refreshedTask := loadTask(t, db, task.ID)
	if refreshedTask.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("task status=%s, want awaiting_auth", refreshedTask.Status)
	}
	if refreshedTask.GrantRefCiphertext != "" {
		t.Fatalf("revoked grant must not be revived: %q", refreshedTask.GrantRefCiphertext)
	}
	refreshedReceipt := loadReceipt(t, db, receipt.ID)
	// 解冻只清在途标记、保留原归属：把处置改写成 refund_cancelled 会让任务回到
	// awaiting_auth 却查不到 attributed 收款行（既不能授权也不能再认领退款）。
	if refreshedReceipt.Disposition != gptdomain.ReceiptDispositionAttributed {
		t.Fatalf("receipt disposition=%s, want attributed（原归属必须保留）", refreshedReceipt.Disposition)
	}
	if refreshedReceipt.RefundRequestNo != nil {
		t.Fatalf("in-flight refund marker must be cleared after resolve: %+v", refreshedReceipt)
	}
}

// TestRechargeRefundUnpaidRestoreRequiresFreshDecision B04：已外发任务被证实未打款后退回人工，
// 必须按审计恢复失败类别并推进版本；旧裁决失效，二次认领必须重新裁决。未重新裁决不得
// 再次进入 refund_pending；重新裁决后只成功一次。
func TestRechargeRefundUnpaidRestoreRequiresFreshDecision(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	upstream := "UP-B04-1"
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusManualReview,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
		UpstreamUUID:  &upstream,
	})
	now := time.Now().UTC().Truncate(time.Second)
	if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
		Updates(map[string]any{"frozen_reason": "failure_business_rejected", "reason": "failure_business_rejected"}).Error; err != nil {
		t.Fatalf("freeze seed failed: %v", err)
	}
	store := gptgormstore.New(db, testRechargeRefundSecret)

	fresh := loadTask(t, db, task.ID)
	if ok, err := store.RecordRefundDecision(fresh, receipt.ID, "ev-decision-1", "admin:7", now); err != nil || !ok {
		t.Fatalf("record decision: ok=%v err=%v", ok, err)
	}
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("first BeginRefund failed: %v", err)
	}
	claimed := loadTask(t, db, task.ID)
	if claimed.Status != gptdomain.StatusRefundPending {
		t.Fatalf("status=%s, want refund_pending", claimed.Status)
	}
	claimedVersion := claimed.Version

	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "")
	proof.ChannelTerminated = true
	proof.TerminationRef = "epay终止单号(脱敏):RGP-TERM-B04"
	if err := fx.svc.ResolveUnpaidRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("resolve unpaid refund failed: %v", err)
	}
	restored := loadTask(t, db, task.ID)
	if restored.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", restored.Status)
	}
	if restored.FrozenReason != "failure_business_rejected" {
		t.Fatalf("frozen_reason=%q, want restored failure_business_rejected", restored.FrozenReason)
	}
	if restored.Version <= claimedVersion {
		t.Fatalf("version=%d must advance past %d after restore", restored.Version, claimedVersion)
	}

	// 旧裁决已随版本推进失效：未重新裁决前二次认领必须拒绝，不产生在途号。
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
		t.Fatalf("stale decision BeginRefund err=%v, want NotEligible", err)
	}
	still := loadTask(t, db, task.ID)
	if still.Status != gptdomain.StatusManualReview || still.Version != restored.Version {
		t.Fatalf("task changed after rejected reclaim: %+v", still)
	}
	stillReceipt := loadReceipt(t, db, receipt.ID)
	if stillReceipt.RefundRequestNo != nil {
		t.Fatalf("receipt must not be half-claimed: %+v", stillReceipt)
	}

	// 重新裁决（绑定新版本）后只成功一次。
	reloaded := loadTask(t, db, task.ID)
	if ok, err := store.RecordRefundDecision(reloaded, receipt.ID, "ev-decision-2", "admin:7", now); err != nil || !ok {
		t.Fatalf("record fresh decision: ok=%v err=%v", ok, err)
	}
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("fresh decision BeginRefund failed: %v", err)
	}
	second := loadTask(t, db, task.ID)
	if second.Status != gptdomain.StatusRefundPending {
		t.Fatalf("status=%s, want refund_pending", second.Status)
	}
}

// 已外发但无裁决可恢复失败类别：退回人工后保持阻断，普通未冻结分支不得再次认领。
func TestRechargeRefundUnpaidRestoreHoldsUnrecoverableOutbound(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	upstream := "UP-B04-2"
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusQueued,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
		UpstreamUUID:  &upstream,
	})
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "")
	proof.ChannelTerminated = true
	proof.TerminationRef = "epay终止单号(脱敏):RGP-TERM-B04-2"
	if err := fx.svc.ResolveUnpaidRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("resolve unpaid refund failed: %v", err)
	}
	restored := loadTask(t, db, task.ID)
	if restored.Status != gptdomain.StatusManualReview {
		t.Fatalf("status=%s, want manual_review", restored.Status)
	}
	if restored.FrozenReason == "" {
		t.Fatalf("unrecoverable outbound task must stay frozen blocked: %+v", restored)
	}
	if gptdomain.RefundDecisionEligibleReason(restored.FrozenReason) {
		t.Fatalf("held reason must not be refund-eligible: %q", restored.FrozenReason)
	}
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
		t.Fatalf("blocked reclaim err=%v, want NotEligible", err)
	}
}

// 解冻缺结构化终止证据（渠道已终止 + 确证未退）必须拒绝，自由文本截图不足为凭。
func TestRechargeRefundResolveRequiresTerminationEvidence(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusQueued,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	// 仅自由文本回执、无终止结构化证据。
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "")
	if err := fx.svc.ResolveUnpaidRefund(receipt.ID, 7, proof); !errors.Is(err, gptcontract.ErrRefundProofInvalid) {
		t.Fatalf("missing termination evidence must be rejected, got %v", err)
	}
	// 缺终止引用同样拒绝。
	proof.ChannelTerminated = true
	if err := fx.svc.ResolveUnpaidRefund(receipt.ID, 7, proof); !errors.Is(err, gptcontract.ErrRefundProofInvalid) {
		t.Fatalf("missing termination ref must be rejected, got %v", err)
	}
}

// 首发仅全额退款：部分退款请求返回可复核业务错误。
func TestRechargeRefundPartialRefundRejected(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(40), "")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); !errors.Is(err, gptcontract.ErrRefundPartialUnsupported) {
		t.Fatalf("partial refund must be rejected, got %v", err)
	}
}

// 退款在途标记纳入落账拒绝白名单：在途退款认领中的收款行不得被成功回包落账。
func TestRechargeRefundBlocksSettlementWhileInFlight(t *testing.T) {
	db := setupRechargeRefundDB(t)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusProcessing,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
		UpstreamUUID:  strPtr("UP-INFLIGHT"),
	})
	// 模拟已被本地认领、尚待渠道办理的在途退款标记。
	inFlightNo := "RGP-RFD-INFLIGHT-001"
	if err := db.Model(&gptdomain.Receipt{}).Where("id = ?", receipt.ID).
		Update("refund_request_no", inFlightNo).Error; err != nil {
		t.Fatalf("seed in-flight marker failed: %v", err)
	}

	rechargeStore := gptgormstore.New(db, testRechargeRefundSecret)
	ok, err := rechargeStore.Settle(task.ID, task.Version, task.AttemptNo, gptcontract.Result{
		UpstreamUUID:     "UP-INFLIGHT",
		Status:           gptcontract.MerchantStatusSuccess,
		PaymentConfirmed: true,
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("settle returned error: %v", err)
	}
	if ok {
		t.Fatal("settle must be rejected while refund in flight")
	}
}

// 通用手工退款、退钱包绕行对充值专用订单一律拒绝。
func TestRechargeRefundGenericPathsRejected(t *testing.T) {
	svc, db := setupOrderRefundServiceTest(t)
	now := time.Now().UTC().Truncate(time.Second)
	order := &orderdomain.Order{
		OrderNo:          "RGP-GENERIC-001",
		BizType:          constants.FulfillmentTypeGPTRecharge,
		Status:           constants.OrderStatusPaid,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		RefundedAmount:   money.FromDecimal(decimal.Zero),
		PaidAt:           &now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create recharge order failed: %v", err)
	}

	amount := money.FromDecimal(decimal.NewFromInt(100))
	if _, _, err := svc.AdminManualRefund(AdminManualRefundInput{OrderID: order.ID, Amount: amount}); !errors.Is(err, ErrOrderStatusInvalid) {
		t.Fatalf("generic manual refund must be rejected, got %v", err)
	}
	if _, _, _, err := svc.AdminRefundToWallet(AdminRefundToWalletInput{OrderID: order.ID, Amount: amount}); !errors.Is(err, ErrOrderStatusInvalid) {
		t.Fatalf("wallet refund must be rejected, got %v", err)
	}
}

// 事后修改手续费记账对充值专用订单一律拒绝（绕行拦截）。
func TestRechargeRefundFeeUpdateRejected(t *testing.T) {
	svc, db := setupOrderRefundServiceTest(t)
	now := time.Now().UTC().Truncate(time.Second)
	order := &orderdomain.Order{
		OrderNo:          "RGP-FEE-001",
		BizType:          constants.FulfillmentTypeGPTRecharge,
		Status:           constants.OrderStatusPaid,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		RefundedAmount:   money.FromDecimal(decimal.Zero),
		PaidAt:           &now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create recharge order failed: %v", err)
	}
	record := &orderdomain.OrderRefundRecord{
		OrderID:   order.ID,
		Type:      constants.OrderRefundTypeManual,
		Amount:    money.FromDecimal(decimal.NewFromInt(100)),
		Currency:  "CNY",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(record).Error; err != nil {
		t.Fatalf("create refund record failed: %v", err)
	}
	if _, err := svc.UpdatePaymentFeeRefunded(UpdatePaymentFeeRefundedInput{
		RefundRecordID:     record.ID,
		PaymentFeeRefunded: true,
	}); !errors.Is(err, ErrOrderStatusInvalid) {
		t.Fatalf("fee update on recharge order must be rejected, got %v", err)
	}
}

// 冻结任务（人工复核 / 渠道冲正）即使状态可达也不得进入退款：准入与退款迁移 CAS
// 均带 frozen_reason 条件；拒绝后任务状态 / 冻结原因 / 收款行 / 收款行归属保持不变。
func TestRechargeRefundFrozenTaskRefundBlocked(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	task.FrozenReason = "manual_review"
	if err := db.Save(task).Error; err != nil {
		t.Fatalf("freeze task failed: %v", err)
	}

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
		t.Fatalf("BeginRefund err = %v, want ErrRefundNotEligible", err)
	}

	refreshedTask := loadTask(t, db, task.ID)
	if refreshedTask.FrozenReason == "" || refreshedTask.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("task status=%q frozen=%q, want awaiting_auth frozen", refreshedTask.Status, refreshedTask.FrozenReason)
	}
	refreshedReceipt := loadReceipt(t, db, receipt.ID)
	if refreshedReceipt.RefundRequestNo != nil || refreshedReceipt.Disposition != gptdomain.ReceiptDispositionAttributed {
		t.Fatalf("receipt disposition=%q refundNo=%v, want attributed without refund request", refreshedReceipt.Disposition, refreshedReceipt.RefundRequestNo)
	}
}

// 累计超退口径：该收款行对应父单已退 + 其他在途退款 + 本次申请 ≤ 实收。
// 已退 + 在途 > 实收 → 拒；已退 = 实收 → 拒再退。不新增迁移，已退取退款账本记录，
// 在途取同父单其他未释放收款行。
func TestRechargeRefundCumulativeCapBlocksSecond(t *testing.T) {
	t.Run("refunded_plus_inflight_exceeds_received", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		parent, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		now := time.Now().UTC().Truncate(time.Second)
		// 已退本金 80 + 渠道手续费 2。
		if err := db.Create(&orderdomain.OrderRefundRecord{
			OrderID:                  parent.ID,
			Type:                     constants.OrderRefundTypeRecharge,
			Amount:                   money.FromDecimal(decimal.NewFromInt(80)),
			PaymentFeeRefunded:       true,
			PaymentFeeRefundedAmount: money.FromDecimal(decimal.NewFromInt(2)),
			Currency:                 "CNY",
			CreatedAt:                now,
			UpdatedAt:                now,
		}).Error; err != nil {
			t.Fatalf("create refund record failed: %v", err)
		}
		// 同父单另一笔在途退款收款行（20）。
		inFlightNo := "RGP-RFD-OTHER"
		if err := db.Create(&gptdomain.Receipt{
			Provider:        constants.PaymentProviderEpay,
			MerchantAccount: "merchant-001",
			ChannelTradeNo:  "RGP-TRADE-002",
			GatewayOrderNo:  "RGP-GW-002",
			OrderID:         &parent.ID,
			Amount:          money.FromDecimal(decimal.NewFromInt(20)),
			Currency:        "CNY",
			Disposition:     gptdomain.ReceiptDispositionAttributed,
			RefundRequestNo: &inFlightNo,
			CreatedAt:       now,
			UpdatedAt:       now,
		}).Error; err != nil {
			t.Fatalf("create in-flight receipt failed: %v", err)
		}

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
			t.Fatalf("BeginRefund err = %v, want ErrRefundNotEligible (82 + 20 + 100 > 100)", err)
		}
	})

	t.Run("refunded_equal_received_blocks_second_refund", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		parent, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		now := time.Now().UTC().Truncate(time.Second)
		if err := db.Create(&orderdomain.OrderRefundRecord{
			OrderID:   parent.ID,
			Type:      constants.OrderRefundTypeRecharge,
			Amount:    money.FromDecimal(decimal.NewFromInt(100)),
			Currency:  "CNY",
			CreatedAt: now,
			UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("create refund record failed: %v", err)
		}

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
			t.Fatalf("BeginRefund err = %v, want ErrRefundNotEligible (100 + 100 > 100)", err)
		}
	})
}

// 在途退款中的收款行收到渠道冲正：拒绝冲正，收款行 disposition / 退款号 / 任务状态与冻结原因
// 全部保持不变，退款与冲正互不抢占（设计 §4 互斥）。
func TestRechargeRefundReversalRejectsInFlightReceipt(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}

	before := loadReceipt(t, db, receipt.ID)
	beforeTask := loadTask(t, db, task.ID)
	if before.RefundRequestNo == nil {
		t.Fatal("receipt must carry in-flight refund request no")
	}

	proof := gptcontract.RefundProof{
		RefundRequestNo: strValue(before.RefundRequestNo),
		OperatorID:      7,
		OriginalTradeNo: before.ChannelTradeNo,
		Amount:          money.FromDecimal(decimal.NewFromInt(100)),
		Currency:        before.Currency,
		VerifiedAt:      time.Now().UTC().Truncate(time.Second),
		EvidenceRef:     "渠道对账冲正记录(脱敏):RGP-TRADE-001",
		ChannelRefundNo: strPtr("RF-REV-INFLIGHT"),
	}
	if err := fx.svc.RecordReversal(receipt.ID, 7, proof); err == nil {
		t.Fatal("reversal on in-flight refund receipt must be rejected")
	}

	after := loadReceipt(t, db, receipt.ID)
	if after.Disposition != gptdomain.ReceiptDispositionAttributed {
		t.Fatalf("receipt disposition=%s, want attributed", after.Disposition)
	}
	if after.RefundRequestNo == nil || *after.RefundRequestNo != *before.RefundRequestNo {
		t.Fatalf("refund request no changed: before=%v after=%v", before.RefundRequestNo, after.RefundRequestNo)
	}
	if after.ChannelRefundNo != nil {
		t.Fatalf("channel refund no must not be overwritten: %+v", after.ChannelRefundNo)
	}
	afterTask := loadTask(t, db, task.ID)
	if afterTask.Status != beforeTask.Status || afterTask.FrozenReason != beforeTask.FrozenReason {
		t.Fatalf("task changed: status %s->%s frozen %q->%q", beforeTask.Status, afterTask.Status, beforeTask.FrozenReason, afterTask.FrozenReason)
	}
}

// 已 reversed 的收款行再走确认退款：拒绝，处置与退款号保持不变，不得无条件整行翻转成 refunded。
func TestRechargeRefundConfirmRejectsReversedReceipt(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	inFlightNo := "RGP-RFD-REVERSED"
	if err := db.Model(&gptdomain.Receipt{}).Where("id = ?", receipt.ID).
		Updates(map[string]any{
			"disposition":       gptcontract.ReceiptDispositionReversed,
			"refund_request_no": inFlightNo,
		}).Error; err != nil {
		t.Fatalf("seed reversed receipt failed: %v", err)
	}

	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-CONFIRM-1")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); !errors.Is(err, gptcontract.ErrRefundNotPending) {
		t.Fatalf("confirm on reversed receipt err=%v, want ErrRefundNotPending", err)
	}

	after := loadReceipt(t, db, receipt.ID)
	if after.Disposition != gptcontract.ReceiptDispositionReversed {
		t.Fatalf("receipt disposition=%s, want reversed", after.Disposition)
	}
	if after.RefundRequestNo == nil || *after.RefundRequestNo != inFlightNo {
		t.Fatalf("refund request no changed: %+v", after.RefundRequestNo)
	}
}

// seedRechargeHold 在子单上造一条订单项与一张充值内部卡，复现建单时的预占形态。
func seedRechargeHold(t *testing.T, db *gorm.DB, childID uint, status string) *cardsecretdomain.Secret {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	item := &orderdomain.OrderItem{
		OrderID:         childID,
		ProductID:       11,
		SKUID:           22,
		TitleJSON:       jsonmap.JSON{"zh-CN": "ChatGPT Plus 充值"},
		Quantity:        1,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(item).Error; err != nil {
		t.Fatalf("create order item failed: %v", err)
	}
	orderID := childID
	card := &cardsecretdomain.Secret{
		ProductID:  11,
		SKUID:      22,
		Secret:     "internal-card-ciphertext",
		Status:     status,
		OrderID:    &orderID,
		ReservedAt: &now,
		Purpose:    cardsecretdomain.PurposeRecharge,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := db.Create(card).Error; err != nil {
		t.Fatalf("create reserved card failed: %v", err)
	}
	return card
}

// TestRechargeRefundReleasesUnusedHold 锁定设计 §4「退款完成且确认未耗卡才允许回池」：
// 退款落账后预留卡必须回池，已核销卡与已交付订单的占用一律不动（绝不误放已耗卡）。
func TestRechargeRefundReleasesUnusedHold(t *testing.T) {
	t.Run("reserved_hold_returns_to_pool", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-POOL-1")
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		var after cardsecretdomain.Secret
		if err := db.First(&after, card.ID).Error; err != nil {
			t.Fatalf("reload card failed: %v", err)
		}
		if after.Status != cardsecretdomain.StatusAvailable {
			t.Fatalf("card status=%s, want available（退款确认后未耗卡应回池）", after.Status)
		}
		if after.OrderID != nil || after.ReservedAt != nil {
			t.Fatalf("card hold not cleared: order_id=%v reserved_at=%v", after.OrderID, after.ReservedAt)
		}
	})

	t.Run("used_card_never_released", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusUsed)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-POOL-2")
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		var after cardsecretdomain.Secret
		if err := db.First(&after, card.ID).Error; err != nil {
			t.Fatalf("reload card failed: %v", err)
		}
		if after.Status != cardsecretdomain.StatusUsed {
			t.Fatalf("card status=%s, want used（已核销卡禁止回池）", after.Status)
		}
		if after.OrderID == nil || *after.OrderID != task.ChildOrderID {
			t.Fatalf("used card hold changed: %+v", after.OrderID)
		}
	})

	t.Run("delivered_order_hold_kept", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)
		now := time.Now().UTC().Truncate(time.Second)
		delivery := &fulfillmentdomain.Fulfillment{
			OrderID:     task.ChildOrderID,
			Type:        constants.FulfillmentTypeGPTRecharge,
			Status:      constants.FulfillmentStatusDelivered,
			Payload:     "上游订阅已确认（订单 uuid-test）",
			DeliveredAt: &now,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := db.Create(delivery).Error; err != nil {
			t.Fatalf("create fulfillment failed: %v", err)
		}

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-POOL-3")
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		var after cardsecretdomain.Secret
		if err := db.First(&after, card.ID).Error; err != nil {
			t.Fatalf("reload card failed: %v", err)
		}
		if after.Status != cardsecretdomain.StatusReserved {
			t.Fatalf("card status=%s, want reserved（已有交付事实时不得释放）", after.Status)
		}
	})
}

func TestReviewRefund(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(102),
		FeeAmount:     decimal.NewFromInt(2),
		FeePolicy:     constants.PaymentFeePolicyCustomerSurcharge,
		ReceiptAmount: decimal.NewFromInt(99),
		Disposition:   gptdomain.ReceiptDispositionException,
		ExceptionCode: constants.PaymentExceptionRechargeDuplicate,
	})

	if err := db.Model(receipt).Update("fulfillment_order_id", nil).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin exception refund failed: %v", err)
	}
}
func TestReviewRefundRestore(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusQueued,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
		GrantRef:      "",
	})

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "")
	proof.ChannelTerminated = true
	proof.TerminationRef = "epay终止单号(脱敏):RGP-TERM-001"
	if err := fx.svc.ResolveUnpaidRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("resolve unpaid refund failed: %v", err)
	}
	refreshedTask := loadTask(t, db, task.ID)
	if refreshedTask.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("task status=%s, want awaiting_auth", refreshedTask.Status)
	}

	r, err := gptgormstore.New(db, testRechargeRefundSecret).GetAttributedReceipt(*receipt.OrderID)
	if err != nil || r == nil {
		t.Errorf("task=%s but attributed receipt missing, err=%v", refreshedTask.Status, err)
	}
}
func TestReviewPartialReversal(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{TaskStatus: gptdomain.StatusQueued, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	proof := refundProofFor(receipt, 7, decimal.NewFromInt(20), "REV-1")
	err := fx.svc.RecordReversal(receipt.ID, 7, proof)
	after := loadTask(t, db, task.ID)
	if after.Status == gptdomain.StatusQueued && after.FrozenReason == "" && loadReceipt(t, db, receipt.ID).Disposition == gptdomain.ReceiptDispositionAttributed {
		t.Errorf("partial reversal unblocked: status=%s err=%v", after.Status, err)
	}
}
func TestReviewRefundIdentity(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{Disposition: gptdomain.ReceiptDispositionException, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	if err := db.Model(receipt).Update("fulfillment_order_id", nil).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatal(err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "REF-A")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
		t.Fatal(err)
	}
	proof.ChannelRefundNo = strPtr("REF-B")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err == nil {
		t.Error("accepted inconsistent refund number on replay")
	}
}

// 明确失败冻结任务：无裁决 / 普通备注一律拒绝认领；有效裁决经专用 CAS 认领后转 refund_pending，
// 本次失败冻结清除（审计事件保留）。
func TestRechargeRefundFrozenTaskRequiresValidDecision(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusManualReview,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	now := time.Now().UTC().Truncate(time.Second)
	if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
		Updates(map[string]any{"frozen_reason": "failure_business_rejected", "reason": "failure_business_rejected"}).Error; err != nil {
		t.Fatalf("freeze seed failed: %v", err)
	}
	store := gptgormstore.New(db, testRechargeRefundSecret)

	// 无裁决：拒绝认领，不产生 refund_pending。
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
		t.Fatalf("无裁决 BeginRefund err=%v, want NotEligible", err)
	}
	// 普通复核备注（admin_review）不授予退款资格。
	if ok, err := store.RecordAdminReview(task.ID, "manual note", "ev-note", "admin:7", now); err != nil || !ok {
		t.Fatalf("record admin review: ok=%v err=%v", ok, err)
	}
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
		t.Fatalf("普通备注后 BeginRefund err=%v, want NotEligible", err)
	}

	// 登记有效裁决后认领成功。
	fresh := loadTask(t, db, task.ID)
	if ok, err := store.RecordRefundDecision(fresh, receipt.ID, "ev-decision", "admin:7", now); err != nil || !ok {
		t.Fatalf("record decision: ok=%v err=%v", ok, err)
	}
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("有效裁决后 BeginRefund failed: %v", err)
	}
	claimed := loadTask(t, db, task.ID)
	if claimed.Status != gptdomain.StatusRefundPending {
		t.Fatalf("status=%s, want refund_pending", claimed.Status)
	}
	if claimed.FrozenReason != "" {
		t.Fatalf("认领后本次失败冻结必须清除: %q", claimed.FrozenReason)
	}
}

// 裁决后发生新的冻结冲突 / 版本推进：旧裁决失效，认领必须拒绝。
func TestRechargeRefundRejectsStaleDecisionAfterConflict(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		TaskStatus:    gptdomain.StatusManualReview,
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	now := time.Now().UTC().Truncate(time.Second)
	if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
		Updates(map[string]any{"frozen_reason": "failure_business_rejected", "reason": "failure_business_rejected"}).Error; err != nil {
		t.Fatalf("freeze seed failed: %v", err)
	}
	store := gptgormstore.New(db, testRechargeRefundSecret)
	fresh := loadTask(t, db, task.ID)
	if ok, err := store.RecordRefundDecision(fresh, receipt.ID, "ev-decision", "admin:7", now); err != nil || !ok {
		t.Fatalf("record decision: ok=%v err=%v", ok, err)
	}

	// 后到的收款行冲突冻结：版本推进、冻结原因变更（FreezeTask 语义），旧裁决随之失效。
	if err := db.Model(&gptdomain.Task{}).Where("id = ? AND version = ?", task.ID, fresh.Version).
		Updates(map[string]any{"version": fresh.Version + 1, "frozen_reason": gptcontract.FreezeReasonReceiptConflict, "reason": gptcontract.FreezeReasonReceiptConflict}).Error; err != nil {
		t.Fatalf("conflict seed failed: %v", err)
	}
	if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
		t.Fatalf("失效裁决 BeginRefund err=%v, want NotEligible", err)
	}
}

// 非白名单冻结一律不得凭裁决退款：未知结果、归属待核、结果冲突、卡密不符、渠道冲正等冻结，
// 仓储复校直接拒绝登记裁决，认领亦拒绝；任务状态 / 版本 / 代次不变、不产生裁决事件、收款行
// 不被半认领。
func TestRechargeRefundRejectsIneligibleFrozenReason(t *testing.T) {
	ineligible := []string{
		"upstream_unknown",
		"submit_attribution_mismatch",
		"result_conflict",
		"card_key_mismatch",
		"channel_reversal",
	}
	for _, reason := range ineligible {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			TaskStatus:    gptdomain.StatusManualReview,
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Updates(map[string]any{"frozen_reason": reason, "reason": reason}).Error; err != nil {
			t.Fatalf("seed %s failed: %v", reason, err)
		}
		store := gptgormstore.New(db, testRechargeRefundSecret)
		fresh := loadTask(t, db, task.ID)
		now := time.Now().UTC().Truncate(time.Second)

		// 仓储复校拒绝登记裁决。
		if ok, err := store.RecordRefundDecision(fresh, receipt.ID, "ev-decision", "admin:7", now); err != nil || ok {
			t.Fatalf("%s: record decision ok=%v err=%v, want rejected", reason, ok, err)
		}
		// 认领仍被拒，任务不进入 refund_pending。
		if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
			t.Fatalf("%s: BeginRefund err=%v, want NotEligible", reason, err)
		}
		after := loadTask(t, db, task.ID)
		if after.Status != gptdomain.StatusManualReview || after.FrozenReason != reason ||
			after.Version != fresh.Version || after.AttemptNo != fresh.AttemptNo {
			t.Fatalf("%s: task changed: %+v", reason, after)
		}
		var verdictCount int64
		db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", task.ID, "refund_decision").Count(&verdictCount)
		if verdictCount != 0 {
			t.Fatalf("%s: verdict events=%d, want 0", reason, verdictCount)
		}
		claimed := loadReceipt(t, db, receipt.ID)
		if claimed.Disposition != gptdomain.ReceiptDispositionAttributed {
			t.Fatalf("%s: receipt disposition=%s, want attributed", reason, claimed.Disposition)
		}
	}
}

// TestRechargeRefundBlocksAfterReceiptConflict B02：已有未解决的实收冲突 / 冲正事实时，
// 不得再登记有效退款裁决，也不得认领。FreezeTask 保留首因用于审计，阻断必须依据收款行
// 冲突事实与冻结事件独立判定，不能只看首个冻结原因是否在白名单。
func TestRechargeRefundBlocksAfterReceiptConflict(t *testing.T) {
	t.Run("decision_after_conflict_rejected", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			TaskStatus:    gptdomain.StatusManualReview,
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		now := time.Now().UTC().Truncate(time.Second)
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Updates(map[string]any{"frozen_reason": "failure_business_rejected", "reason": "failure_business_rejected"}).Error; err != nil {
			t.Fatalf("freeze seed failed: %v", err)
		}
		store := gptgormstore.New(db, testRechargeRefundSecret)

		// 后到的收款行冲突：真实 FreezeTask，版本递增、首因保留。
		pre := loadTask(t, db, task.ID)
		frozen, err := store.FreezeTask(pre, gptcontract.FreezeReasonReceiptConflict, receipt.ChannelTradeNo, now)
		if err != nil || !frozen {
			t.Fatalf("freeze conflict: frozen=%v err=%v", frozen, err)
		}
		conflictTask := loadTask(t, db, task.ID)
		if conflictTask.FrozenReason != "failure_business_rejected" {
			t.Fatalf("keep-first reason = %q, want failure_business_rejected", conflictTask.FrozenReason)
		}

		// 冲突后快照登记裁决：必须拒绝，不写裁决事件。
		if ok, err := store.RecordRefundDecision(conflictTask, receipt.ID, "ev-decision", "admin:7", now); err != nil || ok {
			t.Fatalf("conflict decision ok=%v err=%v, want rejected", ok, err)
		}
		var verdictCount int64
		db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", task.ID, "refund_decision").Count(&verdictCount)
		if verdictCount != 0 {
			t.Fatalf("verdict events=%d, want 0", verdictCount)
		}
		// 认领同样被拒：无在途号、任务不迁移、版本不变。
		if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
			t.Fatalf("BeginRefund err=%v, want NotEligible", err)
		}
		after := loadTask(t, db, task.ID)
		if after.Status != gptdomain.StatusManualReview || after.Version != conflictTask.Version {
			t.Fatalf("task changed: %+v", after)
		}
		claimed := loadReceipt(t, db, receipt.ID)
		if claimed.RefundRequestNo != nil {
			t.Fatalf("receipt must not be half-claimed: %+v", claimed)
		}
	})

	t.Run("stale_snapshot_decision_rejected", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			TaskStatus:    gptdomain.StatusManualReview,
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		now := time.Now().UTC().Truncate(time.Second)
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Updates(map[string]any{"frozen_reason": "failure_business_rejected", "reason": "failure_business_rejected"}).Error; err != nil {
			t.Fatalf("freeze seed failed: %v", err)
		}
		store := gptgormstore.New(db, testRechargeRefundSecret)

		// 冲突前快照：随后 FreezeTask 推进版本，登记仍持旧快照必须按预期版本拒绝。
		stale := loadTask(t, db, task.ID)
		frozen, err := store.FreezeTask(stale, gptcontract.FreezeReasonReceiptConflict, receipt.ChannelTradeNo, now)
		if err != nil || !frozen {
			t.Fatalf("freeze conflict: frozen=%v err=%v", frozen, err)
		}
		if ok, err := store.RecordRefundDecision(stale, receipt.ID, "ev-decision", "admin:7", now); err != nil || ok {
			t.Fatalf("stale snapshot decision ok=%v err=%v, want rejected", ok, err)
		}
		var verdictCount int64
		db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", task.ID, "refund_decision").Count(&verdictCount)
		if verdictCount != 0 {
			t.Fatalf("verdict events=%d, want 0", verdictCount)
		}
		if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
			t.Fatalf("BeginRefund err=%v, want NotEligible", err)
		}
	})

	t.Run("decision_then_conflict_claim_rejected", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			TaskStatus:    gptdomain.StatusManualReview,
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		now := time.Now().UTC().Truncate(time.Second)
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Updates(map[string]any{"frozen_reason": "failure_business_rejected", "reason": "failure_business_rejected"}).Error; err != nil {
			t.Fatalf("freeze seed failed: %v", err)
		}
		store := gptgormstore.New(db, testRechargeRefundSecret)
		pristine := loadTask(t, db, task.ID)
		if ok, err := store.RecordRefundDecision(pristine, receipt.ID, "ev-decision", "admin:7", now); err != nil || !ok {
			t.Fatalf("pristine decision ok=%v err=%v", ok, err)
		}

		// 裁决后到的收款行冲突：旧裁决失效，认领必须拒绝。
		frozen, err := store.FreezeTask(pristine, gptcontract.FreezeReasonReceiptConflict, receipt.ChannelTradeNo, now)
		if err != nil || !frozen {
			t.Fatalf("freeze conflict: frozen=%v err=%v", frozen, err)
		}
		if _, err := fx.svc.BeginRefund(receipt.ID, 7); !errors.Is(err, gptcontract.ErrRefundNotEligible) {
			t.Fatalf("stale decision BeginRefund err=%v, want NotEligible", err)
		}
		after := loadTask(t, db, task.ID)
		if after.Status != gptdomain.StatusManualReview {
			t.Fatalf("task must stay manual_review: %+v", after)
		}
		claimed := loadReceipt(t, db, receipt.ID)
		if claimed.RefundRequestNo != nil {
			t.Fatalf("receipt must not be half-claimed: %+v", claimed)
		}
	})
}

// 隔离卡不回池：退款落账后保持原预占与隔离标记，不 FinishRecharge、不核销。
func TestRechargeRefundKeepsQuarantinedHold(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)
	now := time.Now().UTC().Truncate(time.Second)
	if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", card.ID).
		Update("quarantined_at", now).Error; err != nil {
		t.Fatalf("quarantine seed failed: %v", err)
	}

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-QUAR-1")
	if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("confirm refund failed: %v", err)
	}

	var after cardsecretdomain.Secret
	if err := db.First(&after, card.ID).Error; err != nil {
		t.Fatalf("reload card failed: %v", err)
	}
	if after.Status != cardsecretdomain.StatusReserved {
		t.Fatalf("隔离卡状态=%s, 必须保持 reserved", after.Status)
	}
	if after.QuarantinedAt == nil {
		t.Fatalf("隔离标记必须保留")
	}
	if after.OrderID == nil || *after.OrderID != task.ChildOrderID {
		t.Fatalf("隔离卡占用必须保留: order_id=%v", after.OrderID)
	}
}

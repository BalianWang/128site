package gptrecharge

// 缺陷 18 验收：ZPay 只有一个成功状态。
//
// ZPay 文档（第 237/505 行）:"trade_status 支付状态 String 只有 TRADE_SUCCESS 是成功"。
// V1 通用易支付语义里的 TRADE_FINISHED 属于支付宝原生状态，套到 ZPay 上会把
// "非契约成功"当成已付款，直接触发实收归属与充值单履约。
//
// 规则：
//   - TRADE_SUCCESS  → 归属实收（唯一成功路径）；
//   - TRADE_FINISHED → 签名通过、渠道自称完成，但不能入账：落待核证据行交财务核对；
//   - 其他状态（TRADE_CLOSED / WAIT_BUYER_PAY）→ 无效证据，直接拒绝且不留待核行。

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/dujiao-next/internal/constants"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
)

func seedStatusScenario(t *testing.T) (*Service, *gorm.DB, uint, uint) {
	t.Helper()
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{
		ProviderType: constants.PaymentProviderEpay,
		ChannelType:  constants.PaymentChannelTypeAlipay,
		Active:       true,
	})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{
		BizType:   constants.FulfillmentTypeGPTRecharge,
		Version:   0,
		ExpiresAt: time.Now().Add(time.Hour),
		ProductID: 1,
	})
	attemptID := seedRechargeAttempt(t, db, orderID, channelID, "RGP-STATUS", constants.PaymentStatusInitiated, nil)
	return newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil), db, attemptID, orderID
}

func callbackEvidenceWithStatus(tradeNo, gatewayNo, status string) paymentcontract.EpayEvidence {
	evidence := receiptEvidence(tradeNo, gatewayNo, "100.00",
		paymentcontract.EpayEvidenceSourceCallback, paymentcontract.EpayProofCallbackMD5Signed)
	evidence.Status = status
	return evidence
}

// TestReviewRechargeTradeStatusContract TRADE_FINISHED 不得被当成成功入账。
func TestReviewRechargeTradeStatusContract(t *testing.T) {
	svc, db, attemptID, orderID := seedStatusScenario(t)
	task := loadTestTaskByParent(t, db, orderID)
	seededTaskStatus := task.Status

	evidence := callbackEvidenceWithStatus("T-FIN", "RGP-STATUS", constants.AlipayTradeStatusFinished)
	_, err := svc.ApplyRechargeReceipt(context.Background(), evidence)
	if err == nil {
		t.Fatal("TRADE_FINISHED accepted as successful receipt")
	}
	if !errors.Is(err, ErrRechargeTradeStatusUnexpected) {
		t.Fatalf("err=%v, want ErrRechargeTradeStatusUnexpected", err)
	}
	if !errors.Is(err, paymentcontract.ErrRechargeEvidencePending) {
		t.Fatalf("err=%v, want ErrRechargeEvidencePending (money must stay visible)", err)
	}

	// 支付尝试绝不能被标记成功；订单不得变更；不得产生 attributed 收款行与任务。
	assertPaymentStatus(t, db, attemptID, constants.PaymentStatusInitiated)
	assertReceiptDisposition(t, db, "T-FIN", gptdomain.ReceiptDispositionPendingEvidence)
	receipt := loadTestReceipt(t, db, "T-FIN")
	if receipt == nil {
		t.Fatal("pending evidence receipt missing")
	}
	if receipt.AuditReason != "unexpected_trade_status" {
		t.Fatalf("audit reason=%q, want unexpected_trade_status", receipt.AuditReason)
	}
	if receipt.PaymentID != nil || receipt.OrderID != nil {
		t.Fatalf("pending evidence must not bind payment/order: payment_id=%v order_id=%v",
			receipt.PaymentID, receipt.OrderID)
	}
	var receipts int64
	if err := db.Model(&gptdomain.Receipt{}).
		Where("disposition = ?", gptdomain.ReceiptDispositionAttributed).Count(&receipts).Error; err != nil {
		t.Fatalf("count attributed receipts failed: %v", err)
	}
	if receipts != 0 {
		t.Fatalf("attributed receipts=%d, want 0", receipts)
	}
	untouched := loadTestTaskByParent(t, db, orderID)
	if untouched.Status != seededTaskStatus {
		t.Fatalf("task status=%s, want untouched %s", untouched.Status, seededTaskStatus)
	}
}

// TestReviewRechargeTradeStatusFinishedPendingOnce 重复的 TRADE_FINISHED 通知
// 只落一条待核证据行（指纹去重），也不得把支付尝试拉成成功。
func TestReviewRechargeTradeStatusFinishedPendingOnce(t *testing.T) {
	svc, db, attemptID, _ := seedStatusScenario(t)

	for i := 0; i < 2; i++ {
		evidence := callbackEvidenceWithStatus("T-FIN2", "RGP-STATUS", constants.AlipayTradeStatusFinished)
		if _, err := svc.ApplyRechargeReceipt(context.Background(), evidence); !errors.Is(err, paymentcontract.ErrRechargeEvidencePending) {
			t.Fatalf("attempt %d err=%v, want pending evidence", i, err)
		}
	}
	var rows int64
	if err := db.Model(&gptdomain.Receipt{}).
		Where("channel_trade_no = ?", "T-FIN2").Count(&rows).Error; err != nil {
		t.Fatalf("count receipts failed: %v", err)
	}
	if rows != 1 {
		t.Fatalf("pending evidence rows=%d, want 1", rows)
	}
	assertPaymentStatus(t, db, attemptID, constants.PaymentStatusInitiated)
}

// TestReviewRechargeTradeStatusNonCompletedRejected 未付款 / 已关闭状态属无效证据：
// 直接拒绝，不落待核行，不给财务制造噪声。
func TestReviewRechargeTradeStatusNonCompletedRejected(t *testing.T) {
	for _, status := range []string{"TRADE_CLOSED", "WAIT_BUYER_PAY", ""} {
		svc, db, attemptID, _ := seedStatusScenario(t)
		evidence := callbackEvidenceWithStatus("T-NC", "RGP-STATUS", status)
		_, err := svc.ApplyRechargeReceipt(context.Background(), evidence)
		if err == nil {
			t.Fatalf("status %q accepted", status)
		}
		if errors.Is(err, paymentcontract.ErrRechargeEvidencePending) {
			t.Fatalf("status %q must not register pending evidence: %v", status, err)
		}
		want := ErrRechargeTradeStatusUnexpected
		if status == "" {
			// 缺字段走通用字段校验，与"状态值不属于契约"区分开。
			want = ErrRechargeReceiptInvalid
		}
		if !errors.Is(err, want) {
			t.Fatalf("status %q err=%v, want %v", status, err, want)
		}
		var rows int64
		if err := db.Model(&gptdomain.Receipt{}).
			Where("channel_trade_no = ?", "T-NC").Count(&rows).Error; err != nil {
			t.Fatalf("count receipts failed: %v", err)
		}
		if rows != 0 {
			t.Fatalf("status %q produced %d receipts, want 0", status, rows)
		}
		assertPaymentStatus(t, db, attemptID, constants.PaymentStatusInitiated)
	}
}

// TestReviewRechargeTradeStatusSuccessStillAttributed 回归：唯一契约成功值仍正常归属。
func TestReviewRechargeTradeStatusSuccessStillAttributed(t *testing.T) {
	svc, db, attemptID, orderID := seedStatusScenario(t)
	evidence := callbackEvidenceWithStatus("T-OK", "RGP-STATUS", constants.EpayTradeStatusSuccess)
	if _, err := svc.ApplyRechargeReceipt(context.Background(), evidence); err != nil {
		t.Fatalf("TRADE_SUCCESS rejected: %v", err)
	}
	assertReceiptAttributed(t, db, attemptID, orderID, "T-OK")
	assertPaymentStatus(t, db, attemptID, constants.PaymentStatusSuccess)
}

package refund_test

// 缺陷 16（R9）验收：退款经办人与凭证必须可完整追溯。
//
// 三条不变量：
//  1. 认领即留痕——异常款没有任务事件，认领人 / 认领时间只能落在收款行上；
//  2. 确认与解冻都要落核验时间、核验人、脱敏回执引用（解冻另加终止依据）；
//  3. ZPay 未提供退款幂等请求号，重复确认必须复核同一渠道退款号，且只允许原核验人重放。
//
// 进程重启用"同一 DB 上重建 store + service"模拟：所有事实必须来自数据库，不能依赖内存。

import (
	"testing"

	"gorm.io/gorm"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/shopspring/decimal"
)

// restartRechargeRefundFixture 在同一 DB 上重建 store 与服务，模拟进程重启后的首次操作。
func restartRechargeRefundFixture(t *testing.T, db *gorm.DB) *rechargeRefundFixture {
	t.Helper()
	return newRechargeRefundFixture(t, db)
}

func seedExceptionReceipt(t *testing.T, db *gorm.DB) *gptdomain.Receipt {
	t.Helper()
	_, receipt, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
		Disposition:   gptdomain.ReceiptDispositionException,
		ExceptionCode: "duplicate_paid",
		PaymentAmount: decimal.NewFromInt(100),
		ReceiptAmount: decimal.NewFromInt(100),
	})
	if err := db.Model(receipt).Update("fulfillment_order_id", nil).Error; err != nil {
		t.Fatalf("detach fulfillment failed: %v", err)
	}
	return receipt
}

// TestRefundClaimPersistsOperatorTrace 认领必须在收款行上留经办人与时间，
// 异常款也一样——它的认领路径没有任务事件可写。
func TestRefundClaimPersistsOperatorTrace(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	receipt := seedExceptionReceipt(t, db)

	requestNo, err := fx.svc.BeginRefund(receipt.ID, 7)
	if err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	if requestNo == "" {
		t.Fatal("empty refund request number")
	}

	// 重启后从库读取：认领事实只能持久化在收款行上。
	after := loadReceipt(t, restartRechargeRefundFixture(t, db).db, receipt.ID)
	if after.RefundOperatorID == nil || *after.RefundOperatorID != 7 {
		t.Fatalf("refund operator=%v, want 7", after.RefundOperatorID)
	}
	if after.RefundClaimedAt == nil {
		t.Fatal("refund claimed_at not persisted")
	}
	if after.RefundVerifiedAt != nil || after.RefundVerifiedBy != nil || after.RefundEvidenceRef != "" {
		t.Fatalf("claim must not record verification trace: verified_at=%v by=%v evidence=%q",
			after.RefundVerifiedAt, after.RefundVerifiedBy, after.RefundEvidenceRef)
	}
}

// TestRefundConfirmPersistsVerificationTraceAcrossRestart 两名财务交叉操作：
// A（7）认领、B（8）核验落账；重启后仍能复核，且换号 / 换人重放一律拒绝。
func TestRefundConfirmPersistsVerificationTraceAcrossRestart(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	receipt := seedExceptionReceipt(t, db)

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}

	// 进程重启：新 store / 新 service，只靠库里的事实继续。
	restarted := restartRechargeRefundFixture(t, db)
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 8, decimal.NewFromInt(100), "REF-A")
	if err := restarted.svc.ConfirmRefund(receipt.ID, 8, proof); err != nil {
		t.Fatalf("confirm refund failed: %v", err)
	}

	after := loadReceipt(t, db, receipt.ID)
	if after.Disposition != gptcontract.ReceiptDispositionRefunded {
		t.Fatalf("disposition=%s, want refunded", after.Disposition)
	}
	if after.RefundVerifiedAt == nil || !after.RefundVerifiedAt.Equal(proof.VerifiedAt) {
		t.Fatalf("refund verified_at=%v, want %v", after.RefundVerifiedAt, proof.VerifiedAt)
	}
	if after.RefundVerifiedBy == nil || *after.RefundVerifiedBy != 8 {
		t.Fatalf("refund verified_by=%v, want 8", after.RefundVerifiedBy)
	}
	if after.RefundOperatorID == nil || *after.RefundOperatorID != 7 {
		t.Fatalf("refund claim operator=%v, want 7 (must not be overwritten by verifier)", after.RefundOperatorID)
	}
	if after.RefundEvidenceRef != proof.EvidenceRef {
		t.Fatalf("refund evidence=%q, want %q", after.RefundEvidenceRef, proof.EvidenceRef)
	}
	if after.ChannelRefundNo == nil || *after.ChannelRefundNo != "REF-A" {
		t.Fatalf("channel refund no=%v, want REF-A", after.ChannelRefundNo)
	}

	// 原核验人同号重放：幂等成功，不重复落账。
	again := refundProofFor(loadReceipt(t, db, receipt.ID), 8, decimal.NewFromInt(100), "REF-A")
	if err := restartRechargeRefundFixture(t, db).svc.ConfirmRefund(receipt.ID, 8, again); err != nil {
		t.Fatalf("idempotent replay by original verifier rejected: %v", err)
	}
	// 换渠道退款号重放：拒绝（渠道无退款幂等号，不能假定渠道防重）。
	swapped := again
	swapped.ChannelRefundNo = strPtr("REF-B")
	if err := restarted.svc.ConfirmRefund(receipt.ID, 8, swapped); err == nil {
		t.Fatal("accepted replay with different channel refund number")
	}
	// 换人重放：拒绝，必须重新核验。
	byOther := again
	byOther.OperatorID = 9
	if err := restarted.svc.ConfirmRefund(receipt.ID, 9, byOther); err == nil {
		t.Fatal("accepted replay by a different operator")
	}
	// 漏填渠道退款号重放：拒绝（不能靠"我没提供"绕过比对）。
	missing := again
	missing.ChannelRefundNo = nil
	if err := restarted.svc.ConfirmRefund(receipt.ID, 8, missing); err == nil {
		t.Fatal("accepted replay without channel refund number")
	}

	// 被拒的重放不得改写已落账事实。
	final := loadReceipt(t, db, receipt.ID)
	if final.ChannelRefundNo == nil || *final.ChannelRefundNo != "REF-A" {
		t.Fatalf("channel refund no mutated to %v", final.ChannelRefundNo)
	}
	if final.RefundVerifiedBy == nil || *final.RefundVerifiedBy != 8 {
		t.Fatalf("verified_by mutated to %v", final.RefundVerifiedBy)
	}
}

// TestRefundUnpaidResolutionPersistsTerminationEvidence 解冻同样要留核验时间、
// 终止依据与经办人：否则"谁凭什么解冻"无迹可查。
func TestRefundUnpaidResolutionPersistsTerminationEvidence(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	receipt := seedExceptionReceipt(t, db)

	if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
		t.Fatalf("begin refund failed: %v", err)
	}
	proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "")
	proof.ChannelTerminated = true
	proof.TerminationRef = "epay工单(脱敏):WO-20261225-17"
	if err := restartRechargeRefundFixture(t, db).svc.ResolveUnpaidRefund(receipt.ID, 7, proof); err != nil {
		t.Fatalf("resolve unpaid refund failed: %v", err)
	}

	after := loadReceipt(t, db, receipt.ID)
	if after.Disposition != gptdomain.ReceiptDispositionException {
		t.Fatalf("disposition=%s, want exception preserved", after.Disposition)
	}
	if after.RefundRequestNo != nil {
		t.Fatalf("refund request no=%v, want cleared", after.RefundRequestNo)
	}
	if after.RefundVerifiedAt == nil || !after.RefundVerifiedAt.Equal(proof.VerifiedAt) {
		t.Fatalf("verified_at=%v, want %v", after.RefundVerifiedAt, proof.VerifiedAt)
	}
	if after.RefundVerifiedBy == nil || *after.RefundVerifiedBy != 7 {
		t.Fatalf("verified_by=%v, want 7", after.RefundVerifiedBy)
	}
	if !after.RefundChannelTerminated {
		t.Fatal("channel terminated flag not persisted")
	}
	if after.RefundTerminationRef != proof.TerminationRef {
		t.Fatalf("termination ref=%q, want %q", after.RefundTerminationRef, proof.TerminationRef)
	}
	if after.RefundEvidenceRef != proof.EvidenceRef {
		t.Fatalf("evidence ref=%q, want %q", after.RefundEvidenceRef, proof.EvidenceRef)
	}

	// 解冻后同一凭证不得再落退款：in-flight 标记已清，必须按未认领拒绝。
	if err := restartRechargeRefundFixture(t, db).svc.ConfirmRefund(receipt.ID, 7, proof); err == nil {
		t.Fatal("confirmed refund after unpaid resolution")
	}
}

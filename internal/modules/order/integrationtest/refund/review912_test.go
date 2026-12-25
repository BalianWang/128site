package refund_test

import (
	"errors"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	g "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/shopspring/decimal"
	"testing"
	"time"
)

func TestReAuditRefundOldGrant(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, r, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{TaskStatus: g.StatusAwaitingAuth, GrantRef: "old-preview", PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	if err := db.Model(task).Updates(map[string]any{"challenge_digest": "prior", "challenge_expires_at": time.Now().Add(time.Minute), "grant_expires_at": time.Now().Add(time.Minute), "target_account_id": "acct", "target_digest": "target"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.BeginRefund(r.ID, 7); err != nil {
		t.Fatal(err)
	}
	proof := refundProofFor(loadReceipt(t, db, r.ID), 7, decimal.NewFromInt(100), "")
	proof.ChannelTerminated = true
	proof.TerminationRef = "stopped"
	if err := fx.svc.ResolveUnpaidRefund(r.ID, 7, proof); err != nil {
		t.Fatal(err)
	}
	after := loadTask(t, db, task.ID)
	if after.GrantRefCiphertext != "" || after.ChallengeDigest != nil {
		t.Errorf("old grant or challenge survived, status=%s", after.Status)
	}
}
func TestReAuditReversalReplay(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, r, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{TaskStatus: g.StatusQueued, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	for _, amount := range []int64{20, 100} {
		proof := refundProofFor(r, 7, decimal.NewFromInt(amount), "REV-1")
		err := fx.svc.RecordReversal(r.ID, 7, proof)
		if amount == 20 && err != nil {
			t.Fatal(err)
		}
		if amount == 100 && err == nil {
			t.Error("same reversal reference accepted with changed amount")
		}
	}
}

func TestReAuditUnsubmittedGeneration(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, r, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{TaskStatus: g.StatusAwaitingAuth, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	if err := db.Model(task).Update("attempt_no", 1).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.BeginRefund(r.ID, 7); err != nil {
		t.Fatal(err)
	}
	proof := refundProofFor(loadReceipt(t, db, r.ID), 7, decimal.NewFromInt(100), "")
	proof.ChannelTerminated = true
	proof.TerminationRef = "stopped"
	if err := fx.svc.ResolveUnpaidRefund(r.ID, 7, proof); err != nil {
		t.Fatal(err)
	}
	after := loadTask(t, db, task.ID)
	if after.Status != g.StatusAwaitingAuth {
		t.Errorf("unsubmitted generation status=%s uuid=%v", after.Status, after.UpstreamUUID)
	}
}

// TestReAuditReversalRecordsFacts 缺陷 N07 加固：外部部分冲正必须把扣回金额落独立列、
// 与脱敏依据和核验人一起留痕；同号同金额是幂等重放（不重复登记、不改金额）；
// 同号换金额属异事实，必须报冲突而不是静默成功。
func TestReAuditReversalRecordsFacts(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, r, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{TaskStatus: g.StatusAwaitingAuth, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	if err := fx.svc.RecordReversal(r.ID, 7, refundProofFor(r, 7, decimal.NewFromInt(20), "REV-9")); err != nil {
		t.Fatalf("record partial reversal: %v", err)
	}
	after := loadReceipt(t, db, r.ID)
	if after.Disposition != gptcontract.ReceiptDispositionPartialReversed {
		t.Fatalf("disposition = %s, want partial_reversed", after.Disposition)
	}
	if after.ReversalAmount == nil || !after.ReversalAmount.Decimal.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("recorded clawback = %v, want 20", after.ReversalAmount)
	}
	if after.RefundEvidenceRef == "" {
		t.Fatal("reversal evidence reference must be persisted")
	}
	if after.RefundVerifiedBy == nil || *after.RefundVerifiedBy != 7 {
		t.Fatalf("reversal operator = %v, want 7", after.RefundVerifiedBy)
	}
	if after.RefundVerifiedAt == nil {
		t.Fatal("reversal verification time must be persisted")
	}
	// 同一笔的重复通知：幂等返回成功，且不按第二次金额改写账本。
	if err := fx.svc.RecordReversal(r.ID, 7, refundProofFor(r, 7, decimal.NewFromInt(20), "REV-9")); err != nil {
		t.Fatalf("replay of identical reversal must be idempotent: %v", err)
	}
	if replay := loadReceipt(t, db, r.ID); replay.ReversalAmount == nil ||
		!replay.ReversalAmount.Decimal.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("replay rewrote clawback: %v", replay.ReversalAmount)
	}
	// 同号换金额：必须报冲突，交人工对账。
	err := fx.svc.RecordReversal(r.ID, 7, refundProofFor(r, 7, decimal.NewFromInt(30), "REV-9"))
	if !errors.Is(err, gptcontract.ErrRefundReversalConflict) {
		t.Fatalf("same refund no with other amount = %v, want ErrRefundReversalConflict", err)
	}
	if conflict := loadReceipt(t, db, r.ID); conflict.ReversalAmount == nil ||
		!conflict.ReversalAmount.Decimal.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("conflict rewrote clawback: %v", conflict.ReversalAmount)
	}
}

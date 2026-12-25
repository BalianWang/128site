package refund_test

import (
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

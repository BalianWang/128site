package gptrecharge

import (
	"context"
	"github.com/dujiao-next/internal/constants"
	g "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	o "github.com/dujiao-next/internal/modules/order/domain"
	"testing"
)

func TestReview94PendingLate(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-L", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	pending := localReceipt("RGP-L", "TL", "100.00")
	pending.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(context.Background(), pending); err == nil {
		t.Fatal("unexpected accepted")
	}
	if err := db.Model(&o.Order{}).Where("id = ? OR parent_id = ?", id, id).Update("status", constants.OrderStatusCanceled).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&g.Task{}).Where("parent_order_id = ?", id).Update("status", g.StatusClosed).Error; err != nil {
		t.Fatal(err)
	}
	_, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-L", "TL", "100.00"))
	r := loadTestReceipt(t, db, "TL")
	if r.Disposition != g.ReceiptDispositionException || r.PaymentID == nil || r.OrderID == nil || r.FulfillmentOrderID != nil {
		t.Errorf("late success err=%v disposition=%s order=%v payment=%v", err, r.Disposition, r.OrderID, r.PaymentID)
	}
}
func TestReview94PendingCrossAttempt(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-B", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-A", "TS", "100.00")); err == nil {
		t.Fatal("unmatched attempt accepted")
	}
	r := loadTestReceipt(t, db, "TS")
	if r.GatewayOrderNo != "RGP-A" {
		t.Fatal("missing original gateway")
	}
	_, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-B", "TS", "100.00"))
	r = loadTestReceipt(t, db, "TS")
	if r.Disposition == g.ReceiptDispositionAttributed {
		t.Errorf("conflicting gateway became %s, task=%s err=%v", r.GatewayOrderNo, loadTestTaskByParent(t, db, id).Status, err)
	}
}

func TestReview94PendingDuplicate(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-1", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-1", "T1", "100.00")); err != nil {
		t.Fatal(err)
	}
	pending := localReceipt("RGP-1", "T2", "100.00")
	pending.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(context.Background(), pending); err == nil {
		t.Fatal("unexpected acceptance")
	}
	_, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-1", "T2", "100.00"))
	r := loadTestReceipt(t, db, "T2")
	if err != nil || r.Disposition != g.ReceiptDispositionException || r.PaymentID == nil || r.OrderID == nil || r.FulfillmentOrderID != nil {
		t.Errorf("second receipt err=%v disposition=%s", err, r.Disposition)
	}
}

package gptrecharge

import (
	"context"
	"github.com/dujiao-next/internal/constants"
	g "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	o "github.com/dujiao-next/internal/modules/order/domain"
	os "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	pc "github.com/dujiao-next/internal/modules/payment/contract"
	p "github.com/dujiao-next/internal/modules/payment/domain"
	ea "github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/adapters/epay"
	ps "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"
	rc "github.com/dujiao-next/internal/modules/payment/infrastructure/rechargecreator"
	"gorm.io/gorm"
	"testing"
	"time"
)

type localRegistry struct{}

func (localRegistry) Lookup(string, string) (pc.GatewayProvider, bool) {
	return ea.NewEpayAdapter(), true
}
func localOrder(t *testing.T) (*gorm.DB, uint, uint) {
	db := setupRechargePaymentDB(t)
	ch := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	id := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	return db, ch, id
}
func localReceipt(no, trade, sum string) pc.EpayEvidence {
	return receiptEvidence(trade, no, sum, pc.EpayEvidenceSourceCallback, pc.EpayProofCallbackMD5Signed)
}
func TestReAuditRedirect(t *testing.T) {
	db, ch, id := localOrder(t)
	var c p.PaymentChannel
	if err := db.First(&c, ch).Error; err != nil {
		t.Fatal(err)
	}
	c.ConfigJSON["merchant_key"] = "test-only"
	c.ConfigJSON["notify_url"] = "https://shop.example/notify"
	c.ConfigJSON["return_url"] = "https://shop.example/return"
	if err := db.Save(&c).Error; err != nil {
		t.Fatal(err)
	}
	cr, err := rc.New(rc.Options{Payments: ps.New(db, testRechargeSecret), Channels: ps.NewChannelStore(db), Orders: os.New(db, testRechargeSecret), Registry: localRegistry{}})
	if err != nil {
		t.Fatal(err)
	}
	s := newTestService(db, defaultConfig(ch), cr, nil)
	st, err := s.StartRechargePayment(context.Background(), id, []byte(testRechargeDigest))
	if err != nil || st.PayURL == "" {
		t.Fatalf("redirect setup failed: %v", err)
	}
	row := loadPayment(t, db, st.PaymentID)
	_, err = s.ApplyRechargeReceipt(context.Background(), localReceipt(st.GatewayOrderNo, "ZPAY-REAL-1", "100.00"))
	if err != nil || countTestReceipts(t, db, g.ReceiptDispositionAttributed) != 1 {
		t.Fatalf("ref equals local gateway=%v, receipt err=%v", row.ProviderRef == st.GatewayOrderNo, err)
	}
}
func TestReAuditOrphanClosedParent(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-C", constants.PaymentStatusSuccess, nil)
	if err := db.Model(&o.Order{}).Where("id = ?", id).Update("status", constants.OrderStatusCanceled).Error; err != nil {
		t.Fatal(err)
	}
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	_, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-C", "TC", "100.00"))
	if countTestReceipts(t, db, g.ReceiptDispositionAttributed) != 0 {
		t.Errorf("canceled parent attributed task=%s err=%v", loadTestTaskByParent(t, db, id).Status, err)
	}
}
func TestReAuditPendingThenPaid(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-P", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	e := localReceipt("RGP-P", "TP", "100.00")
	e.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(context.Background(), e); err == nil {
		t.Fatal("unexpected status accepted")
	}
	_, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-P", "TP", "100.00"))
	if countTestReceipts(t, db, g.ReceiptDispositionAttributed) == 0 {
		t.Errorf("valid evidence not reconciled frozen=%q err=%v", loadTestTaskByParent(t, db, id).FrozenReason, err)
	}
}
func TestReAuditIndependentDuplicate(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-D", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	for _, e := range []pc.EpayEvidence{localReceipt("RGP-D", "A", "100.00"), localReceipt("RGP-D", "B", "100.00"), localReceipt("RGP-D", "B", "99.00")} {
		if _, err := s.ApplyRechargeReceipt(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	if f := loadTestTaskByParent(t, db, id).FrozenReason; f != "" {
		t.Errorf("A frozen by B: %s", f)
	}
}
func TestReAuditOrphanSecondAttempt(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-A", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-A", "AA", "100.00")); err != nil {
		t.Fatal(err)
	}
	b := seedRechargeAttempt(t, db, id, ch, "RGP-B", constants.PaymentStatusSuccess, nil)
	rows, err := ps.New(db, testRechargeSecret).ListOrphanRechargePayments(0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == b {
			return
		}
	}
	t.Error("unrecorded second successful attempt omitted")
}

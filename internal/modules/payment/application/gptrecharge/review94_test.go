package gptrecharge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/constants"
	g "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	o "github.com/dujiao-next/internal/modules/order/domain"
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

func TestReleaseA5ConflictReplay(t *testing.T) {
	db, ch, id := localOrder(t)
	for _, no := range []string{"RGP-A", "RGP-B"} {
		seedRechargeAttempt(t, db, id, ch, no, constants.PaymentStatusPending, nil)
	}
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	ctx := context.Background()
	a := localReceipt("RGP-A", "TS", "100.00")
	a.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(ctx, a); err == nil {
		t.Fatal("unexpected success")
	}
	if r := loadTestReceipt(t, db, "TS"); r == nil || r.Disposition != g.ReceiptDispositionPendingEvidence {
		t.Fatal("missing pending")
	}
	if _, err := s.ApplyRechargeReceipt(ctx, localReceipt("RGP-B", "TS", "100.00")); err == nil {
		t.Fatal("conflict accepted")
	}
	_, err := s.ApplyRechargeReceipt(ctx, localReceipt("RGP-A", "TS", "100.00"))
	r := loadTestReceipt(t, db, "TS")
	if r.Disposition != g.ReceiptDispositionPendingEvidence {
		t.Fatalf("after conflict: disposition=%v task=%v err=%v", r.Disposition, loadTestTaskByParent(t, db, id).Status, err)
	}
	assertOrderUnpaid(t, db, id)
}

// TestReviewS01ConflictMarkSurvivesRestart 缺陷 1A 复审补例：冲突结论必须在库里。
// 换一个全新的 Service 实例（等同进程重启 / 换一条证据入口）重放 A 侧证据，仍必须被拒，
// 行不得归属、订单不得推进——标记若只存在于内存或只存在于当次调用的错误里，本用例必红。
func TestReviewS01ConflictMarkSurvivesRestart(t *testing.T) {
	db, ch, id := localOrder(t)
	for _, no := range []string{"RGP-A", "RGP-B"} {
		seedRechargeAttempt(t, db, id, ch, no, constants.PaymentStatusPending, nil)
	}
	ctx := context.Background()
	first := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	a := localReceipt("RGP-A", "TS", "100.00")
	a.Status = "TRADE_FINISHED"
	if _, err := first.ApplyRechargeReceipt(ctx, a); err == nil {
		t.Fatal("unexpected success")
	}
	if r := loadTestReceipt(t, db, "TS"); r == nil || r.Disposition != g.ReceiptDispositionPendingEvidence {
		t.Fatalf("missing pending: %+v", r)
	}
	if _, err := first.ApplyRechargeReceipt(ctx, localReceipt("RGP-B", "TS", "100.00")); err == nil {
		t.Fatal("conflict accepted")
	}
	marked := loadTestReceipt(t, db, "TS")
	if marked == nil || !strings.Contains(marked.AuditReason, g.ReceiptAuditReasonEvidenceConflict) {
		t.Fatalf("conflict mark not persisted: %+v", marked)
	}
	restarted := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	if _, err := restarted.ApplyRechargeReceipt(ctx, localReceipt("RGP-A", "TS", "100.00")); err == nil {
		t.Fatal("restarted replay accepted")
	}
	if r := loadTestReceipt(t, db, "TS"); r.Disposition != g.ReceiptDispositionPendingEvidence ||
		r.PaymentID != nil || r.OrderID != nil {
		t.Fatalf("conflict row advanced after restart: %+v", r)
	}
	assertOrderUnpaid(t, db, id)
}

// TestReviewS01ConflictBlocksAlternatingReplay 缺陷 1A 复审补例：冲突落库后两侧交替重放
// 都不得推进订单——它钉住"冲突只写日志 / 只写内存"与"每次重放重新按单侧证据裁决"两种旧写法。
func TestReviewS01ConflictBlocksAlternatingReplay(t *testing.T) {
	db, ch, id := localOrder(t)
	for _, no := range []string{"RGP-A", "RGP-B"} {
		seedRechargeAttempt(t, db, id, ch, no, constants.PaymentStatusPending, nil)
	}
	ctx := context.Background()
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	pending := localReceipt("RGP-A", "TS", "100.00")
	pending.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(ctx, pending); err == nil {
		t.Fatal("unexpected success")
	}
	if _, err := s.ApplyRechargeReceipt(ctx, localReceipt("RGP-B", "TS", "100.00")); err == nil {
		t.Fatal("conflict accepted")
	}
	for round := 0; round < 3; round++ {
		for _, no := range []string{"RGP-A", "RGP-B"} {
			_, err := s.ApplyRechargeReceipt(ctx, localReceipt(no, "TS", "100.00"))
			if err == nil {
				t.Fatalf("round %d: %s replayed into acceptance", round, no)
			}
			// 读取侧硬闸必须先按"冲突待人工确认"拒绝：错误里必须带冲突哨兵，而不是落到
			// "转正条件不成立"的普通待核结论——两者对买家/后台的含义完全不同。
			if !errors.Is(err, ErrRechargeReceiptConflict) {
				t.Fatalf("round %d: %s must be blocked by the conflict gate: %v", round, no, err)
			}
		}
	}
	if r := loadTestReceipt(t, db, "TS"); r.Disposition != g.ReceiptDispositionPendingEvidence ||
		r.PaymentID != nil || r.OrderID != nil || r.FulfillmentOrderID != nil {
		t.Fatalf("conflict row advanced: %+v", r)
	}
	if st := loadTestTaskByParent(t, db, id).Status; st != g.StatusPendingPayment {
		t.Fatalf("task advanced: %s", st)
	}
	assertOrderUnpaid(t, db, id)
}

// TestReviewS01ConflictKeepsOriginalAuditReason 缺陷 1A 复审补例（F3）：冲突落标必须保留
// "原待核落因 -> evidence_conflict" 的完整因果链，与转异常路径（promotedAuditReason）同口径。
// 只写标记、丢掉原落因时本用例必红——那会让复核者看不出当初为什么待核。
func TestReviewS01ConflictKeepsOriginalAuditReason(t *testing.T) {
	db, ch, id := localOrder(t)
	for _, no := range []string{"RGP-A", "RGP-B"} {
		seedRechargeAttempt(t, db, id, ch, no, constants.PaymentStatusPending, nil)
	}
	ctx := context.Background()
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	a := localReceipt("RGP-A", "TS", "100.00")
	a.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(ctx, a); err == nil {
		t.Fatal("unexpected success")
	}
	pending := loadTestReceipt(t, db, "TS")
	if pending == nil || pending.Disposition != g.ReceiptDispositionPendingEvidence || strings.TrimSpace(pending.AuditReason) == "" {
		t.Fatalf("fixture must seed a non-empty pending reason: %+v", pending)
	}
	if _, err := s.ApplyRechargeReceipt(ctx, localReceipt("RGP-B", "TS", "100.00")); err == nil {
		t.Fatal("conflict accepted")
	}
	marked := loadTestReceipt(t, db, "TS")
	want := pending.AuditReason + " -> " + g.ReceiptAuditReasonEvidenceConflict
	if marked.AuditReason != want {
		t.Fatalf("conflict must keep the causal chain: got %q want %q", marked.AuditReason, want)
	}
}
PLACEHOLDER_NEWS05
	f := newOrphanScanFixture(t, "RGP-A")
	ctx := context.Background()
	a := localReceipt("RGP-A", "TS", "90.00")
	a.Status = "TRADE_FINISHED"
	if _, err := f.svc.ApplyRechargeReceipt(ctx, a); err == nil {
		t.Fatal("unexpected success")
	}
	if _, err := f.svc.ApplyRechargeReceipt(ctx, localReceipt("RGP-A", "TS", "90.00")); err != nil {
		t.Fatalf("underpayment must be recorded: %v", err)
	}
	row := loadTestReceipt(t, f.db, "TS")
	if row == nil || row.Disposition != g.ReceiptDispositionException {
		t.Fatalf("underpayment must become an exception row: %+v", row)
	}
	var status, providerRef string
	var paidAtMissing bool
	if err := f.db.Raw("SELECT status, provider_ref, (paid_at IS NULL) FROM payments WHERE id = ?", f.paymentID).
		Row().Scan(&status, &providerRef, &paidAtMissing); err != nil {
		t.Fatal(err)
	}
	if status != constants.PaymentStatusSuccess || providerRef != "TS" || paidAtMissing {
		t.Fatalf("underpaid success must mark the payment paid: status=%q ref=%q paidAtMissing=%v",
			status, providerRef, paidAtMissing)
	}
	assertOrderUnpaid(t, f.db, f.orderID)
}

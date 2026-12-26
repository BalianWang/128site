package gptrecharge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/constants"
	g "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"

	"gorm.io/gorm"
)

// loadTestPaymentByGateway 按本站网关单号读支付尝试；不存在返回 nil。
func loadTestPaymentByGateway(t *testing.T, db *gorm.DB, gatewayOrderNo string) *paymentdomain.Payment {
	t.Helper()
	var payment paymentdomain.Payment
	err := db.Where("gateway_order_no = ? AND deleted_at IS NULL", gatewayOrderNo).First(&payment).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		t.Fatalf("load payment %s: %v", gatewayOrderNo, err)
	}
	return &payment
}

// 缺陷 N09 / R01 的补强断言：同一条渠道流水出现两份**互相矛盾**的可信证据
// （同商户、同流水、同金额，但本站网关号不同）时，两侧都不得推进状态——
// 既不把先到的待核证据改写成后到的那一份，也不归属、不登记异常、不动任务与订单。
// 复盘要防止"修成后到者覆盖"这种看似能过 CrossAttempt 的伪修复。
func TestRechargePendingConflictKeepsBothSideEffectsOff(t *testing.T) {
	db, ch, id := localOrder(t)
	// 只给 B 落一笔真实尝试：A 的网关号本站没有对应尝试，证据先落待核；
	// B 随后带来同流水的第二份证据，才构成"同流水两个本站网关号"的矛盾。
	seedRechargeAttempt(t, db, id, ch, "RGP-B", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)

	// 第一份证据：网关号 A，渠道流水 TS（此时无对应尝试记录，落待核）。
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-A", "TS", "100.00")); err == nil {
		t.Fatal("first pending evidence must not be accepted as attributed")
	}
	first := loadTestReceipt(t, db, "TS")
	if first == nil || first.Disposition != g.ReceiptDispositionPendingEvidence || first.GatewayOrderNo != "RGP-A" {
		t.Fatalf("first evidence not kept pending: %+v", first)
	}

	// 第二份证据：同流水 TS，但网关号 B，金额币种一致 —— 矛盾证据。
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-B", "TS", "100.00")); err == nil {
		t.Fatal("conflicting evidence must not be accepted")
	}
	after := loadTestReceipt(t, db, "TS")
	if after == nil {
		t.Fatal("pending row disappeared")
	}
	if after.ID != first.ID || after.Disposition != g.ReceiptDispositionPendingEvidence {
		t.Errorf("conflict rewrote disposition: id=%d->%d disposition=%s", first.ID, after.ID, after.Disposition)
	}
	if after.GatewayOrderNo != "RGP-A" {
		t.Errorf("conflict rewrote gateway order no: %s", after.GatewayOrderNo)
	}
	if after.PaymentID != nil || after.OrderID != nil || after.FulfillmentOrderID != nil {
		t.Errorf("conflict bound receipt: payment=%v order=%v fulfillment=%v",
			after.PaymentID, after.OrderID, after.FulfillmentOrderID)
	}

	// 任务、支付、订单三处状态一律不推进。
	if task := loadTestTaskByParent(t, db, id); task.Status != g.StatusPendingPayment {
		t.Errorf("task advanced to %s", task.Status)
	}
	if payment := loadTestPaymentByGateway(t, db, "RGP-A"); payment != nil {
		t.Errorf("first evidence created a payment attempt: %+v", payment)
	}
	other := loadTestPaymentByGateway(t, db, "RGP-B")
	if other == nil || other.Status != constants.PaymentStatusPending || other.PaidAt != nil {
		t.Errorf("second payment advanced: %+v", other)
	}

	// 重放第一份证据同样不推进：仍是待核，不新增行、不归属。
	before := countTestReceipts(t, db, "")
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-A", "TS", "100.00")); err == nil {
		t.Fatal("replay of pending evidence must not be accepted")
	}
	if after := countTestReceipts(t, db, ""); after != before {
		t.Errorf("replay inserted rows: %d -> %d", before, after)
	}
	if replay := loadTestReceipt(t, db, "TS"); replay.Disposition != g.ReceiptDispositionPendingEvidence {
		t.Errorf("replay advanced disposition to %s", replay.Disposition)
	}
}

// 复审 R01-O1 的补强断言：待核行转异常实收时，必须保留"当初为什么进待核"的落因，
// 并把本次异常结论追加在后面。事后复核要能看到完整因果链，不能只剩最后一次证据的形态。
func TestRechargePendingPromotionKeepsOriginalReason(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-R", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)

	// 先落一条待核证据：状态是"已完成但不是契约成功值"，落因固定为 unexpected_trade_status。
	pending := localReceipt("RGP-R", "TR", "100.00")
	pending.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(context.Background(), pending); err == nil {
		t.Fatal("unexpected acceptance of non-contract success status")
	}
	row := loadTestReceipt(t, db, "TR")
	if row == nil || row.Disposition != g.ReceiptDispositionPendingEvidence {
		t.Fatalf("pending row missing: %+v", row)
	}
	originalReason := row.AuditReason
	if originalReason == "" {
		t.Fatal("pending row lost its audit reason")
	}

	// 关单后同一流水真成功：待核行应转成异常实收，且落因保留原因为前缀。
	if err := db.Exec("UPDATE orders SET status = ? WHERE id = ? OR parent_id = ?",
		constants.OrderStatusCanceled, id, id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&g.Task{}).Where("parent_order_id = ?", id).
		Update("status", g.StatusClosed).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-R", "TR", "100.00")); err != nil {
		t.Fatalf("late success: %v", err)
	}
	settled := loadTestReceipt(t, db, "TR")
	if settled.Disposition != g.ReceiptDispositionException {
		t.Fatalf("disposition=%s", settled.Disposition)
	}
	if !strings.HasPrefix(settled.AuditReason, originalReason) {
		t.Errorf("audit reason lost original cause: %q (want prefix %q)", settled.AuditReason, originalReason)
	}
	// 反向也必须挡住：只留原落因、把本次结论丢掉同样是信息缺失（复审 R2-O1）。
	if !strings.Contains(settled.AuditReason[len(originalReason):], paymentcontract.EpayAuditIPEvidenceAbsent) {
		t.Errorf("audit reason dropped current conclusion: %q", settled.AuditReason)
	}
	if len(settled.AuditReason) > 64 {
		t.Errorf("audit reason exceeds column width: %d", len(settled.AuditReason))
	}
}

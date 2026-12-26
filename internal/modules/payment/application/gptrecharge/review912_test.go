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
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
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

// 待核行只在逐项一致时被原子转正：转正后全表仍只有这一条同号收款行，
// 不会出现"待核行 + 归属行"两条并存（缺陷 N09）。
func TestReAuditPendingEvidencePromotedInPlace(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-Q", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	pending := localReceipt("RGP-Q", "TQ", "100.00")
	pending.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(context.Background(), pending); err == nil {
		t.Fatal("unexpected status accepted")
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionPendingEvidence); n != 1 {
		t.Fatalf("pending rows = %d, want 1", n)
	}
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-Q", "TQ", "100.00")); err != nil {
		t.Fatalf("same-trade success must be attributed: %v", err)
	}
	if n := countTestReceipts(t, db, ""); n != 1 {
		t.Fatalf("receipt rows = %d, want 1 promoted in place", n)
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionAttributed); n != 1 {
		t.Fatalf("attributed rows = %d, want 1", n)
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionPendingEvidence); n != 0 {
		t.Fatalf("pending rows left = %d, want 0", n)
	}
}

// 同一交易号的待核事实与本笔可信证据金额不一致：不得转正、不得改账，
// 待核行原样保留供人工核对，本笔按待核冲突拒绝（缺陷 N09）。
func TestReAuditPendingEvidenceAmountConflictStaysPending(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-R", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	pending := localReceipt("RGP-R", "TR", "99.00")
	pending.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(context.Background(), pending); err == nil {
		t.Fatal("unexpected status accepted")
	}
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-R", "TR", "100.00")); err == nil {
		t.Fatal("mismatched pending evidence must not be promoted")
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionAttributed); n != 0 {
		t.Fatalf("attributed rows = %d, want 0", n)
	}
	var kept g.Receipt
	if err := db.Where("channel_trade_no = ?", "TR").First(&kept).Error; err != nil {
		t.Fatalf("pending row lost: %v", err)
	}
	if kept.Disposition != g.ReceiptDispositionPendingEvidence || kept.PaymentID != nil || kept.OrderID != nil {
		t.Fatalf("pending row mutated: disposition=%s payment=%v order=%v", kept.Disposition, kept.PaymentID, kept.OrderID)
	}
	if !kept.Amount.Decimal.Equal(decimal.RequireFromString("99.00")) {
		t.Fatalf("pending amount rewritten: %s", kept.Amount.String())
	}
	var paid p.Payment
	if err := db.Where("gateway_order_no = ?", "RGP-R").First(&paid).Error; err != nil {
		t.Fatalf("payment row lost: %v", err)
	}
	if paid.Status == constants.PaymentStatusSuccess {
		t.Fatal("payment marked success by mismatched evidence")
	}
}

// 支付已成功但缺实收行的孤儿场景：同号先落过待核证据时，后续可信成功必须在
// 同一事务里把它转正（走孤儿补归属入口，而不是被"已有待核行"挡住）。
func TestReAuditPendingPromotedOnOrphanSuccess(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-S", constants.PaymentStatusSuccess, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	pending := localReceipt("RGP-S", "TS", "100.00")
	pending.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(context.Background(), pending); err == nil {
		t.Fatal("unexpected status accepted")
	}
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-S", "TS", "100.00")); err != nil {
		t.Fatalf("orphan success must promote pending row: %v", err)
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionAttributed); n != 1 {
		t.Fatalf("attributed rows = %d, want 1", n)
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionPendingEvidence); n != 0 {
		t.Fatalf("pending rows left = %d, want 0", n)
	}
	if n := countTestReceipts(t, db, ""); n != 1 {
		t.Fatalf("receipt rows = %d, want 1", n)
	}
	if state := loadTestTaskByParent(t, db, id).Status; state != g.StatusAwaitingAuth {
		t.Fatalf("task status = %s, want awaiting_auth", state)
	}
}

// 重复/异常款自身的金额波动只留痕：不改写原行金额与处置，也不冻结主款任务。
func TestReAuditDuplicateAmountConflictIsRecordedNotFrozen(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-T", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	for _, e := range []pc.EpayEvidence{
		localReceipt("RGP-T", "A2", "100.00"),
		localReceipt("RGP-T", "B2", "100.00"),
		localReceipt("RGP-T", "B2", "99.00"),
	} {
		if _, err := s.ApplyRechargeReceipt(context.Background(), e); err != nil {
			t.Fatalf("apply %s: %v", e.TradeNo, err)
		}
	}
	if f := loadTestTaskByParent(t, db, id).FrozenReason; f != "" {
		t.Fatalf("primary task frozen by duplicate drift: %s", f)
	}
	var dup g.Receipt
	if err := db.Where("channel_trade_no = ?", "B2").First(&dup).Error; err != nil {
		t.Fatal(err)
	}
	if dup.Disposition != g.ReceiptDispositionException {
		t.Fatalf("duplicate disposition = %s, want exception", dup.Disposition)
	}
	if !dup.Amount.Decimal.Equal(decimal.RequireFromString("100.00")) {
		t.Fatalf("booked amount rewritten: %s", dup.Amount.String())
	}
	if dup.ConflictAmount == nil || !dup.ConflictAmount.Decimal.Equal(decimal.RequireFromString("99.00")) {
		t.Fatalf("conflict amount not recorded: %+v", dup.ConflictAmount)
	}
	if dup.ConflictEvidenceRef == "" {
		t.Fatal("conflict evidence ref missing")
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionAttributed); n != 1 {
		t.Fatalf("attributed rows = %d, want 1", n)
	}
}

// 主款（attributed）自身的金额冲突仍须冻结任务，不能借"异常款留痕"放宽。
func TestReAuditPrimaryAmountConflictStillFreezes(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-U", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-U", "A3", "100.00")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-U", "A3", "99.00")); err != nil {
		t.Fatal(err)
	}
	if f := loadTestTaskByParent(t, db, id).FrozenReason; f == "" {
		t.Fatal("primary receipt conflict must freeze the task")
	}
}

// B 被补查后必须独立登记异常、不得二次履约（缺陷 N11）：A 已归属父单，B 支付成功
// 却无自己的收款行，孤儿扫描要把它拉出来查单，并按重复款登记 B 的异常行。
func TestReAuditOrphanSecondAttemptRegisteredAsException(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-S1", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-S1", "AT1", "100.00")); err != nil {
		t.Fatal(err)
	}
	// B：同父单第二笔支付，已被渠道确认成功，但没有任何自己的收款行。
	b := seedRechargeAttempt(t, db, id, ch, "RGP-S2", constants.PaymentStatusSuccess, nil)
	verifier := &fakeVerifier{evidence: receiptEvidence("AT2", "RGP-S2", "100.00",
		pc.EpayEvidenceSourceQuery, pc.EpayProofQueryKeyAuthenticated)}
	recoverer := newTestService(db, defaultConfig(ch), &fakeCreator{}, verifier)
	if err := recoverer.RecoverOrphanReceipts(context.Background()); err != nil {
		t.Fatal(err)
	}
	var row g.Receipt
	if err := db.Where("channel_trade_no = ?", "AT2").First(&row).Error; err != nil {
		t.Fatalf("second successful attempt not registered: %v", err)
	}
	if row.Disposition != g.ReceiptDispositionException {
		t.Fatalf("second attempt disposition = %s, want exception", row.Disposition)
	}
	if row.PaymentID == nil || *row.PaymentID != b {
		t.Fatalf("exception row not bound to second attempt: %v", row.PaymentID)
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionAttributed); n != 1 {
		t.Fatalf("attributed rows = %d, want 1 (no second fulfillment)", n)
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionException); n != 1 {
		t.Fatalf("exception rows = %d, want 1", n)
	}
	// 二次履约防护：任务仍停在 awaiting_auth，父单仍只有 A 那一笔线上实收。
	if state := loadTestTaskByParent(t, db, id).Status; state != g.StatusAwaitingAuth {
		t.Fatalf("task status = %s, want awaiting_auth", state)
	}
}

// 空 provider_ref 不得被"同一条渠道流水"条件误匹配成已裁决：渠道流水号为空的
// 历史/异常行属于别的支付，不能把本笔支付从孤儿队列里排掉（缺陷 N11 观察 O1）。
func TestReAuditOrphanScanIgnoresEmptyProviderRef(t *testing.T) {
	db, ch, id := localOrder(t)
	target := seedRechargeAttempt(t, db, id, ch, "RGP-E1", constants.PaymentStatusSuccess, nil)
	other := seedRechargeAttempt(t, db, id, ch, "RGP-E2", constants.PaymentStatusSuccess, nil)
	now := time.Now().UTC()
	blank := &g.Receipt{
		Provider:        constants.PaymentProviderEpay,
		MerchantAccount: testRechargeMerchant,
		ChannelTradeNo:  "",
		Disposition:     g.ReceiptDispositionException,
		Amount:          money.FromDecimal(decimal.NewFromInt(100)),
		Currency:        "CNY",
		PaymentID:       &other,
		OrderID:         &id,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(blank).Error; err != nil {
		t.Fatal(err)
	}
	rows, err := ps.New(db, testRechargeSecret).ListOrphanRechargePayments(0, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.ID == target {
			found = true
		}
		if row.ID == other {
			t.Fatalf("payment with its own disposed row must stay excluded")
		}
	}
	if !found {
		t.Fatal("empty provider_ref must not mask an orphan payment")
	}
}

// 后台换过充值商品后，历史单的实收到账仍必须能入账：当前可售配置只限制新售，
// 验款只用订单明细与支付快照核对（缺陷 N12）。
func TestReAuditReceiptIgnoresCurrentProductConfig(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-N12", constants.PaymentStatusPending, nil)
	cfg := defaultConfig(ch)
	cfg.ProductID = "999"
	s := newTestService(db, cfg, &fakeCreator{}, nil)
	if _, err := s.ApplyRechargeReceipt(context.Background(), localReceipt("RGP-N12", "TN12", "100.00")); err != nil {
		t.Fatalf("late receipt must be attributed despite product switch: %v", err)
	}
	if n := countTestReceipts(t, db, g.ReceiptDispositionAttributed); n != 1 {
		t.Fatalf("attributed rows = %d, want 1", n)
	}
	if state := loadTestTaskByParent(t, db, id).Status; state != g.StatusAwaitingAuth {
		t.Fatalf("task status = %s, want awaiting_auth", state)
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

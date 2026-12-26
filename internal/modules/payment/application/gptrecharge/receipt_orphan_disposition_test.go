package gptrecharge

// 缺陷 39 回归：孤儿扫描只认"这笔支付还没有任何已处置收款行"。
//
// 只排 attributed 会让已登记迟到异常的支付每分钟被重新拉出来查一次网关：exception 行按
// payment_id 记账、不占 fulfillment_order_id 的唯一槽位，于是"没有 attributed 行"永远成立。
// 同一处口径同样要保留真正的漏账与待核证据分支，不能为了少查把该查的也排掉。

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	sc "github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// orphanScanFixture 一套最小孤儿扫描场景：1 个充值父单 + 1 笔 success 支付 + 查单替身。
type orphanScanFixture struct {
	db        *gorm.DB
	channelID uint
	orderID   uint
	paymentID uint
	verifier  *fakeVerifier
	svc       *Service
}

func newOrphanScanFixture(t *testing.T, gatewayNo string) *orphanScanFixture {
	t.Helper()
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{
		ProviderType: constants.PaymentProviderEpay,
		ChannelType:  constants.PaymentChannelTypeAlipay,
		Active:       true,
	})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{
		BizType:   constants.FulfillmentTypeGPTRecharge,
		ExpiresAt: time.Now().Add(time.Hour),
		ProductID: 1,
	})
	paymentID := seedRechargeAttempt(t, db, orderID, channelID, gatewayNo, constants.PaymentStatusSuccess, nil)
	// 查单替身只记录是否被调用；返回错误让回收在查询后立刻结束，不落任何收款行。
	verifier := &fakeVerifier{err: paymentcontract.ErrGatewayRequestFailed}
	return &orphanScanFixture{
		db:        db,
		channelID: channelID,
		orderID:   orderID,
		paymentID: paymentID,
		verifier:  verifier,
		svc:       newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier),
	}
}

// seedReceiptFor 直接落一条收款行，模拟该笔支付已经被处置过。
func (f *orphanScanFixture) seedReceiptFor(t *testing.T, spec receiptSeedSpec) {
	t.Helper()
	receipt := &gptdomain.Receipt{
		Provider:        constants.PaymentProviderEpay,
		MerchantAccount: "merchant-001",
		ChannelTradeNo:  spec.tradeNo,
		GatewayOrderNo:  spec.gatewayNo,
		Disposition:     spec.disposition,
		AuditReason:     spec.auditReason,
		Amount:          sc.FromDecimal(decimal.NewFromInt(100)),
		Currency:        "CNY",
		EvidenceSource:  "query",
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
	if spec.paymentID != nil {
		receipt.PaymentID = spec.paymentID
	}
	if spec.orderID != nil {
		receipt.OrderID = spec.orderID
	}
	if spec.fulfillmentOrderID != nil {
		receipt.FulfillmentOrderID = spec.fulfillmentOrderID
	}
	if spec.refunded {
		refundNo := spec.tradeNo + "-R"
		verifiedAt := time.Now().UTC()
		receipt.RefundRequestNo = &refundNo
		receipt.ChannelRefundNo = &refundNo
		receipt.RefundVerifiedAt = &verifiedAt
		receipt.RefundChannelTerminated = true
	}
	if spec.deletedAt != nil {
		receipt.DeletedAt = spec.deletedAt
	}
	if err := f.db.Create(receipt).Error; err != nil {
		t.Fatalf("seed receipt failed: %v", err)
	}
}

type receiptSeedSpec struct {
	tradeNo            string
	gatewayNo          string
	disposition        string
	auditReason        string
	paymentID          *uint
	orderID            *uint
	fulfillmentOrderID *uint
	// refunded 标记已按原路退款并核验完成；deletedAt 用于模拟软删的收款行。
	refunded  bool
	deletedAt *time.Time
}

func (f *orphanScanFixture) queries() int {
	f.verifier.mu.Lock()
	defer f.verifier.mu.Unlock()
	return len(f.verifier.queried)
}

func (f *orphanScanFixture) scan(t *testing.T) {
	t.Helper()
	if err := f.svc.RecoverOrphanReceipts(context.Background()); err != nil {
		t.Fatalf("orphan recovery failed: %v", err)
	}
}

func ptrOrphanUint(v uint) *uint { return &v }

// TestReviewOrphanScanSkipsDisposedPayments 已处置的实收不得进入孤儿查单；未处置仍要查。
func TestReviewOrphanScanSkipsDisposedPayments(t *testing.T) {
	t.Run("attributed_row_stops_scan", func(t *testing.T) {
		f := newOrphanScanFixture(t, "RGP-ORPHAN-DISPOSED-A")
		f.seedReceiptFor(t, receiptSeedSpec{
			tradeNo: "T-ATTR-A", gatewayNo: "RGP-ORPHAN-DISPOSED-A",
			disposition: gptdomain.ReceiptDispositionAttributed,
			paymentID:   ptrOrphanUint(f.paymentID), orderID: ptrOrphanUint(f.orderID), fulfillmentOrderID: ptrOrphanUint(f.orderID),
		})
		f.scan(t)
		f.scan(t)
		if got := f.queries(); got != 0 {
			t.Fatalf("attributed payment must not be queried, queries=%d", got)
		}
	})

	t.Run("exception_row_stops_repeat_scan", func(t *testing.T) {
		f := newOrphanScanFixture(t, "RGP-ORPHAN-DISPOSED-B")
		// 迟到 / 重复 / 金额异常的收款行：按 payment_id 记账，不占 fulfillment 唯一槽位。
		f.seedReceiptFor(t, receiptSeedSpec{
			tradeNo: "T-EXC-B", gatewayNo: "RGP-ORPHAN-DISPOSED-B",
			disposition: gptdomain.ReceiptDispositionException,
			auditReason: "late_payment",
			paymentID:   ptrOrphanUint(f.paymentID), orderID: ptrOrphanUint(f.orderID),
		})
		f.scan(t)
		f.scan(t)
		if got := f.queries(); got != 0 {
			t.Fatalf("registered exception payment must not be re-queried, queries=%d", got)
		}
	})

	// 已退 / 冲正 / 部分冲正 / 退款终止都把 attributed 或 exception 行的处置改写过去，
	// 归属槽位仍在该笔支付上；这些终态同样不能反复进查单队列（缺陷 39 的"正常全退"）。
	for _, disposition := range []string{
		gptcontract.ReceiptDispositionRefunded,
		gptcontract.ReceiptDispositionReversed,
		gptcontract.ReceiptDispositionPartialReversed,
		gptcontract.ReceiptDispositionRefundCancelled,
	} {
		disposition := disposition
		t.Run("terminal_disposition_"+disposition+"_stops_scan", func(t *testing.T) {
			f := newOrphanScanFixture(t, "RGP-ORPHAN-TERMINAL-"+strings.ToUpper(disposition))
			f.seedReceiptFor(t, receiptSeedSpec{
				tradeNo: "T-TERMINAL-" + disposition, gatewayNo: "RGP-ORPHAN-TERMINAL-" + strings.ToUpper(disposition),
				disposition: disposition,
				refunded:    disposition == gptcontract.ReceiptDispositionRefunded,
				paymentID:   ptrOrphanUint(f.paymentID), orderID: ptrOrphanUint(f.orderID), fulfillmentOrderID: ptrOrphanUint(f.orderID),
			})
			f.scan(t)
			f.scan(t)
			if got := f.queries(); got != 0 {
				t.Fatalf("%s receipt must not be re-queried, queries=%d", disposition, got)
			}
		})
	}

	t.Run("pending_evidence_row_still_scanned", func(t *testing.T) {
		f := newOrphanScanFixture(t, "RGP-ORPHAN-DISPOSED-C")
		// 待核证据行不构成实收资格，这笔支付仍要查（真实待核分支不得被排掉）。
		// 故意挂上 payment_id / 订单：即便将来有人图省事把待核行也算成"已处置"，
		// 关联条件就会命中并把它排掉，必须由这条断言先拦住。
		f.seedReceiptFor(t, receiptSeedSpec{
			tradeNo: "T-PEND-C", gatewayNo: "RGP-ORPHAN-DISPOSED-C",
			disposition: gptdomain.ReceiptDispositionPendingEvidence,
			auditReason: "unmatched",
			paymentID:   ptrOrphanUint(f.paymentID), orderID: ptrOrphanUint(f.orderID),
		})
		f.scan(t)
		if got := f.queries(); got != 1 {
			t.Fatalf("payment with only pending evidence must be queried once, queries=%d", got)
		}
	})

	t.Run("refunded_attributed_row_stops_scan", func(t *testing.T) {
		f := newOrphanScanFixture(t, "RGP-ORPHAN-DISPOSED-F")
		// 已按原路退款并核验完成：退款只写退款字段，不删行、不改处置，归属行仍在，
		// 因此退款不解除排除（缺陷 39 验收要求覆盖"正常全退"）。
		f.seedReceiptFor(t, receiptSeedSpec{
			tradeNo: "T-REFUND-F", gatewayNo: "RGP-ORPHAN-DISPOSED-F",
			disposition: gptdomain.ReceiptDispositionAttributed,
			paymentID:   ptrOrphanUint(f.paymentID), orderID: ptrOrphanUint(f.orderID), fulfillmentOrderID: ptrOrphanUint(f.orderID),
			refunded: true,
		})
		f.scan(t)
		f.scan(t)
		if got := f.queries(); got != 0 {
			t.Fatalf("refunded attributed payment must not be re-queried, queries=%d", got)
		}
	})

	t.Run("non_success_payment_not_selected", func(t *testing.T) {
		// 冲正 / 失败 / 过期的支付不在"已成功待核实"范围内，扫描本就不该选它们。
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{
			ProviderType: constants.PaymentProviderEpay,
			ChannelType:  constants.PaymentChannelTypeAlipay,
			Active:       true,
		})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{
			BizType:   constants.FulfillmentTypeGPTRecharge,
			ExpiresAt: time.Now().Add(time.Hour),
			ProductID: 1,
		})
		seedRechargeAttempt(t, db, orderID, channelID, "RGP-REVERSED-G", constants.PaymentStatusFailed, nil)
		verifier := &fakeVerifier{err: paymentcontract.ErrGatewayRequestFailed}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)
		if err := svc.RecoverOrphanReceipts(context.Background()); err != nil {
			t.Fatalf("orphan recovery failed: %v", err)
		}
		if got := len(verifier.queried); got != 0 {
			t.Fatalf("non-success payment must not be queried, queries=%d", got)
		}
	})

	t.Run("soft_deleted_receipt_does_not_exclude", func(t *testing.T) {
		f := newOrphanScanFixture(t, "RGP-ORPHAN-DISPOSED-H")
		// 软删的收款行不算处置事实：钱仍到了、账仍未归属，必须继续核实。
		deletedAt := time.Now().UTC().Add(-time.Hour)
		f.seedReceiptFor(t, receiptSeedSpec{
			tradeNo: "T-SOFTDEL-H", gatewayNo: "RGP-ORPHAN-DISPOSED-H",
			disposition: gptdomain.ReceiptDispositionException,
			auditReason: "late_payment",
			paymentID:   ptrOrphanUint(f.paymentID), orderID: ptrOrphanUint(f.orderID),
			deletedAt: &deletedAt,
		})
		f.scan(t)
		if got := f.queries(); got != 1 {
			t.Fatalf("soft-deleted receipt must not exclude the payment, queries=%d", got)
		}
	})

	t.Run("no_receipt_row_still_scanned", func(t *testing.T) {
		f := newOrphanScanFixture(t, "RGP-ORPHAN-DISPOSED-D")
		f.scan(t)
		if got := f.queries(); got != 1 {
			t.Fatalf("undeclared payment must be queried once, queries=%d", got)
		}
	})

	t.Run("exception_on_another_payment_does_not_mask_this_one", func(t *testing.T) {
		f := newOrphanScanFixture(t, "RGP-ORPHAN-DISPOSED-E")
		// 同一父单的另一笔支付登记了异常：本笔仍然没有任何处置行，必须继续核实，
		// 否则真正的到账款会被一条无关的异常行永久掩掉。
		f.seedReceiptFor(t, receiptSeedSpec{
			tradeNo: "T-EXC-OTHER-E", gatewayNo: "RGP-OTHER-E",
			disposition: gptdomain.ReceiptDispositionException,
			auditReason: "duplicate_trade",
			paymentID:   ptrOrphanUint(f.paymentID + 1000), orderID: ptrOrphanUint(f.orderID),
		})
		f.scan(t)
		if got := f.queries(); got != 1 {
			t.Fatalf("exception of another payment must not mask this payment, queries=%d", got)
		}
	})
}

// TestOrphanScanCoversEverySettledDisposition 是枚举漂移守卫：gptrecharge 侧每新增一个
// "已裁决"处置值，payment 侧的排除集合都必须同步登记，否则该处置的实收会重新进查单队列。
// payment/gormstore 不能引用 gptrecharge 包，因此这里直接读源码，同时钉住两件事：
// 常量值与对方枚举逐字一致、常量确实进了 disposed 列表（只定义不使用不算数）。
func TestOrphanScanCoversEverySettledDisposition(t *testing.T) {
	path := filepath.Join("..", "..", "infrastructure", "gormstore", "payment_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read payment store: %v", err)
	}
	source := string(raw)
	const (
		startMarker = "disposed := []string{"
	)
	begin := strings.Index(source, startMarker)
	if begin < 0 {
		t.Fatalf("orphan scan must build a disposed disposition list")
	}
	begin += len(startMarker)
	end := strings.Index(source[begin:], "}")
	if end < 0 {
		t.Fatalf("disposed disposition list is not terminated")
	}
	block := source[begin : begin+end]

	settled := map[string]string{
		"receiptDispositionAttributed":      gptdomain.ReceiptDispositionAttributed,
		"receiptDispositionException":       gptdomain.ReceiptDispositionException,
		"receiptDispositionRefunded":        gptcontract.ReceiptDispositionRefunded,
		"receiptDispositionReversed":        gptcontract.ReceiptDispositionReversed,
		"receiptDispositionPartialReversed": gptcontract.ReceiptDispositionPartialReversed,
		"receiptDispositionRefundCancelled": gptcontract.ReceiptDispositionRefundCancelled,
	}
	for ident, value := range settled {
		if !strings.Contains(block, ident) {
			t.Fatalf("disposed list must include %s (settled disposition %q)", ident, value)
		}
		// gofmt 会把 const 块的对齐补齐成多空格，这里按 token 而不是逐字匹配。
		declaration := regexp.QuoteMeta(ident) + `\s*=\s*"` + regexp.QuoteMeta(value) + `"`
		if !regexp.MustCompile(declaration).MatchString(source) {
			t.Fatalf("payment store must declare %q verbatim from the gptrecharge enum", declaration)
		}
	}
	if strings.Contains(block, "receiptDispositionPendingEvidence") ||
		strings.Contains(source, "\""+gptdomain.ReceiptDispositionPendingEvidence+"\"") {
		t.Fatalf("pending_evidence must stay scannable and never be registered as disposed")
	}
}

// TestReceiptSelfConflictBoundaryIsExceptionOnly 缺陷 N10 复审 O6：
// "异常/重复款行自证差异"这条短路必须只对 exception 生效。放宽成"非 attributed"时
// pending_evidence 也会被误送进来——该处置在更早处已被摘出转正，走到这里只会把
// 一条待核行当成主款差异处理。此前没有任何用例能区分这两种写法（M3 打不红）。
func TestReceiptSelfConflictBoundaryIsExceptionOnly(t *testing.T) {
	cases := []struct {
		disposition string
		want        bool
	}{
		{gptdomain.ReceiptDispositionException, true},
		{gptdomain.ReceiptDispositionAttributed, false},
		{gptdomain.ReceiptDispositionPendingEvidence, false},
	}
	for _, tc := range cases {
		if got := receiptSelfConflictApplies(tc.disposition); got != tc.want {
			t.Fatalf("disposition %q: receiptSelfConflictApplies=%v, want %v", tc.disposition, got, tc.want)
		}
	}
}

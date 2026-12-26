package contract

import (
	"testing"

	"github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
)

// TestSameReversalMatchesRecordedFacts 缺陷 N07 契约层验收：只有冲正号、扣回金额、
// 原交易号与币种全部与已登记冲正一致，才算同一笔的重复通知；同号换金额属异事实，
// 不能被当成幂等重放放过。
func TestSameReversalMatchesRecordedFacts(t *testing.T) {
	clawback := money.FromDecimal(decimal.NewFromInt(20))
	refundNo := "REV-1"
	receipt := &domain.Receipt{
		Provider:        "epay",
		MerchantAccount: "merchant-1",
		ChannelTradeNo:  "TRADE-1",
		Currency:        "CNY",
		Amount:          money.FromDecimal(decimal.NewFromInt(100)),
		Disposition:     ReceiptDispositionPartialReversed,
		ChannelRefundNo: &refundNo,
		ReversalAmount:  &clawback,
	}
	proof := func(amount int64, tradeNo, currency, channelRefundNo string) RefundProof {
		no := channelRefundNo
		return RefundProof{
			OriginalTradeNo: tradeNo,
			Amount:          money.FromDecimal(decimal.NewFromInt(amount)),
			Currency:        currency,
			ChannelRefundNo: &no,
		}
	}

	t.Run("same_facts_is_replay", func(t *testing.T) {
		if !proof(20, "TRADE-1", "CNY", "REV-1").SameReversal(receipt) {
			t.Fatal("identical reversal must be treated as replay")
		}
	})
	t.Run("same_refund_no_changed_amount_is_conflict", func(t *testing.T) {
		if proof(100, "TRADE-1", "CNY", "REV-1").SameReversal(receipt) {
			t.Fatal("same refund no with changed amount must not be replay")
		}
	})
	t.Run("same_refund_no_other_trade_is_conflict", func(t *testing.T) {
		if proof(20, "TRADE-2", "CNY", "REV-1").SameReversal(receipt) {
			t.Fatal("same refund no against another trade must not be replay")
		}
	})
	t.Run("same_refund_no_other_currency_is_conflict", func(t *testing.T) {
		if proof(20, "TRADE-1", "USD", "REV-1").SameReversal(receipt) {
			t.Fatal("same refund no with other currency must not be replay")
		}
	})
	t.Run("other_refund_no_is_conflict", func(t *testing.T) {
		if proof(20, "TRADE-1", "CNY", "REV-2").SameReversal(receipt) {
			t.Fatal("different refund no must not be replay")
		}
	})
	t.Run("missing_recorded_amount_is_conflict", func(t *testing.T) {
		// 本次上线前登记的历史冲正只有自由文本、没有独立金额列：无法核对即转人工。
		legacy := *receipt
		legacy.ReversalAmount = nil
		if proof(20, "TRADE-1", "CNY", "REV-1").SameReversal(&legacy) {
			t.Fatal("unrecorded reversal amount must not be treated as replay")
		}
	})
	t.Run("missing_refund_no_is_conflict", func(t *testing.T) {
		noNo := proof(20, "TRADE-1", "CNY", "")
		noNo.ChannelRefundNo = nil
		if noNo.SameReversal(receipt) {
			t.Fatal("proof without refund no must not be replay")
		}
	})
}

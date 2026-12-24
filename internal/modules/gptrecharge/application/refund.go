package application

import (
	"strings"

	"github.com/dujiao-next/internal/constants"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

// refundEligibleStatuses 允许进入退款审核（refund_pending）的任务状态。
// 已受理 / 待核验 / 结果不明 / 已成功 / 终态任务一律禁止普通退款。
var refundEligibleStatuses = map[gptdomain.Status]struct{}{
	gptdomain.StatusAwaitingAuth: {},
	gptdomain.StatusQueued:       {},
	gptdomain.StatusManualReview: {},
}

// RefundEligible 判断任务当前状态是否允许发起普通原路退款。
func RefundEligible(task *gptdomain.Task) bool {
	if task == nil {
		return false
	}
	_, ok := refundEligibleStatuses[task.Status]
	return ok
}

// RefundSnapshot 按收款行绑定的该笔支付快照计算退款口径。
//
// 买家承担手续费（customer_surcharge / legacy_customer_surcharge，或历史空策略
// 带正数手续费）：买家实付含加收部分，本金与手续费一并原路退还；商户承担或无手续费：
// 手续费是商户成本，不得加给买家退还。只取该笔 payment_id 快照，不汇总整单其他支付。
func RefundSnapshot(amount, fee decimal.Decimal, feePolicy string) (refundAmount money.Amount, feeRefunded bool, feeRefundAmount money.Amount) {
	zero := money.FromDecimal(decimal.Zero)
	amount = amount.Round(2)
	fee = fee.Round(2)
	buyerBorne := false
	switch strings.TrimSpace(feePolicy) {
	case constants.PaymentFeePolicyCustomerSurcharge, constants.PaymentFeePolicyLegacyCustomerSurcharge:
		buyerBorne = true
	case "":
		if fee.IsPositive() {
			buyerBorne = true
		}
	}
	if buyerBorne && fee.IsPositive() {
		return money.FromDecimal(amount), true, money.FromDecimal(fee)
	}
	return money.FromDecimal(amount), false, zero
}

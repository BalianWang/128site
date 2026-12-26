package contract

import (
	"errors"

	"github.com/shopspring/decimal"
)

// 渠道金额限额的唯一判定口径：付款侧按渠道实体调用 ValidateAmountWithinLimits，
// 下单侧在事务内按锁后最终价调用同一个函数（渠道上下限必须事务外快照，事务内不得
// 读渠道配置——单连接池下跨连接读会自锁）。规则只此一处，双方不得各自复写。
var (
	// ErrAmountBelowChannelMinimum 金额低于渠道下限。
	ErrAmountBelowChannelMinimum = errors.New("payment amount below channel minimum")
	// ErrAmountAboveChannelMaximum 金额高于渠道上限或超出金额字段容量。
	ErrAmountAboveChannelMaximum = errors.New("payment amount above channel maximum")
)

// AmountOverflow20_2 是金额列 decimal(20,2) 的上限，达到即视为超额。
var AmountOverflow20_2 = decimal.NewFromInt(1000000000000000000)

// ValidateAmountWithinLimits 判定金额是否落在渠道限额内；上下限为零值表示不限
// （与渠道配置语义一致）。纯函数，不访问存储，可在数据库事务内安全调用。
func ValidateAmountWithinLimits(amount, minAmount, maxAmount decimal.Decimal) error {
	if amount.GreaterThanOrEqual(AmountOverflow20_2) {
		return ErrAmountAboveChannelMaximum
	}
	if minAmount.GreaterThan(decimal.Zero) && amount.LessThan(minAmount) {
		return ErrAmountBelowChannelMinimum
	}
	if maxAmount.GreaterThan(decimal.Zero) && amount.GreaterThan(maxAmount) {
		return ErrAmountAboveChannelMaximum
	}
	return nil
}

package gptrecharge

import (
	"strings"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	paymentapp "github.com/dujiao-next/internal/modules/payment/application"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"

	"github.com/shopspring/decimal"
)

// validateRechargeChannelForPayment 是"这条渠道能不能收充值的钱"的唯一口径。
// 支付建单（resolveChannel）与前台资格判定（RechargeCollectable）都调它：
// 目录标可售、下单占卡、发起支付三处必须用同一套条件，否则会出现"标着可售、
// 点了能下单，到付款才被拒"（缺陷 N20）。金额限额由调用方另行带入。
func validateRechargeChannelForPayment(cfg Config, channel *paymentdomain.PaymentChannel) error {
	if channel == nil || !channel.IsActive {
		return ErrRechargeChannel
	}
	if strings.EqualFold(channel.ProviderType, constants.PaymentProviderWallet) {
		return ErrRechargeChannel
	}
	if !strings.EqualFold(channel.ProviderType, constants.PaymentProviderEpay) {
		return ErrRechargeChannel
	}
	if !strings.EqualFold(channel.ChannelType, constants.PaymentChannelTypeAlipay) {
		return ErrRechargeChannel
	}

	channelVersion, _ := channel.ConfigJSON["epay_version"].(string)
	if strings.TrimSpace(channelVersion) != strings.TrimSpace(cfg.EpayVersion) {
		logger.Warnw("gpt_recharge channel version mismatch",
			"channel_id", channel.ID, "channel_version", channelVersion, "configured", cfg.EpayVersion)
		return ErrRechargeChannel
	}
	merchantID, _ := channel.ConfigJSON["merchant_id"].(string)
	if strings.TrimSpace(merchantID) == "" {
		return ErrRechargeChannel
	}
	// 网关地址缺失时建单必然发不出去；在这里提前失败，而不是等 create 适配器报错
	// （缺陷 N19 复审 O6）。
	if gatewayURL, _ := channel.ConfigJSON["gateway_url"].(string); strings.TrimSpace(gatewayURL) == "" {
		return ErrRechargeChannel
	}
	// 充值尝试固定 FeePolicyNone（金额即上游应付），带手续费的渠道会让"收款额 ≠ 应付额"，
	// 在上游记账与退款口径上都对不上，因此明确拒绝而不是静默忽略（缺陷 03）。
	// 任何非零费率/固定费都拒绝：负值同样是配置错误，不能当"免费"放行。
	if !channel.FeeRate.Decimal.IsZero() || !channel.FixedFee.Decimal.IsZero() {
		logger.Warnw("gpt_recharge channel carries fee",
			"channel_id", channel.ID, "fee_rate", channel.FeeRate.String(), "fixed_fee", channel.FixedFee.String())
		return ErrRechargeChannel
	}
	targetCurrency, _ := channel.ConfigJSON["target_currency"].(string)
	exchangeRate, _ := channel.ConfigJSON["exchange_rate"].(string)
	if strings.TrimSpace(targetCurrency) != "" || strings.TrimSpace(exchangeRate) != "" {
		logger.Warnw("gpt_recharge channel requires currency conversion", "channel_id", channel.ID)
		return ErrRechargeChannel
	}
	if err := paymentapp.ValidatePaymentCurrencyForChannel(constants.SiteCurrencyDefault, channel); err != nil {
		return ErrRechargeChannel
	}
	return nil
}

// RechargeCollectable 报告"按当前配置，这个金额现在能不能收到钱"：总开关打开、
// 固定渠道已启用、渠道配置齐备且无费率/换算、金额在渠道限额内。目录用它决定
// 是否展示可售，下单用它决定是否允许占卡，与发起支付共用同一条件（缺陷 N20）。
// 币种不属于渠道判定：站点币种由调用方按各自读到的当前设置比较。
func (s *Service) RechargeCollectable(amount decimal.Decimal) error {
	minAmount, maxAmount, err := s.RechargeAmountLimits()
	if err != nil {
		return err
	}
	// 金额限额只在拿到真实金额时判：传零值表示"只判静态资格"；真实金额的限额仍由
	// 目录与发起支付各自带入。规则实现只有一份（paymentcontract.ValidateAmountWithinLimits）。
	if amount.IsPositive() {
		if err := paymentcontract.ValidateAmountWithinLimits(amount.Round(2), minAmount, maxAmount); err != nil {
			return ErrRechargeChannel
		}
	}
	return nil
}

// RechargeAmountLimits 在事务外快照当前渠道的金额上下限（零值表示不限），并完成与
// RechargeCollectable 完全相同的静态资格判定（渠道启用、版本/商户/网关齐备、无费率与
// 换算、CNY）。下单侧需要它是因为限额必须按事务内锁后的最终价判：渠道配置又在事务外
// 才读得到（单连接池下事务内跨连接读会自锁），所以取快照 → 事务内纯规则复核。
func (s *Service) RechargeAmountLimits() (decimal.Decimal, decimal.Decimal, error) {
	if s == nil || !s.cfg.Enabled || s.cfg.EpayChannelID == 0 {
		return decimal.Zero, decimal.Zero, ErrRechargeChannel
	}
	if s.channelStore == nil {
		return decimal.Zero, decimal.Zero, ErrRechargeChannel
	}
	channel, err := s.channelStore.GetByID(s.cfg.EpayChannelID)
	if err != nil || channel == nil {
		return decimal.Zero, decimal.Zero, ErrRechargeChannel
	}
	if err := validateRechargeChannelForPayment(s.cfg, channel); err != nil {
		return decimal.Zero, decimal.Zero, err
	}
	return channel.MinAmount.Decimal, channel.MaxAmount.Decimal, nil
}

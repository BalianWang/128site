package rechargecreator

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

// defaultOutboundTimeout 单次建单外呼上限；与通用支付外呼同量级。
const defaultOutboundTimeout = 20 * time.Second

// 建单适配器错误定义在契约层（缺陷 N19）：应用层必须能区分"明确失败"与
// "结果不明"，所以这些哨兵不能只留在基础设施实现里。这里保留同名别名，
// 既有调用点与测试无需改动。
var (
	// ErrRechargeAttemptInvalid 入参与持久化尝试不一致（订单 / 渠道 / 网关单号 / 渠道快照）。
	ErrRechargeAttemptInvalid = paymentcontract.ErrRechargeAttemptInvalid
	// ErrRechargeAttemptSettled 尝试已成功 / 已替代，不得再外呼或改写。
	ErrRechargeAttemptSettled = paymentcontract.ErrRechargeAttemptSettled
	// ErrRechargeChannelUnavailable 渠道缺失或网关未注册。
	ErrRechargeChannelUnavailable = paymentcontract.ErrRechargeChannelUnavailable
	// ErrRechargeAttemptUpdateFailed 条件回写失败（非"已被接管"类）。
	ErrRechargeAttemptUpdateFailed = paymentcontract.ErrRechargeAttemptUpdateFailed
)

// Options 建单适配器依赖：全部为窄端口，装配层注入。
type Options struct {
	Payments paymentcontract.Store
	Channels paymentcontract.ChannelStore
	Orders   ordercontract.Store
	Registry paymentcontract.GatewayRegistry
}

// Creator 以已持久化的充值支付尝试为基准向上游建单。
//
// 与通用支付建单的四点区别（缺陷 03）：
//  1. 不新建支付行：尝试已落库并对外暴露过网关单号，早到回调可能已认领这一行。
//  2. out_trade_no 用这条尝试的原网关单号，不是业务订单号。
//  3. 回写只条件落到这一行：仍 initiated 且网关单号未变；已成功 / 已替代不覆盖。
//  4. 外呼结果为空视为失败，不在库里留下"无链接尝试"。
type Creator struct {
	payments paymentcontract.Store
	channels paymentcontract.ChannelStore
	orders   ordercontract.Store
	registry paymentcontract.GatewayRegistry
}

// New 构造建单适配器；缺任一依赖即视为装配错误。
func New(opts Options) (*Creator, error) {
	if opts.Payments == nil || opts.Channels == nil || opts.Orders == nil || opts.Registry == nil {
		return nil, ErrRechargeChannelUnavailable
	}
	return &Creator{
		payments: opts.Payments,
		channels: opts.Channels,
		orders:   opts.Orders,
		registry: opts.Registry,
	}, nil
}

// rechargeCreateRejectedCode 网关明确未受理建单时写入的受控异常码（不含上游原文）。
const rechargeCreateRejectedCode = "create_rejected_by_gateway"

// rejectedBeforeAcceptance 判断错误是否属于"请求已被网关明确拒绝、不可能建单"。
// 只收这类语义明确的错误；网络与响应解析类错误一律当结果不明，避免把"可能已建单"
// 误判成失败后重复建单（缺陷 N19）。
func rejectedBeforeAcceptance(err error) bool {
	return errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) ||
		errors.Is(err, paymentcontract.ErrGatewayAuthFailed) ||
		errors.Is(err, paymentcontract.ErrGatewaySignatureInvalid) ||
		errors.Is(err, paymentcontract.ErrGatewayUnsupportedChannel) ||
		errors.Is(err, paymentcontract.ErrGatewayProviderNotFound) ||
		// 上游明确拒单（失败码且无回单号）：契约可证实没建单，可以结束尝试让买家重试。
		// 解析失败 / 超时 / 回执自相矛盾仍在上面之外，一律当结果不明（缺陷 N19）。
		errors.Is(err, paymentcontract.ErrGatewayRejected)
}

// markAttemptRejected 把"网关明确未受理"的尝试 CAS 成失败；已被回调接管或网关单号
// 已变的记录绝不覆盖（失败写入是尽力而为，失败不影响把错误上报给调用方）。
func (c *Creator) markAttemptRejected(paymentID uint, gatewayNo string) {
	_ = c.payments.WithinTransaction(func(tx paymentcontract.Transaction) error {
		current, err := tx.Payments().GetByIDForUpdate(paymentID)
		if err != nil || current == nil {
			return ErrRechargeAttemptUpdateFailed
		}
		if current.Status != constants.PaymentStatusInitiated ||
			strings.TrimSpace(current.GatewayOrderNo) != gatewayNo {
			return ErrRechargeAttemptSettled
		}
		current.Status = constants.PaymentStatusFailed
		current.ExceptionCode = rechargeCreateRejectedCode
		current.UpdatedAt = time.Now()
		return tx.Payments().Update(current)
	})
}

// configString 读取配置 / 快照里的字符串字段（去首尾空白）。
func configString(config jsonmap.JSON, key string) string {
	if config == nil {
		return ""
	}
	value, _ := config[key].(string)
	return strings.TrimSpace(value)
}

// CreateRechargePayment 以原网关单号建单并条件回写原尝试。
func (c *Creator) CreateRechargePayment(ctx context.Context, input paymentcontract.RechargeCreateInput) (paymentcontract.PaymentStart, error) {
	gatewayNo := strings.TrimSpace(input.GatewayOrderNo)
	if input.OrderID == 0 || input.PaymentID == 0 || gatewayNo == "" {
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptInvalid
	}

	payment, err := c.payments.GetByID(input.PaymentID)
	if err != nil || payment == nil {
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptInvalid
	}
	if payment.OrderID != input.OrderID || payment.ChannelID != input.ChannelID {
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptInvalid
	}
	if strings.TrimSpace(payment.GatewayOrderNo) != gatewayNo {
		// 网关单号是身份：与持久化事实不一致时拒绝外呼，避免建单落到另一条尝试。
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptInvalid
	}
	if payment.Status != constants.PaymentStatusInitiated {
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptSettled
	}

	channel, err := c.channels.GetByID(payment.ChannelID)
	if err != nil || channel == nil {
		return paymentcontract.PaymentStart{}, ErrRechargeChannelUnavailable
	}
	// 建单前复核渠道身份（缺陷 N19）：渠道记录可能与尝试快照已经分叉——渠道被改指到
	// 另一个商户 / 版本 / 网关后，用当前配置外呼就等于把"旧身份签发的尝试"发给新商户
	// 建单，回调和查单都会对不上，钱也会落到错的商户。
	if channel.ID != payment.ChannelID ||
		!strings.EqualFold(channel.ProviderType, payment.ProviderType) ||
		!strings.EqualFold(channel.ChannelType, payment.ChannelType) {
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptInvalid
	}
	if payment.PaymentAttemptKey == nil || strings.TrimSpace(*payment.PaymentAttemptKey) != gatewayNo {
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptInvalid
	}
	currentMerchant := configString(channel.ConfigJSON, "merchant_id")
	currentVersion := configString(channel.ConfigJSON, "epay_version")
	currentGateway := configString(channel.ConfigJSON, "gateway_url")
	if currentMerchant == "" || currentVersion == "" || currentGateway == "" {
		// 身份信息不全就不外呼：宁可失败，也不要拿残缺身份去发一笔真钱。
		return paymentcontract.PaymentStart{}, ErrRechargeChannelUnavailable
	}
	if configString(payment.ProviderPayload, "merchant_id") != currentMerchant ||
		configString(payment.ProviderPayload, "epay_version") != currentVersion ||
		configString(payment.ProviderPayload, "gateway_url") != currentGateway {
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptInvalid
	}
	order, err := c.orders.GetByID(input.OrderID)
	if err != nil || order == nil {
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptInvalid
	}
	if order.BizType != constants.FulfillmentTypeGPTRecharge {
		// 通用订单必须走通用支付入口；充值尝试不得给普通订单建单。
		return paymentcontract.PaymentStart{}, ErrRechargeAttemptInvalid
	}
	provider, ok := c.registry.Lookup(channel.ProviderType, channel.ChannelType)
	if !ok {
		return paymentcontract.PaymentStart{}, ErrRechargeChannelUnavailable
	}

	extra := jsonmap.JSON{}
	if interactionMode := strings.TrimSpace(channel.InteractionMode); interactionMode != "" {
		extra["interaction_mode"] = interactionMode
	}
	extra["order_user_key"] = orderUserKey(order)

	// 商户外呼不跟随请求生命周期：买家断线/关页不应打断已在途的建单。
	outboundCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultOutboundTimeout)
	defer cancel()

	result, err := provider.CreatePayment(outboundCtx, channel.ConfigJSON, paymentcontract.GatewayCreateInput{
		PaymentID: payment.ID,
		OrderID:   order.ID,
		// 充值只认原网关单号：回调按它定位尝试，换成业务单号会让早到回调认领失败。
		OrderNo:        gatewayNo,
		Subject:        strings.TrimSpace(order.OrderNo),
		Amount:         payment.Amount,
		Currency:       payment.Currency,
		ClientIP:       strings.TrimSpace(input.ClientIP),
		ChannelType:    channel.ChannelType,
		Extra:          extra,
		ReturnURLQuery: rechargeReturnQuery(order.OrderNo),
	})
	if err != nil {
		if rejectedBeforeAcceptance(err) {
			// 网关明确没受理（配置 / 鉴权 / 签名 / 渠道不支持）：这类失败不可能在网关侧
			// 建过单，把尝试 CAS 成失败并标注受控异常码。买家下次点击就不会再复用这条
			// 尝试，而会新建一条拿到新链接——否则只会永远停在"处理中"（缺陷 N19）。
			c.markAttemptRejected(payment.ID, gatewayNo)
			return paymentcontract.PaymentStart{}, fmt.Errorf("%w: %w", paymentcontract.ErrRechargeCreateRejected, err)
		}
		// 网络中断 / 响应不可解析：网关可能已经建过单，属"结果不明"，
		// 由调用方按原网关单号查证，绝不在这里下"失败"结论。
		return paymentcontract.PaymentStart{}, err
	}
	if result == nil {
		// 空结果不能当成"已建单但没有链接"：否则库里会留下无链接尝试。
		return paymentcontract.PaymentStart{}, paymentcontract.ErrGatewayResponseInvalid
	}

	start := paymentcontract.PaymentStart{
		PaymentID:      payment.ID,
		GatewayOrderNo: gatewayNo,
		Status:         constants.PaymentStatusPending,
		PayURL:         strings.TrimSpace(result.RedirectURL),
		QRCode:         strings.TrimSpace(result.QRCodeURL),
	}
	// 渠道流水只接受网关真正返回的值。跳转 / 二维码建单在创建时没有渠道 trade_no，
	// 这里必须留空，由首次可信证据绑定；把本站 out_trade_no 写进 ProviderRef 会让
	// 之后的真实流水被判成"原交易号被改"（缺陷 N01）。
	providerRef := strings.TrimSpace(result.ProviderRef)

	writeErr := c.payments.WithinTransaction(func(tx paymentcontract.Transaction) error {
		current, err := tx.Payments().GetByIDForUpdate(payment.ID)
		if err != nil {
			return ErrRechargeAttemptUpdateFailed
		}
		if current == nil {
			return ErrRechargeAttemptUpdateFailed
		}
		if current.Status != constants.PaymentStatusInitiated ||
			strings.TrimSpace(current.GatewayOrderNo) != gatewayNo {
			return ErrRechargeAttemptSettled
		}
		current.PayURL = start.PayURL
		current.QRCode = start.QRCode
		if providerRef != "" {
			// 绝不回写空值：并发回调可能已抢先绑定真实渠道流水。
			current.ProviderRef = providerRef
		}
		if result.Payload != nil {
			payload := jsonmap.JSON{}
			for k, v := range result.Payload {
				payload[k] = v
			}
			if current.ProviderPayload != nil {
				for k, v := range current.ProviderPayload {
					if _, exists := payload[k]; !exists {
						payload[k] = v
					}
				}
			}
			current.ProviderPayload = payload
		}
		current.Status = constants.PaymentStatusPending
		current.UpdatedAt = time.Now()
		if err := tx.Payments().Update(current); err != nil {
			return ErrRechargeAttemptUpdateFailed
		}
		return nil
	})
	if writeErr != nil {
		if errors.Is(writeErr, ErrRechargeAttemptSettled) {
			// 已被回调 / 钱包支付接管：不覆盖，本次请求仍拿到链接（只对本次有效）。
			return start, nil
		}
		return paymentcontract.PaymentStart{}, writeErr
	}
	return start, nil
}

// rechargeReturnQuery 充值回跳只带 biz_type 与本站订单号，不带任何身份标识。
func rechargeReturnQuery(orderNo string) map[string]string {
	params := map[string]string{"biz_type": constants.FulfillmentTypeGPTRecharge}
	if trimmed := strings.TrimSpace(orderNo); trimmed != "" {
		params["order_no"] = trimmed
	}
	return params
}

// orderUserKey 为 tokenpay 之类的网关注入稳定用户标识；其余适配器忽略。
// 充值父单允许游客下单，游客统一为 guest。
func orderUserKey(order *orderdomain.Order) string {
	if order == nil || order.UserID == 0 {
		return "guest"
	}
	return "user-" + strconv.FormatUint(uint64(order.UserID), 10)
}

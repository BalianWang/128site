package contract

import "errors"

var (
	ErrGatewayConfigInvalid   = errors.New("payment provider config invalid")
	ErrGatewayRequestFailed   = errors.New("payment provider request failed")
	ErrGatewayResponseInvalid = errors.New("payment provider response invalid")
	// ErrRechargeOrderUnpaid 是查单成功且归属字段一致时，渠道明确声明订单尚未支付的状态。
	// 它只用于关单前查证判定"明确未付"，不得被当成已收款证据。
	ErrRechargeOrderUnpaid = errors.New("payment provider reports order unpaid")
	// ErrGatewayRejected 上游明确拒单、契约可证实未建单（区别于"结果不明"：
	// 后者禁止重开，否则上游可能多出一笔可支付订单）。
	ErrGatewayRejected           = errors.New("payment provider rejected the request")
	ErrGatewaySignatureInvalid   = errors.New("payment provider signature invalid")
	ErrGatewayAuthFailed         = errors.New("payment provider auth failed")
	ErrGatewayUnsupportedChannel = errors.New("payment channel type not supported by provider")
	ErrGatewayProviderNotFound   = errors.New("payment provider not found in registry")
)

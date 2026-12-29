package epayadapter

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/dujiao-next/internal/constants"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	gatewaycommon "github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/common"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/epay"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

// rechargeAmountPattern 限定原始十进制文本：整数或最多两位小数，不允许指数、
// 正负号或前导表述；金额必须再经 decimal 精确解析为正数。
var rechargeAmountPattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]{1,2})?$`)

const rechargeEvidenceCurrency = "CNY"

// rechargeQueryStatusPaid 是易支付主动查单返回的已付状态码。
const rechargeQueryStatusPaid = 1

// rechargeQueryStatusUnpaid 是易支付主动查单明确返回的未付状态码。
const rechargeQueryStatusUnpaid = 0

// VerifyRecharge 实现 paymentcontract.EpayRechargeVerifier。
// 版本必须是渠道显式配置且可识别的版本（v1 MD5 / v2 RSA），未知版本拒绝，
// 不自动探测或降级。字段缺失、通道不符、状态未知、金额非法或存在重复/歧义字段时
// 只返回错误，证据进待核，不产生履约资格。
func (a *epayAdapter) VerifyRecharge(raw jsonmap.JSON, form map[string][]string) (paymentcontract.EpayEvidence, error) {
	cfg, err := epay.ParseConfig(raw)
	if err != nil {
		return paymentcontract.EpayEvidence{}, mapEpayError(err)
	}
	if err := epay.ValidateConfig(cfg); err != nil {
		return paymentcontract.EpayEvidence{}, mapEpayError(err)
	}
	proofKind, ok := rechargeCallbackProof(cfg.EpayVersion)
	if !ok {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: unknown epay version %q", paymentcontract.ErrGatewayConfigInvalid, cfg.EpayVersion)
	}
	cfg.HTTPClient = a.httpClient

	if err := rejectRechargeAmbiguousForm(form); err != nil {
		return paymentcontract.EpayEvidence{}, err
	}

	if err := epay.VerifyCallback(cfg, form); err != nil {
		return paymentcontract.EpayEvidence{}, mapEpayError(err)
	}
	if err := epay.VerifyCallbackOwnership(cfg, form); err != nil {
		return paymentcontract.EpayEvidence{}, mapEpayError(err)
	}

	pid := gatewaycommon.FormValue(form, "pid")
	outTradeNo := gatewaycommon.FormValue(form, "out_trade_no")
	tradeNo := gatewaycommon.FormValue(form, "trade_no")
	payType := gatewaycommon.FormValue(form, "type")
	tradeStatus := gatewaycommon.FormValue(form, "trade_status")
	moneyRaw := gatewaycommon.FormValue(form, "money")

	// trade_no 允许为空：缺渠道交易号的可信通知由服务层落待核证据行（指纹去重），
	// 不在适配器层提前拒绝；其余字段为回调硬事实。
	switch "" {
	case pid, outTradeNo, payType, tradeStatus, moneyRaw:
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: epay recharge callback missing required field", paymentcontract.ErrGatewayResponseInvalid)
	}
	if !strings.EqualFold(payType, constants.PaymentChannelTypeAlipay) {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: epay recharge channel type %q", paymentcontract.ErrGatewayResponseInvalid, payType)
	}
	// 适配器只做"这一个状态值是否属于已完成类"的粗筛，判定成功语义不在这里：
	// ZPay 契约只有 TRADE_SUCCESS 算成功（文档 237/505 行），TRADE_FINISHED 是支付宝
	// 原生语义。放行"已完成类"状态是为了让应用层能落待核证据行，而不是把它当成功
	// 入账（缺陷 18）；未付款 / 已关闭状态仍在此拒绝。
	if tradeStatus != constants.EpayTradeStatusSuccess && tradeStatus != constants.AlipayTradeStatusFinished {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: epay recharge trade status %q", paymentcontract.ErrGatewayResponseInvalid, tradeStatus)
	}
	if err := validateRechargeAmount(moneyRaw); err != nil {
		return paymentcontract.EpayEvidence{}, err
	}

	return paymentcontract.EpayEvidence{
		MerchantID:     pid,
		GatewayOrderNo: outTradeNo,
		TradeNo:        tradeNo,
		PaymentType:    payType,
		AmountRaw:      moneyRaw,
		Currency:       rechargeEvidenceCurrency,
		Source:         paymentcontract.EpayEvidenceSourceCallback,
		ProofKind:      proofKind,
		Status:         tradeStatus,
	}, nil
}

// QueryRecharge 实现 paymentcontract.EpayRechargeVerifier。
// 复用渠道配置版本对应的查单接口，只按 out_trade_no 查询，不依赖第三方交易号；
// 版本未知拒绝，不自动探测或降级。查单证据等级为 HTTPS + pid/key 鉴权 + 字段一致性，
// 不声称响应已验签；禁止用 QueryPayerIP 的布尔值代替支付核验。
func (a *epayAdapter) QueryRecharge(ctx context.Context, raw jsonmap.JSON, gatewayNo string) (paymentcontract.EpayEvidence, error) {
	cfg, err := epay.ParseConfig(raw)
	if err != nil {
		return paymentcontract.EpayEvidence{}, mapEpayError(err)
	}
	if err := epay.ValidateConfig(cfg); err != nil {
		return paymentcontract.EpayEvidence{}, mapEpayError(err)
	}
	proofKind, ok := rechargeQueryProof(cfg.EpayVersion)
	if !ok {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: unknown epay version %q", paymentcontract.ErrGatewayConfigInvalid, cfg.EpayVersion)
	}
	gatewayNo = strings.TrimSpace(gatewayNo)
	if gatewayNo == "" {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: gateway order no is required", paymentcontract.ErrGatewayConfigInvalid)
	}
	if err := requireRechargeGatewayURL(cfg.GatewayURL); err != nil {
		return paymentcontract.EpayEvidence{}, err
	}
	cfg.HTTPClient = a.httpClient

	res, err := epay.QueryOrder(ctx, cfg, epay.QueryInput{OutTradeNo: gatewayNo})
	if err != nil {
		// 查单 URL 含 key：错误只返回分类后的通用哨兵，不回传网关原始错误原文、URL 或 key。
		switch {
		case errors.Is(err, epay.ErrRequestFailed):
			return paymentcontract.EpayEvidence{}, paymentcontract.ErrGatewayRequestFailed
		case errors.Is(err, epay.ErrSignatureInvalid):
			return paymentcontract.EpayEvidence{}, paymentcontract.ErrGatewaySignatureInvalid
		default:
			return paymentcontract.EpayEvidence{}, paymentcontract.ErrGatewayResponseInvalid
		}
	}

	if strings.TrimSpace(res.OutTradeNo) != gatewayNo {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: epay recharge out_trade_no mismatch", paymentcontract.ErrGatewayResponseInvalid)
	}
	if strings.TrimSpace(res.MerchantID) != strings.TrimSpace(cfg.MerchantID) {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: epay recharge pid mismatch", paymentcontract.ErrGatewayResponseInvalid)
	}
	if !strings.EqualFold(res.ChannelType, constants.PaymentChannelTypeAlipay) {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: epay recharge channel type %q", paymentcontract.ErrGatewayResponseInvalid, res.ChannelType)
	}
	// 归属字段全部一致后，status=0 是渠道对"该单未支付"的明确答复（此时 trade_no 为空属正常）。
	// 关单前查证可据此判定未付；其他未知状态仍按结论不明 fail-closed。
	if res.Status == rechargeQueryStatusUnpaid {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: gateway order %s", paymentcontract.ErrRechargeOrderUnpaid, gatewayNo)
	}
	if res.Status != rechargeQueryStatusPaid {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: epay recharge query status %d", paymentcontract.ErrGatewayResponseInvalid, res.Status)
	}
	tradeNo := strings.TrimSpace(res.TradeNo)
	if tradeNo == "" {
		return paymentcontract.EpayEvidence{}, fmt.Errorf("%w: epay recharge query missing trade_no", paymentcontract.ErrGatewayResponseInvalid)
	}
	if err := validateRechargeAmount(res.Money); err != nil {
		return paymentcontract.EpayEvidence{}, err
	}

	return paymentcontract.EpayEvidence{
		MerchantID:     strings.TrimSpace(res.MerchantID),
		GatewayOrderNo: strings.TrimSpace(res.OutTradeNo),
		TradeNo:        tradeNo,
		PaymentType:    strings.TrimSpace(res.ChannelType),
		AmountRaw:      strings.TrimSpace(res.Money),
		Currency:       rechargeEvidenceCurrency,
		Source:         paymentcontract.EpayEvidenceSourceQuery,
		ProofKind:      proofKind,
		Status:         constants.EpayTradeStatusSuccess,
	}, nil
}

// rechargeCallbackProof 按渠道配置版本映射回调证据等级；未知版本返回 ok=false。
func rechargeCallbackProof(version string) (string, bool) {
	switch version {
	case epay.VersionV1:
		return paymentcontract.EpayProofCallbackMD5Signed, true
	case epay.VersionV2:
		return paymentcontract.EpayProofCallbackRSASigned, true
	}
	return "", false
}

// rechargeQueryProof 按渠道配置版本映射查单证据等级；未知版本返回 ok=false。
func rechargeQueryProof(version string) (string, bool) {
	switch version {
	case epay.VersionV1:
		return paymentcontract.EpayProofQueryKeyAuthenticated, true
	case epay.VersionV2:
		return paymentcontract.EpayProofQueryRSASigned, true
	}
	return "", false
}

// rejectRechargeAmbiguousForm 拒绝同一关键字段重复出现（多值）造成的歧义。
func rejectRechargeAmbiguousForm(form map[string][]string) error {
	for key, values := range form {
		if len(values) > 1 {
			return fmt.Errorf("%w: duplicate epay recharge field %q", paymentcontract.ErrGatewayResponseInvalid, key)
		}
	}
	return nil
}

// validateRechargeAmount 按原始十进制文本校验正额，最多两位小数；
// 不经 float64，不先四舍五入。精确应付金额比对由业务层在订单快照上完成。
func validateRechargeAmount(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if !rechargeAmountPattern.MatchString(trimmed) {
		return fmt.Errorf("%w: invalid epay recharge money %q", paymentcontract.ErrGatewayResponseInvalid, trimmed)
	}
	amount, err := decimal.NewFromString(trimmed)
	if err != nil || amount.LessThanOrEqual(decimal.Zero) {
		return fmt.Errorf("%w: non-positive epay recharge money %q", paymentcontract.ErrGatewayResponseInvalid, trimmed)
	}
	return nil
}

// requireRechargeGatewayURL 限定服务端查单请求只发往 HTTPS 原站，不提供任何
// 回环或明文豁免；本地联调由测试装配注入信任自签证书的客户端对接 TLS 测试服务。
func requireRechargeGatewayURL(rawURL string) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.Scheme != "https" {
		return fmt.Errorf("%w: epay gateway url must be https", paymentcontract.ErrGatewayConfigInvalid)
	}
	return nil
}

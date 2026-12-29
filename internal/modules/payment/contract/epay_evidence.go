package contract

import (
	"time"

	"context"
	"errors"

	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

// ErrRechargeEvidencePending 可信证据已登记为待核（pending_evidence）：尚未归单、
// 不产生履约资格，与"本地确无此支付尝试"区分。调用方应按待核告警出口处理，
// 不得当作未找到支付直接静默丢弃。
var ErrRechargeEvidencePending = errors.New("gpt recharge evidence pending review")

// 易支付充值证据来源。
const (
	EpayEvidenceSourceCallback = "callback"
	EpayEvidenceSourceQuery    = "query"
)

// 实收行审计原因（只落原因标签，不写 IP 明文）。
const (
	// EpayAuditIPEvidenceAbsent 证据未携带付款人 IP；固定充值渠道关闭 IP 一致性校验，
	// 缺 IP 不阻断履约，仅留审计原因。缺 IP 不得当作可履约证明。
	EpayAuditIPEvidenceAbsent = "ip_evidence_absent"
)

// 易支付充值证据等级（proof kind）。下游按 ProofKind 区分证据取得方式与可履约等级：
// key 鉴权查单不等同于响应已验签。
const (
	// EpayProofCallbackMD5Signed 回调经 MD5（参数名 ASCII 排序串 + 商户密钥）验签通过。
	EpayProofCallbackMD5Signed = "callback_md5_signed"
	// EpayProofCallbackRSASigned 预留：V2 RSA 回调验签通过。
	EpayProofCallbackRSASigned = "callback_rsa_signed"
	// EpayProofQueryKeyAuthenticated 主动查单：HTTPS + pid/key 鉴权 + 字段一致性。
	// 该渠道查单响应无 sign，不做响应验签；证据等级是"key 鉴权归属"，不是"已验签"。
	EpayProofQueryKeyAuthenticated = "query_key_authenticated"
	// EpayProofQueryRSASigned 预留：V2 RSA 查单响应验签通过。
	EpayProofQueryRSASigned = "query_rsa_signed"
)

// EpayEvidence 是易支付充值收款的可核验证据。所有字段均为字符串，
// AmountRaw 保留网关返回的原始十进制文本，不在适配器层做四舍五入或浮点转换。
//
// ProofKind 标明证据取得方式与等级，取值见上方常量；下游必须按 ProofKind 区分
// 回调验签与 key 鉴权查单，不得把 query_key_authenticated 当作已验签证据。
//
// Status 语义随 Source 不同：Source=callback 时是网关回调原始状态串；
// Source=query 时是适配器合成的已付成功标记（不是网关原始状态）。
// 下游不得跨来源比对 Status 字段，是否履约以 Source 无关的收款事实为准。
type EpayEvidence struct {
	MerchantID     string
	GatewayOrderNo string
	TradeNo        string
	PaymentType    string
	AmountRaw      string
	Currency       string
	Source         string
	ProofKind      string
	Status         string
	// PayerIP 是渠道回传的付款人 IP 明文；易支付回调/查单当前不回传该字段，
	// 留空时实收行只记录审计原因标签，不在库内写入任何 IP 明文。
	PayerIP string
}

// EpayRechargeVerifier 是充值专用的易支付验款能力。两条路径都只在版本与配置一致、
// 归属、支付方式与状态校验通过后产出证据；证据不完整或存在歧义时返回错误，
// 进入待核，不得自动履约或退款。
type EpayRechargeVerifier interface {
	// VerifyRecharge 校验同步/异步回调表单，产出充值收款证据。
	VerifyRecharge(raw jsonmap.JSON, form map[string][]string) (EpayEvidence, error)
	// QueryRecharge 按网关单号主动查单（不依赖第三方交易号），产出充值收款证据。
	QueryRecharge(ctx context.Context, raw jsonmap.JSON, gatewayNo string) (EpayEvidence, error)
}

// RechargeReceiptApplier 充值实收归属与漏回调补扫的应用端口，由充值收款服务实现。
// 两条证据路径（回调验签 / key 鉴权查单）共用同一验款事务与归属规则。
type RechargeReceiptApplier interface {
	// ApplyRechargeReceipt 在同一事务内完成证据复核、实收归属（或可信异常登记），
	// 返回事务内锁定的支付尝试；失败时事务整体回滚，调用方不得据此确认收款。
	ApplyRechargeReceipt(ctx context.Context, evidence EpayEvidence) (*paymentdomain.Payment, error)
	// RecheckRechargePayment 按既有支付尝试的持久化网关单号主动查单并复用实收事务；
	// 查单结果不明时返回错误，调用方不得据此确认收款。
	RecheckRechargePayment(ctx context.Context, paymentID uint) error
}

// PaymentStart 是充值支付尝试对授权买家返回的最小视图：只含尝试标识、当前状态与
// 经校验的支付入口。Processing=true 表示网关尚未返回可跳转链接（处理中），
// 前端不得再生成第二条链接。
// RechargeCreateInput 以已持久化的充值支付尝试为基准请求上游建单。
// 必须携带原尝试标识与原网关单号：建单只能用这条尝试的 out_trade_no，
// 回写也只能落到这一行（缺陷 03）。
type RechargeCreateInput struct {
	OrderID        uint
	PaymentID      uint
	ChannelID      uint
	GatewayOrderNo string
	ClientIP       string
}

type PaymentStart struct {
	PaymentID       uint       `json:"payment_id"`
	GatewayOrderNo  string     `json:"gateway_order_no"`
	Status          string     `json:"status"`
	PayURL          string     `json:"pay_url"`
	QRCode          string     `json:"qr_code"`
	Processing      bool       `json:"processing"`
	InteractionMode string     `json:"interaction_mode,omitempty"`
	CreatedAt       *time.Time `json:"created_at,omitempty"`
}

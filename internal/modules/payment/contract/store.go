package contract

import (
	"errors"
	"time"

	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
)

// ErrRechargeAttemptAmbiguous 表示同一完整网关单号匹配到多条本地支付记录；
// 不得按最新记录或商城订单号认领，须冻结人工核查。
var ErrRechargeAttemptAmbiguous = errors.New("recharge payment attempt ambiguous")

// 充值支付尝试的建单适配器错误：应用层要据此区分"明确失败"与"结果不明"，
// 因此必须放在契约层，而不是只存在于基础设施实现里（缺陷 N19）。
var (
	// ErrRechargeAttemptInvalid 入参与持久化尝试不一致（订单 / 渠道 / 网关单号 / 渠道快照）。
	ErrRechargeAttemptInvalid = errors.New("recharge payment attempt invalid")
	// ErrRechargeAttemptSettled 尝试已成功 / 已替代，不得再外呼或改写。
	ErrRechargeAttemptSettled = errors.New("recharge payment attempt already settled")
	// ErrRechargeChannelUnavailable 渠道缺失或网关未注册。
	ErrRechargeChannelUnavailable = errors.New("recharge payment channel unavailable")
	// ErrRechargeAttemptUpdateFailed 条件回写失败（非"已被接管"类）。
	ErrRechargeAttemptUpdateFailed = errors.New("recharge payment attempt update failed")
	// ErrRechargeCreateRejected 网关明确没受理建单请求（配置 / 鉴权 / 签名 / 渠道不支持）：
	// 这类失败不可能在网关侧建过单，尝试已被置为失败，属"明确失败"而非"结果不明"。
	ErrRechargeCreateRejected = errors.New("recharge payment create rejected by gateway")
)

// Store 是支付记录持久化与事务边界。
type Store interface {
	Create(payment *paymentdomain.Payment) error
	Update(payment *paymentdomain.Payment) error
	GetByID(id uint) (*paymentdomain.Payment, error)
	GetByIDs(ids []uint) ([]paymentdomain.Payment, error)
	GetByGatewayOrderNo(gatewayOrderNo string) (*paymentdomain.Payment, error)
	GetLatestByProviderRef(providerRef string) (*paymentdomain.Payment, error)
	ListByOrderID(orderID uint) ([]paymentdomain.Payment, error)
	GetLatestPendingByOrder(orderID uint, now time.Time) (*paymentdomain.Payment, error)
	GetLatestPendingByOrderChannel(orderID, channelID uint, now time.Time) (*paymentdomain.Payment, error)
	SupersedePendingByOrderID(orderID, replacementPaymentID uint, supersededAt time.Time) (int64, error)
	ExpirePendingByOrderIDs(orderIDs []uint, expiredAt time.Time) (int64, error)
	ListAdmin(filter ListFilter) ([]paymentdomain.Payment, int64, error)
	GetByIDForUpdate(id uint) (*paymentdomain.Payment, error)
	WithinTransaction(fn func(Transaction) error) error
}

// RechargePaymentLookup 是充值专用支付尝试反查窄端口。与通用 GetByGatewayOrderNo
// 隔离：按完整网关单号最多读取两行，仅当存在唯一且未删除的有效记录时返回；
// 零条或多条均视为歧义拒绝，禁止回退按商城订单号或最新记录认领。
type RechargePaymentLookup interface {
	FindRechargeAttempt(gatewayNo string) (*paymentdomain.Payment, error)
	// ListOrphanRechargePayments 按主键游标分页列出已成功但仍需核实归属的充值支付：
	// 这笔支付没有任何已裁决收款行：归属（attributed）、异常登记（exception）、
	// 已退（refunded）、冲正（reversed）、部分冲正（partial_reversed）与退款终止
	// （refund_cancelled）都算已有结论。只登记 pending_evidence 的仍算待核，照常列出。
	// afterID 为上一页最后一条主键，limit 为页大小。
	ListOrphanRechargePayments(afterID uint, limit int) ([]paymentdomain.Payment, error)
}

// ChannelStore 是支付渠道配置持久化端口。
type ChannelStore interface {
	Create(channel *paymentdomain.PaymentChannel) error
	Update(channel *paymentdomain.PaymentChannel) error
	Delete(id uint) error
	GetByID(id uint) (*paymentdomain.PaymentChannel, error)
	ListByIDs(ids []uint) ([]paymentdomain.PaymentChannel, error)
	List(filter ChannelListFilter) ([]paymentdomain.PaymentChannel, int64, error)
}

// Transaction 复用订单工作单元的全部领域端口，并追加支付聚合。
// 应用层只接触端口，不感知 GORM 事务句柄。
type Transaction interface {
	ordercontract.Transaction
	Payments() Store
	PaymentChannels() ChannelStore
}

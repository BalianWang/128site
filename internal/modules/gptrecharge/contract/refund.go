package contract

import (
	"errors"
	"strings"
	"time"

	"github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/shared/money"
)

// 收款行退款处置状态。
//
//   - refunded：财务已按渠道凭证核实原路退款到账，账本已落。
//   - reversed：渠道外部退款 / 冲正已登记，任务冻结待核，不改动历史成功交付。
//   - refund_cancelled：未决退款经核实渠道已终止且确证未退，本地解冻，在途标记清除。
//   - partial_reversed：渠道外部**部分**扣回（少收）已按凭证登记；原实收金额与交付事实
//     不变，任务冻结待核。登记内容只是"渠道扣了多少"的审计事实，不是本地全退账本，
//     因此不得参与本地退款额度，也不得把收款行当成已全额退回。
const (
	ReceiptDispositionRefunded        = "refunded"
	ReceiptDispositionReversed        = "reversed"
	ReceiptDispositionRefundCancelled = "refund_cancelled"
	ReceiptDispositionPartialReversed = "partial_reversed"
)

// 退款链路错误。经办人备注、自查结论本身不构成可放行证据。
var (
	ErrRefundNotFound           = errors.New("recharge refund receipt not found")
	ErrRefundAlreadyPending     = errors.New("recharge refund already in flight")
	ErrRefundNotPending         = errors.New("recharge refund not in flight")
	ErrRefundProofInvalid       = errors.New("recharge refund proof invalid")
	ErrRefundNotEligible        = errors.New("recharge refund not eligible")
	ErrRefundPartialUnsupported = errors.New("partial recharge refund not supported in first release")
	ErrRefundCurrencyMismatch   = errors.New("recharge refund currency mismatch")
	ErrRefundTxAdapterMissing   = errors.New("recharge transaction adapter missing")
	// ErrRefundReversalConflict 同一渠道冲正号下报了与已登记不一致的事实（金额等）：
	// 不是重复通知，必须转人工对账，不能当成幂等重放静默成功（缺陷 N07）。
	ErrRefundReversalConflict = errors.New("recharge reversal conflicts with recorded reversal facts")
)

// RefundProof 是财务人工核实渠道退款 / 冲正后的留证凭证。渠道退款号在
// ZPAY 多数通道不返回，故为可选；本地退款请求号、经办人、原交易号、金额、
// 币种、核验时间与脱敏渠道回执引用为必填。
type RefundProof struct {
	// RefundRequestNo 本地退款请求号，与收款行认领时生成的请求号逐字一致。
	RefundRequestNo string
	// OperatorID 经办人（管理员）ID。
	OperatorID uint
	// OriginalTradeNo 原渠道交易号（trade_no），禁止与网关单号 / 商户 UUID 互换。
	OriginalTradeNo string
	// Amount 本次核实退款金额（订单币种定点金额）。
	Amount money.Amount
	// Currency 订单币种，大写。
	Currency string
	// VerifiedAt 财务在渠道后台核验时间（UTC）。
	VerifiedAt time.Time
	// ChannelRefundNo 渠道退款流水号；渠道不返回时为 nil。
	ChannelRefundNo *string
	// EvidenceRef 渠道回执引用（截图 / 单号，脱敏），不落完整凭据。
	EvidenceRef string
	// ChannelTerminated 渠道已终止该笔退款且确证未退；仅解冻（ResolveUnpaidRefund）场景必填。
	ChannelTerminated bool
	// TerminationRef 渠道终止 / 未退核实引用（脱敏），与 ChannelTerminated 配对留痕。
	TerminationRef string
}

// Validate 把凭证与收款行快照逐项交叉核对；任一关键字段缺失或矛盾即拒绝。
func (p RefundProof) Validate(receipt *domain.Receipt) error {
	if receipt == nil {
		return ErrRefundProofInvalid
	}
	if strings.TrimSpace(p.RefundRequestNo) == "" ||
		strings.TrimSpace(p.OriginalTradeNo) == "" ||
		strings.TrimSpace(p.EvidenceRef) == "" ||
		p.OperatorID == 0 ||
		p.VerifiedAt.IsZero() {
		return ErrRefundProofInvalid
	}
	existing := ""
	if receipt.RefundRequestNo != nil {
		existing = *receipt.RefundRequestNo
	}
	if p.RefundRequestNo != existing {
		return ErrRefundProofInvalid
	}
	if p.OriginalTradeNo != receipt.ChannelTradeNo {
		return ErrRefundProofInvalid
	}
	if !strings.EqualFold(strings.TrimSpace(p.Currency), receipt.Currency) {
		return ErrRefundCurrencyMismatch
	}
	if !p.Amount.Decimal.Equal(receipt.Amount.Decimal) {
		return ErrRefundPartialUnsupported
	}
	return nil
}

// ValidateUnpaidResolution 解冻场景复核：除通用凭证外，强制要求结构化终止证据——
// 渠道已终止该笔退款且确证未退，自由文本截图不足以作为解冻依据。
func (p RefundProof) ValidateUnpaidResolution(receipt *domain.Receipt) error {
	if err := p.Validate(receipt); err != nil {
		return err
	}
	if !p.ChannelTerminated || strings.TrimSpace(p.TerminationRef) == "" {
		return ErrRefundProofInvalid
	}
	return nil
}

// ValidateReversal 渠道外部**全额**冲正凭证复核：冲正可能先于本地认领，故不要求本地
// 退款请求号；原交易号、金额、币种与脱敏回执引用仍为必填且必须与收款行快照一致。
func (p RefundProof) ValidateReversal(receipt *domain.Receipt) error {
	if err := p.validateReversalFacts(receipt); err != nil {
		return err
	}
	if !p.Amount.Decimal.Equal(receipt.Amount.Decimal) {
		return ErrRefundPartialUnsupported
	}
	return nil
}

// ValidatePartialReversal 渠道外部**部分**冲正（少收）凭证复核：事实项与全额冲正同规格，
// 但要求扣回金额大于零且严格小于原实收。部分冲正只用于冻结待核，不构成全退。
func (p RefundProof) ValidatePartialReversal(receipt *domain.Receipt) error {
	if err := p.validateReversalFacts(receipt); err != nil {
		return err
	}
	if p.Amount.Decimal.Sign() <= 0 || !p.Amount.Decimal.LessThan(receipt.Amount.Decimal) {
		return ErrRefundPartialUnsupported
	}
	return nil
}

// SameReversal 判定本次冲正凭证与已登记冲正是否为**同一事实**的重放：渠道冲正号、
// 扣回金额、原交易号与币种全部一致才算重复通知。同号换金额（先登记 20 再报 100）
// 属"异事实"，调用方必须转人工待核——既不能当成幂等重放返回成功，也不能据本次金额
// 改写已登记的扣回事实（缺陷 N07）。
func (p RefundProof) SameReversal(receipt *domain.Receipt) bool {
	if receipt == nil || receipt.ReversalAmount == nil {
		return false
	}
	if strings.TrimSpace(p.OriginalTradeNo) != receipt.ChannelTradeNo {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(p.Currency), receipt.Currency) {
		return false
	}
	proofNo := ""
	if p.ChannelRefundNo != nil {
		proofNo = strings.TrimSpace(*p.ChannelRefundNo)
	}
	recordedNo := ""
	if receipt.ChannelRefundNo != nil {
		recordedNo = strings.TrimSpace(*receipt.ChannelRefundNo)
	}
	// 冲正号缺失时无法证明是同一笔扣回，一律按异事实处理，交人工对账。
	if proofNo == "" || proofNo != recordedNo {
		return false
	}
	return p.Amount.Decimal.Equal(receipt.ReversalAmount.Decimal)
}

// validateReversalFacts 全额 / 部分冲正共用的必填事实核验：原交易号、币种与脱敏回执
// 引用必须与收款行快照一致，经办人与核验时间不得为空。
func (p RefundProof) validateReversalFacts(receipt *domain.Receipt) error {
	if receipt == nil {
		return ErrRefundProofInvalid
	}
	if strings.TrimSpace(p.OriginalTradeNo) == "" ||
		strings.TrimSpace(p.EvidenceRef) == "" ||
		p.OperatorID == 0 ||
		p.VerifiedAt.IsZero() {
		return ErrRefundProofInvalid
	}
	if p.OriginalTradeNo != receipt.ChannelTradeNo {
		return ErrRefundProofInvalid
	}
	if !strings.EqualFold(strings.TrimSpace(p.Currency), receipt.Currency) {
		return ErrRefundCurrencyMismatch
	}
	return nil
}

// InFlightRefund 收款行是否存在未完成的本地退款认领（在途 / 待核）。
// 已到账（refunded）、已冲正（reversed）或已解冻（refund_cancelled）不再视为在途。
func InFlightRefund(receipt *domain.Receipt) bool {
	if receipt == nil || receipt.RefundRequestNo == nil {
		return false
	}
	switch receipt.Disposition {
	case domain.ReceiptDispositionAttributed, domain.ReceiptDispositionException:
		return true
	}
	return false
}

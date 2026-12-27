package domain

import "strings"

// Status 是充值任务的核心状态。字符串原值与设计 §5 状态表逐字对应。
type Status string

const (
	StatusPendingPayment Status = "pending_payment"
	StatusAwaitingAuth   Status = "awaiting_auth"
	StatusQueued         Status = "queued"
	StatusSubmitting     Status = "submitting"
	StatusProcessing     Status = "processing"
	StatusVerification   Status = "verification"
	StatusManualReview   Status = "manual_review"
	StatusRefundPending  Status = "refund_pending"
	StatusSucceeded      Status = "succeeded"
	StatusClosed         Status = "closed"
)

// Receipt 处置状态：attributed 为已归属有效实收；exception 为可信但未履约
// （迟到、重复、金额异常、冻结差异），单独成行等待人工核实与原路退款；
// pending_evidence 为验签通过但缺交易号 / 无法归单的待核证据行，不形成实收资格。
const (
	ReceiptDispositionAttributed      = "attributed"
	ReceiptDispositionException       = "exception"
	ReceiptDispositionPendingEvidence = "pending_evidence"
)

// ReceiptAuditReasonEvidenceConflict 是"同一渠道交易号上出现过互相矛盾的证据"的持久标记
// （缺陷 1A）：它与 disposition=pending_evidence 一起构成读取侧硬闸——行本身仍是待核行
// （既没归属也没形成实收资格），但任何一侧的重放都不得再按单侧证据把它转正。
// 标记落在 audit_reason 上是因为它就是"这条待核行为什么还不能裁决"的结论，
// 与 promotedAuditReason 的因果链同一口径，无需新增列。
const ReceiptAuditReasonEvidenceConflict = "evidence_conflict"

// 冻结事件经办人标签：渠道事实冻结（收款行冲突 / 外部冲正）与 worker 自查事件区分，
// 供裁决登记与认领时独立识别"未解决的冲突 / 冲正事实"。
const (
	// FreezeOperatorPayment 同一流水实收事实互相矛盾（收款行冲突）冻结。
	FreezeOperatorPayment = "payment"
	// FreezeOperatorReversal 渠道外部全额 / 部分冲正冻结。
	FreezeOperatorReversal = "reversal"
)

// ReceiptBlockedForRefundDecision 复核收款行是否存在未解决的实收冲突 / 冲正事实：
// 非 attributed 处置、已登记冲正、留有矛盾观测金额或证据冲突标记的行，不得作为
// 退款裁决对象。裁决登记与认领两处锁内复核共用这一口径。
func ReceiptBlockedForRefundDecision(r *Receipt) bool {
	if r == nil {
		return true
	}
	if r.Disposition != ReceiptDispositionAttributed {
		return true
	}
	if r.ReversalAmount != nil {
		return true
	}
	if r.ConflictAmount != nil {
		return true
	}
	if strings.Contains(r.AuditReason, ReceiptAuditReasonEvidenceConflict) {
		return true
	}
	return false
}

// transitions 记录设计 §5 状态表中明确允许的下一步迁移。终态集合为空，
// succeeded / closed 不可重开。
var transitions = map[Status]map[Status]struct{}{
	StatusPendingPayment: {
		StatusAwaitingAuth: {},
		StatusQueued:       {},
		StatusClosed:       {},
	},
	StatusAwaitingAuth: {
		StatusQueued:        {},
		StatusRefundPending: {},
		// 安全换号：授权已撤销后在 awaiting_auth 内推进代次（自循环），旧挑战与授权一并作废。
		StatusAwaitingAuth: {},
	},
	StatusQueued: {
		StatusSubmitting:    {},
		StatusAwaitingAuth:  {},
		StatusRefundPending: {},
	},
	StatusSubmitting: {
		StatusProcessing:   {},
		StatusAwaitingAuth: {},
		StatusManualReview: {},
	},
	StatusProcessing: {
		StatusVerification: {},
		StatusSucceeded:    {},
		StatusManualReview: {},
	},
	StatusVerification: {
		StatusSucceeded:    {},
		StatusManualReview: {},
	},
	StatusManualReview: {
		StatusProcessing:    {},
		StatusVerification:  {},
		StatusAwaitingAuth:  {},
		StatusRefundPending: {},
	},
	StatusRefundPending: {
		StatusClosed:       {},
		StatusAwaitingAuth: {},
		StatusManualReview: {},
	},
	StatusSucceeded: {},
	StatusClosed:    {},
}

// CanTransition 判断 from 是否允许迁移到 to。未知状态或设计 §5 未列出的迁移一律拒绝。
func CanTransition(from, to Status) bool {
	next, ok := transitions[from]
	if !ok {
		return false
	}
	_, allowed := next[to]
	return allowed
}

// CanRequestRefund 判断 from 是否允许发起普通原路退款（进入 refund_pending）。
// 可退款状态集合唯一由迁移表派生：存在指向 StatusRefundPending 的出边即可，
// 应用层不再另罗列状态串，避免两处口径漂移。
func CanRequestRefund(from Status) bool {
	return CanTransition(from, StatusRefundPending)
}

// TerminalReviewStatuses 已终态任务不再登记人工复核结论。应用层与仓储层共用
// 该单点定义，禁止各自复制状态串集合。
var TerminalReviewStatuses = []Status{StatusSucceeded, StatusClosed}

// IsTerminalReview 判断任务是否处于终态（不再登记人工复核结论）。
func IsTerminalReview(status Status) bool {
	for _, terminal := range TerminalReviewStatuses {
		if status == terminal {
			return true
		}
	}
	return false
}

// RefundEligibleStatuses 列出全部可发起退款的任务状态；仅供测试与视图枚举，
// 真值来源仍是 CanRequestRefund 与迁移表。
func RefundEligibleStatuses() []Status {
	eligible := make([]Status, 0, len(transitions))
	for from, next := range transitions {
		if _, ok := next[StatusRefundPending]; ok {
			eligible = append(eligible, from)
		}
	}
	return eligible
}

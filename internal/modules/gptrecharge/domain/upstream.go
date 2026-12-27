package domain

import "strings"

// FailureClass 是上游建单 / 查询失败的受控分类。取值只允许本文件定义的常量，
// 应用层与仓储层不得另造类别串；上游自由文本一律不进入类别判定。
type FailureClass string

const (
	// FailureSessionExpired 会话缺字段 / token 无效或过期：买家可补交新会话继续。
	FailureSessionExpired FailureClass = "session_expired"
	// FailureBusinessRejected 上游业务校验拒绝（套餐 / 目标不被受理）。
	FailureBusinessRejected FailureClass = "business_rejected"
	// FailureCardUnusable 预留卡已被使用 / 停用或被上游判为不可用。
	FailureCardUnusable FailureClass = "card_unusable"
	// FailureProtocol 请求参数类型 / 必填 / 格式不合法（42200）：明确参数拒绝，本地无消耗证据。
	FailureProtocol FailureClass = "protocol"
	// FailureThrottled 上游限流；本期归入未知处置，保留常量供后续细分。
	FailureThrottled FailureClass = "throttled"
	// FailureUpstream 上游侧业务故障（上游自身原因拒绝）。
	FailureUpstream FailureClass = "upstream"
	// FailureUnknown 超时 / 无响应 / 5xx / 未识别错误：结果不明，冻结人工。
	FailureUnknown FailureClass = "unknown"
)

// Disposition 是失败后给客服 / 补交入口的可推进语义。只有两个取值：
// 一律落 manual_review，retry_after_auth 仅表示该人工单允许被推进到 awaiting_auth。
type Disposition string

const (
	// DisposeManualReview 转人工复核，不自动重试、不自动换卡。
	DisposeManualReview Disposition = "manual_review"
	// DisposeRetryAfterAuth 会话过期类：人工 / 补交入口可推进 awaiting_auth，
	// 仍不产生 refund_pending，也不自动恢复履约。
	DisposeRetryAfterAuth Disposition = "retry_after_auth"
)

// CardRule 是失败分类对应的库存处置。释放不从错误码推导，只允许保持预占或隔离。
type CardRule string

const (
	// CardHold 保持原预占，卡仍归本子单，不可分配给其他订单。
	CardHold CardRule = "hold"
	// CardIsolate 风险隔离：不回池、不核销、不可分配。
	CardIsolate CardRule = "isolate"
)

// sessionExpiredCodes 会话凭据类失败码（40005–40008、40024–40027）。
var sessionExpiredCodes = map[int]struct{}{
	40005: {}, 40006: {}, 40007: {}, 40008: {},
	40024: {}, 40025: {}, 40026: {}, 40027: {},
}

// businessRejectedCodes 上游业务校验拒绝码。
var businessRejectedCodes = map[int]struct{}{40020: {}, 40009: {}}

// upstreamCodes 上游自身故障拒绝码。
var upstreamCodes = map[int]struct{}{40022: {}, 40012: {}}

// cardUnusableCodes 卡已用 / 不可用码。
var cardUnusableCodes = map[int]struct{}{40902: {}, 40903: {}}

// protocolCodes 明确参数拒绝码（42200：字段类型 / 必填 / 格式无效）。
// 40904（同幂等键不同请求）不属此类：原请求是否受理无法证明，归未决。
var protocolCodes = map[int]struct{}{42200: {}}

// ClassifyUpstreamFailure 按 HTTP 状态与上游业务码分类失败。未识别码一律归 unknown，
// 不得按 4xx 字面推断为可重试或可释放。
//
// 传输可信度优先：无响应（0）或 5xx 时正文业务码不可信，结果一律按未决冻结；
// 状态与业务码矛盾的组合同样归未决。4xx 才信任正文中的受控业务码。
func ClassifyUpstreamFailure(httpStatus, code int) FailureClass {
	if httpStatus == 0 || httpStatus >= 500 {
		return FailureUnknown
	}
	switch {
	case containsCode(sessionExpiredCodes, code):
		return FailureSessionExpired
	case containsCode(businessRejectedCodes, code):
		return FailureBusinessRejected
	case containsCode(upstreamCodes, code):
		return FailureUpstream
	case containsCode(cardUnusableCodes, code):
		return FailureCardUnusable
	case containsCode(protocolCodes, code):
		return FailureProtocol
	default:
		return FailureUnknown
	}
}

func containsCode(set map[int]struct{}, code int) bool {
	if code <= 0 {
		return false
	}
	_, ok := set[code]
	return ok
}

// Disposition 返回该类失败的人工推进语义：仅会话过期类可补交继续，其余转人工。
func (c FailureClass) Disposition() Disposition {
	if c == FailureSessionExpired {
		return DisposeRetryAfterAuth
	}
	return DisposeManualReview
}

// CardRule 返回该类失败的库存处置：仅卡不可用类隔离，其余保持预占。
func (c FailureClass) CardRule() CardRule {
	if c == FailureCardUnusable {
		return CardIsolate
	}
	return CardHold
}

// refundDecisionEligibleReasons 保留给历史调用方的白名单快照；资格判定唯一口径见
// RefundDecisionEligibility（原因 + 同尝试受控证据两元判定）。
var refundDecisionEligibleReasons = map[string]struct{}{
	"failure_" + string(FailureBusinessRejected): {},
	"failure_" + string(FailureCardUnusable):     {},
	"failure_" + string(FailureProtocol):         {},
}

// FrozenReasonSessionExpired 会话过期类失败的冻结原因字面量（提交侧落库、补交侧复校逐字共用）。
const FrozenReasonSessionExpired = "failure_" + string(FailureSessionExpired)

// IsSessionExpiredReason 判断冻结原因是否属于会话过期类（人工复核单允许被补交恢复）。
// 仅逐字命中该原因；结局不明（upstream_unknown / upstream_failed:*）与其它可裁决失败一律返回 false。
func IsSessionExpiredReason(reason string) bool {
	return reason == FrozenReasonSessionExpired
}

// RefundDecisionEligibleReason 判断冻结原因是否属于可裁决退款的明确失败类别（不带证据的
// 快照口径）。完整两元判定（原因 + 同尝试受控证据）统一走 RefundDecisionEligibility。
func RefundDecisionEligibleReason(frozenReason string) bool {
	_, ok := refundDecisionEligibleReasons[strings.TrimSpace(frozenReason)]
	return ok
}

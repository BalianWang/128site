package domain

import "strings"

// FailureEvidence 绑定到具体代次的受控上游失败证据：原始 HTTP 状态与业务码。
// 来自仓储事件事实，不来自自由文本；HTTPStatus=0 表示未收到可信响应。
type FailureEvidence struct {
	AttemptNo  int
	HTTPStatus int
	Code       int
}

// EligibilityVerdict 退款裁决资格的两元判定结果（冻结原因 + 同尝试受控证据）。
type EligibilityVerdict struct {
	Eligible bool
	// DenyReason 受控拒绝原因 token；空串表示可裁决。
	DenyReason string
}

// legacyRefundEligibleReasons 不依赖失败证据即可裁决的明确失败类别（维持 B02 之前口径）。
var legacyRefundEligibleReasons = map[string]struct{}{
	"failure_" + string(FailureBusinessRejected): {},
	"failure_" + string(FailureCardUnusable):     {},
	"failure_" + string(FailureProtocol):         {},
}

// upstreamRefundableCodes 上游自身故障类中可凭受控证据裁决的业务码（40022 / 40012）。
var upstreamRefundableCodes = map[int]struct{}{40022: {}, 40012: {}}

// unacceptedRejectionCodes 可证明"上游未受理本单"的受控拒绝业务码：参数拒绝、业务拒绝、
// 受控上游故障。卡不可用（40902/40903）与会话过期不在此列——前者卡已被上游判为不可用、
// 必须隔离跟进，后者请求是否到达 provisioning 无法证明，一律按风险保留库存。
var unacceptedRejectionCodes = map[int]struct{}{
	42200: {}, // protocol
	40020: {}, // business_rejected
	40009: {}, // business_rejected
	40022: {}, // upstream（受控故障）
	40012: {}, // upstream（受控故障）
}

// RefundDecisionEligibility 退款资格唯一判定入口：冻结原因 + 同尝试受控失败证据。
//
// 口径：
//   - legacy 白名单原因（业务拒绝 / 卡不可用 / 协议错误）维持原口径，不要求证据；
//   - failure_upstream 必须有同尝试 4xx 响应且业务码 ∈ {40022, 40012}，否则不具资格；
//   - 其余原因（未知、归属待核、冲突、冲正、会话过期等）一律拒绝。
//
// evidence.AttemptNo 必须与当前任务代次一致；证据缺失或属于其它尝试按不具资格处理。
func RefundDecisionEligibility(frozenReason string, currentAttempt int, ev FailureEvidence) EligibilityVerdict {
	reason := strings.TrimSpace(frozenReason)
	if _, ok := legacyRefundEligibleReasons[reason]; ok {
		return EligibilityVerdict{Eligible: true}
	}
	if reason != "failure_"+string(FailureUpstream) {
		return EligibilityVerdict{DenyReason: "reason_not_whitelisted"}
	}
	if ev.AttemptNo != currentAttempt {
		return EligibilityVerdict{DenyReason: "evidence_stale_attempt"}
	}
	if ev.HTTPStatus < 400 || ev.HTTPStatus >= 500 {
		return EligibilityVerdict{DenyReason: "evidence_status_not_4xx"}
	}
	if _, ok := upstreamRefundableCodes[ev.Code]; !ok {
		return EligibilityVerdict{DenyReason: "evidence_code_not_refundable"}
	}
	return EligibilityVerdict{Eligible: true}
}

// ProvesUpstreamDidNotAccept 该受控失败证据是否足以证明上游未受理本单：4xx 且业务码属于
// 明确拒绝集合。传输故障 / 5xx / 未识别码 / 会话过期 / 卡不可用均不构成未耗证明。
func (ev FailureEvidence) ProvesUpstreamDidNotAccept() bool {
	if ev.HTTPStatus < 400 || ev.HTTPStatus >= 500 {
		return false
	}
	_, ok := unacceptedRejectionCodes[ev.Code]
	return ok
}

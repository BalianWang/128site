package application

import (
	"github.com/dujiao-next/internal/logger"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// orderIDOf 解包任务绑定订单 ID；未绑定时返回 0，供事件字段使用。
func orderIDOf(task *gptdomain.Task) uint {
	if task == nil || task.ParentOrderID == nil {
		return 0
	}
	return *task.ParentOrderID
}

// 结构化日志事件名（一次定义，后续检索口径不得改名）。事件字段只允许受控标识：
// task_id / attempt_no / order_id / receipt_id / upstream_uuid / reason / class /
// disposition / code / status / verification_state / amount / signal / streak；
// 凭据原文、完整邮箱、卡密与上游自由文本一律不进事件。
const (
	eventSubmitAccepted        = "submit_accepted"
	eventSubmitDefiniteFailure = "submit_definite_failure"
	eventSubmitUnknown         = "submit_unknown"
	eventQueryVerified         = "query_verified"
	eventManualReviewEntered   = "manual_review_entered"
	eventRefundRecorded        = "refund_recorded"
	eventSessionConsumed       = "gpt_recharge_session_consumed"
	eventSessionErased         = "gpt_recharge_session_erased"
)

// requireNonNil 构造期非空断言：核心依赖缺失时直接 panic，使测试装配路径同样
// fail-closed，避免到运行时才暴露 nil 解引用。可选容错依赖（闸门、卡源、告警、
// 快照读取等）仍按既有运行时 nil 容忍口径处理，不在此断言。
func requireNonNil(dep any, name string) {
	if dep == nil {
		panic("gpt recharge: " + name + " is nil")
	}
}

// logManualReviewEntered 登记一次转人工复核的结构化事件；reason 为受控冻结码，
// 不含上游原文。与既有 Alerts.AlertRecharge 告警出口并行保留，告警 kind 不变。
func logManualReviewEntered(taskID uint, attemptNo int, reason string) {
	logger.Infow(eventManualReviewEntered,
		"task_id", taskID,
		"attempt_no", attemptNo,
		"reason", reason)
}

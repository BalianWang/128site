package contract

import (
	"errors"
	"time"
)

// ErrSlotConflict 表示并发竞争下任务唯一索引（请求键/未付占位）冲突。
// 上层按占位冲突或幂等回放语义处理，不向调用方暴露底层数据库错误。
var ErrSlotConflict = errors.New("recharge task slot conflict")

// ErrReviewInvalid 后台复核结论非法：任务不存在、已终态或原因为空。
var ErrReviewInvalid = errors.New("recharge review rejected")

// ErrRefundDecisionInvalid 退款裁决非法：证据不全、任务终态、非失败冻结或收款行不匹配。
var ErrRefundDecisionInvalid = errors.New("recharge refund decision rejected")

// RetryAfterError 携带上游要求的下次重试间隔（Retry-After）；调度退避必须取
// 本地退避与该间隔的较大值。实现按 errors.As 识别 RetryAfter() 方法。
type RetryAfterError struct {
	Delay time.Duration
	Cause error
}

// Error 实现 error 接口。
func (e *RetryAfterError) Error() string {
	if e.Cause == nil {
		return "recharge retry after " + e.Delay.String()
	}
	return "recharge retry after " + e.Delay.String() + ": " + e.Cause.Error()
}

// Unwrap 解包底层错误。
func (e *RetryAfterError) Unwrap() error { return e.Cause }

// RetryAfter 返回上游要求的下次重试间隔。
func (e *RetryAfterError) RetryAfter() time.Duration { return e.Delay }

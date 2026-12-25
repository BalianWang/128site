package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	"github.com/dujiao-next/internal/queue"

	"github.com/hibiken/asynq"
)

// handleGptRechargeSubmit 处理充值建单任务。载荷仅携带任务 ID 与代次；缺服务装配时静默跳过。
//
// 领取前的暂时性拒绝（额度耗尽 / 闸门关闭）与"消息本身作废"（代次已过期、已被另一条
// 投递领取）都不能以错误结束消息：建单任务禁自动重试，错误收尾会被 Asynq 归档，归档条目
// 长期占住任务 ID，后续补投同一代次会持续 ID 冲突而永远进不了队列（缺陷 38）。这两种
// 情形下任务本身的调度与状态已由应用层落库，下一轮补偿扫描会按 due 条件重新投递。
func (c *Consumer) handleGptRechargeSubmit(ctx context.Context, task *asynq.Task) error {
	if c == nil || c.GptSubmitter == nil {
		return nil
	}
	var payload queue.RechargeTaskPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		// 坏载荷不可重试，丢弃避免毒消息阻塞队列。
		return nil
	}
	err := c.GptSubmitter.Submit(ctx, payload.TaskID, payload.Attempt)
	if err == nil || transientSubmitRejection(err) {
		return nil
	}
	return err
}

// transientSubmitRejection 判断建单错误是否属于"消息不必重试也不必留证"的拒绝：
// 任务仍是 queued / 已由别处推进，状态已落库，扫描会重新投递。
func transientSubmitRejection(err error) bool {
	for _, target := range []error{
		gptapplication.ErrSubmitBusy,
		gptapplication.ErrSubmitDisabled,
		gptapplication.ErrSubmitConflict,
		gptapplication.ErrStaleAttempt,
		gptapplication.ErrSubmitNotReady,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// handleGptRechargeQuery 处理充值单笔查询任务。
func (c *Consumer) handleGptRechargeQuery(ctx context.Context, task *asynq.Task) error {
	if c == nil || c.GptPoller == nil {
		return nil
	}
	var payload queue.RechargeTaskPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		return nil
	}
	return c.GptPoller.Poll(ctx, payload.TaskID, payload.Attempt)
}

// handleGptRechargeReconcile 处理周期补偿扫描；不带业务凭证。
func (c *Consumer) handleGptRechargeReconcile(ctx context.Context, _ *asynq.Task) error {
	if c == nil || c.GptReconciler == nil {
		return nil
	}
	return c.GptReconciler.Reconcile(ctx, time.Now().UTC())
}

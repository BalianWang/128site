package consumer

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dujiao-next/internal/queue"

	"github.com/hibiken/asynq"
)

// handleGptRechargeSubmit 处理充值建单任务。载荷仅携带任务 ID 与代次；缺服务装配时静默跳过。
func (c *Consumer) handleGptRechargeSubmit(ctx context.Context, task *asynq.Task) error {
	if c == nil || c.GptSubmitter == nil {
		return nil
	}
	var payload queue.RechargeTaskPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		// 坏载荷不可重试，丢弃避免毒消息阻塞队列。
		return nil
	}
	return c.GptSubmitter.Submit(ctx, payload.TaskID, payload.Attempt)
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

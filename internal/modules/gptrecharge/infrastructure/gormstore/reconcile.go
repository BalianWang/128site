package gormstore

import (
	"fmt"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// ListExpiredQueued 列出授权已过期且尚未外发（无上游 UUID）的排队任务。
// 这类任务既进不了 ListDueQueued（授权过期被过滤），也进不了在途查询，必须单独扫出来
// 回收，否则会永久卡在 queued 并占着预留卡（缺陷 22）。
func (s *Store) ListExpiredQueued(now time.Time, afterID uint, limit int) ([]*gptdomain.Task, error) {
	var tasks []*gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND id > ? AND status = ? AND frozen_reason = ? "+
		"AND upstream_uuid IS NULL AND grant_expires_at IS NOT NULL AND grant_expires_at <= ?",
		afterID, string(gptdomain.StatusQueued), "", now).
		Order("id ASC").Limit(limit).Find(&tasks).Error
	return tasks, err
}

// ListExpiredPendingParents 列出"订单侧仍是待支付、且任务仍在待付款"的充值父单（缺陷 37）。
//
// 超时取消靠下单后投递的延迟消息触发：事务提交后宕机、消息遗失或队列清空都会让父单
// 永远停在待支付，预占的内部卡与未付占位长期被占。这里按任务主键游标分页把它们找出来，
// 交给订单侧既有的 CancelExpiredOrder 处理——到期判定、到期时再核实收（已付不放卡）、
// 释放预留卡与占位都在那条路径内，补偿扫描不复制任何业务规则。
//
// 时间条件故意不放进 SQL：orders.expires_at 在不同后端 / 不同写入路径下时区表示不同
// （SQLite 存文本、订单模块写本地时区），SQL 比较会退化成字典序比较而静默漏扫。
// 这里只按状态粗筛并带回到期时间，由调用方按 Go 时间判定，语义与后端无关。
// 已付 / 已取消 / 已交付由状态过滤排除，无需时间条件也不会误取消。
func (s *Store) ListExpiredPendingParents(_ time.Time, afterID uint, limit int) ([]gptcontract.ExpiredPendingParent, error) {
	var rows []gptcontract.ExpiredPendingParent
	err := s.db.Table("gpt_recharge_tasks AS t").
		Select("t.id AS task_id, t.parent_order_id AS parent_order_id, o.expires_at AS expires_at").
		Joins("JOIN orders AS o ON o.id = t.parent_order_id AND o.deleted_at IS NULL").
		Where("t.deleted_at IS NULL AND t.id > ? AND t.status = ? AND t.parent_order_id IS NOT NULL "+
			"AND o.status = ? AND o.expires_at IS NOT NULL",
			afterID, string(gptdomain.StatusPendingPayment), constants.OrderStatusPendingPayment).
		Order("t.id ASC").Limit(limit).Scan(&rows).Error
	return rows, err
}

// ListAwaitingAuthPaidBefore 列出 awaiting_auth 且父单 paid_at <= paidBefore 的任务，按任务
// 主键升序分页。窗口只 JOIN orders 取不可变 paid_at，不读任务 updated_at / created_at；
// 结果只用于待办与告警，调用方不得据此做状态迁移、冻结、释放或退款。
func (s *Store) ListAwaitingAuthPaidBefore(paidBefore time.Time, afterID uint, limit int) ([]gptcontract.AwaitingAuthOverdueTask, error) {
	var rows []gptcontract.AwaitingAuthOverdueTask
	err := s.db.Table("gpt_recharge_tasks AS t").
		Select("t.id AS task_id, t.parent_order_id AS parent_order_id, t.attempt_no AS attempt_no, o.paid_at AS paid_at").
		Joins("JOIN orders AS o ON o.id = t.parent_order_id AND o.deleted_at IS NULL").
		Where("t.deleted_at IS NULL AND t.id > ? AND t.status = ? AND t.parent_order_id IS NOT NULL "+
			"AND o.paid_at IS NOT NULL AND o.paid_at <= ?",
			afterID, string(gptdomain.StatusAwaitingAuth), paidBefore).
		Order("t.id ASC").Limit(limit).Scan(&rows).Error
	return rows, err
}

// ReleaseExpiredQueued 原子撤销过期授权：queued 且未外发的任务回到 awaiting_auth，
// 清挑战 / 授权 / 目标并推进版本与代次，让买家可重新授权。
// 条件复核版本 / 状态 / 冻结 / 未外发；未命中返回 (false, nil)，由并发的那一轮负责。
func (s *Store) ReleaseExpiredQueued(id uint, expectedVersion uint64, now time.Time) (bool, error) {
	if id == 0 {
		return false, nil
	}
	now = now.UTC()
	released := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				return nil
			}
			return err
		}
		if !gptdomain.CanTransition(task.Status, gptdomain.StatusAwaitingAuth) {
			return nil
		}
		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND attempt_no = ? AND status = ? AND frozen_reason = ? "+
				"AND upstream_uuid IS NULL AND grant_expires_at IS NOT NULL AND grant_expires_at <= ? AND deleted_at IS NULL",
				id, expectedVersion, task.AttemptNo, string(gptdomain.StatusQueued), "", now).
			Updates(map[string]any{
				"status":                  string(gptdomain.StatusAwaitingAuth),
				"version":                 expectedVersion + 1,
				"attempt_no":              task.AttemptNo + 1,
				"challenge_digest":        nil,
				"challenge_expires_at":    nil,
				"target_digest":           nil,
				"target_account_id":       nil,
				"target_email_ciphertext": "",
				"grant_ref_ciphertext":    "",
				"grant_expires_at":        nil,
				"next_action_at":          nil,
				"reason":                  "grant_expired",
				"updated_at":              now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}
		dedup := dedupKeyFor(fmt.Sprintf("grant_expired:%d:%d", id, task.AttemptNo))
		event := gptdomain.Event{
			TaskID:     id,
			AttemptNo:  task.AttemptNo,
			Event:      "grant_expired_release",
			FromStatus: gptdomain.StatusQueued,
			ToStatus:   gptdomain.StatusAwaitingAuth,
			Operator:   "reconcile",
			DedupKey:   &dedup,
			At:         now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		released = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return released, nil
}

// RecordRequeryEvidence 只追加一条人工补查证据事件：不改状态、版本、代次与卡片事实，
// 保证"已外发只允许查原请求"的补查不会顺手推进任务（缺陷 22）。
// 事件不设去重键：每次点击补查都是独立人工动作，按次留证；带时间戳的去重键在
// 固定时钟或同秒重试下会撞唯一索引，把真证据丢成 500（复审 N1）。
func (s *Store) RecordRequeryEvidence(id uint, attemptNo int, detail string, now time.Time) error {
	if id == 0 {
		return nil
	}
	now = now.UTC()
	return s.db.Create(&gptdomain.Event{
		TaskID:      id,
		AttemptNo:   attemptNo,
		Event:       "manual_requery",
		Operator:    "admin",
		EvidenceRef: detail,
		At:          now,
	}).Error
}

// LatestRequeryEvidence 读取任务最近一次只读补查留痕；没有返回 (nil, nil)。
func (s *Store) LatestRequeryEvidence(taskID uint) (*gptdomain.Event, error) {
	if taskID == 0 {
		return nil, nil
	}
	var event gptdomain.Event
	err := s.db.Where("task_id = ? AND event = ?", taskID, "manual_requery").
		Order("id DESC").Limit(1).Find(&event).Error
	if err != nil {
		return nil, err
	}
	if event.ID == 0 {
		return nil, nil
	}
	return &event, nil
}

// RecordRecheckFailure 按父单定位任务并追加一条关单前查证失败事件；返回当前连续失败
// 次数（含本次）。事件只记受控类别，不落上游自由文本与支付凭据；任务不存在时返回 (0, nil)。
func (s *Store) RecordRecheckFailure(parentOrderID uint, now time.Time) (int, error) {
	if parentOrderID == 0 {
		return 0, nil
	}
	task, err := s.GetTaskByParentOrderID(parentOrderID)
	if err != nil {
		return 0, err
	}
	if task == nil {
		return 0, nil
	}
	// 计数只认「连续」：以上一个结论明确的事件为界，之后才是本轮连续失败次数。否则
	// 隔很久才出现一次的零星不明会累加成上限、误打人工复核标记（复审 I-1）。
	var lastDecisive gptdomain.Event
	if err := s.db.Where("task_id = ? AND event <> ?", task.ID, gptcontract.RecheckFailureEvent).
		Order("id DESC").Limit(1).Find(&lastDecisive).Error; err != nil {
		return 0, err
	}
	var count int64
	if err := s.db.Model(&gptdomain.Event{}).
		Where("task_id = ? AND event = ? AND id > ?", task.ID, gptcontract.RecheckFailureEvent, lastDecisive.ID).
		Count(&count).Error; err != nil {
		return 0, err
	}
	event := gptdomain.Event{
		TaskID:    task.ID,
		AttemptNo: task.AttemptNo,
		Event:     gptcontract.RecheckFailureEvent,
		Operator:  "system",
		At:        now.UTC(),
	}
	if err := s.db.Create(&event).Error; err != nil {
		return 0, err
	}
	return int(count) + 1, nil
}

// MarkRecheckReview 复用既有冻结入口把查证连续失败达上限的待付任务打人工复核标记：
// 状态边不允许 pending_payment → manual_review，故保留待付态仅置冻结原因，晚到实收
// 归属链路不受阻断。已被其它原因冻结时不覆盖首个原因，返回 (false, nil)。
func (s *Store) MarkRecheckReview(parentOrderID uint, reason string, now time.Time) (bool, error) {
	if parentOrderID == 0 {
		return false, nil
	}
	task, err := s.GetTaskByParentOrderID(parentOrderID)
	if err != nil {
		return false, err
	}
	if task == nil {
		return false, nil
	}
	if strings.TrimSpace(task.FrozenReason) != "" {
		return false, nil
	}
	return s.FreezeTask(task, reason, "", now)
}

// ListDueQueued 列出到期可提交的排队任务（next_action_at 为空或已到期），按主键升序、afterID 之后分页。
// legacy 授权已过期的任务不参与排队；会话链路任务无 legacy grant 字段（grant_expires_at 为
// NULL），不被该过滤排除——其可用性由领取 CAS 与提交前闸门复核。已冻结任务同样不参与排队。
func (s *Store) ListDueQueued(now time.Time, afterID uint, limit int) ([]*gptdomain.Task, error) {
	var tasks []*gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND id > ? AND status = ? AND frozen_reason = ? "+
		"AND (grant_expires_at IS NULL OR grant_expires_at > ?) AND (next_action_at IS NULL OR next_action_at <= ?)",
		afterID, string(gptdomain.StatusQueued), "", now, now).
		Order("id ASC").Limit(limit).Find(&tasks).Error
	return tasks, err
}

// ListDueInProgress 列出到期待查询的在途任务（processing / verification，已绑定 UUID），按主键升序、afterID 之后分页。
func (s *Store) ListDueInProgress(now time.Time, afterID uint, limit int) ([]*gptdomain.Task, error) {
	var tasks []*gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND id > ? AND status IN ? AND upstream_uuid IS NOT NULL AND frozen_reason = ? AND (next_action_at IS NULL OR next_action_at <= ?)",
		afterID, []string{string(gptdomain.StatusProcessing), string(gptdomain.StatusVerification)}, "", now).
		Order("id ASC").Limit(limit).Find(&tasks).Error
	return tasks, err
}

// ListExpiredSubmitting 列出领取租约已过期的 submitting 任务（next_action_at 即租约截止），按主键升序分页。
func (s *Store) ListExpiredSubmitting(now time.Time, afterID uint, limit int) ([]*gptdomain.Task, error) {
	var tasks []*gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND id > ? AND status = ? AND next_action_at IS NOT NULL AND next_action_at <= ?",
		afterID, string(gptdomain.StatusSubmitting), now).
		Order("id ASC").Limit(limit).Find(&tasks).Error
	return tasks, err
}

// ListStuckInFlight 列出超过 stallAfter 无进展的在途任务（processing / verification），按主键升序分页。
func (s *Store) ListStuckInFlight(now time.Time, stallAfter time.Duration, afterID uint, limit int) ([]*gptdomain.Task, error) {
	var tasks []*gptdomain.Task
	cutoff := now.Add(-stallAfter)
	err := s.db.Where("deleted_at IS NULL AND id > ? AND status IN ? AND frozen_reason = ? AND updated_at <= ?",
		afterID, []string{string(gptdomain.StatusProcessing), string(gptdomain.StatusVerification)}, "", cutoff).
		Order("id ASC").Limit(limit).Find(&tasks).Error
	return tasks, err
}

// ListAttributedDueTasks 找出已归属收款行、任务仍在 queued/submitting 且 next_action_at 已到期的
// "已付未推进"任务；按主键升序分页。多笔收款行按任务分组去重。
func (s *Store) ListAttributedDueTasks(now time.Time, afterID uint, limit int) ([]*gptdomain.Task, error) {
	var tasks []*gptdomain.Task
	err := s.db.Table("gpt_recharge_tasks AS t").
		Select("t.*").
		Joins("JOIN gpt_recharge_receipts AS r ON r.order_id = t.parent_order_id AND r.deleted_at IS NULL AND r.disposition = ?",
			gptdomain.ReceiptDispositionAttributed).
		Where("t.deleted_at IS NULL AND t.id > ? AND t.status IN ? AND t.frozen_reason = ? AND (t.next_action_at IS NULL OR t.next_action_at <= ?)",
			afterID,
			[]string{string(gptdomain.StatusQueued), string(gptdomain.StatusSubmitting)},
			"", now).
		Group("t.id").
		Order("t.id ASC").Limit(limit).Find(&tasks).Error
	return tasks, err
}

// ScheduleNextAction 条件推进下次动作时间；版本 / 状态不匹配返回 (false, nil)。
// 仅更新调度时间，不改写状态事实与 updated_at（updated_at 是状态进展基线，供卡死判定使用）；
// 所有调用均在数据库事务之外。
func (s *Store) ScheduleNextAction(id uint, expectedVersion uint64, nextAt time.Time, _ time.Time) (bool, error) {
	if id == 0 {
		return false, nil
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND deleted_at IS NULL", id, expectedVersion).
		UpdateColumn("next_action_at", nextAt)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

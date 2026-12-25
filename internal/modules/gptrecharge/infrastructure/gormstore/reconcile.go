package gormstore

import (
	"fmt"
	"time"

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
		afterID, string(gptdomain.StatusQueued), "", now, now).
		Order("id ASC").Limit(limit).Find(&tasks).Error
	return tasks, err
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

// ListDueQueued 列出到期可提交的排队任务（next_action_at 为空或已到期），按主键升序、afterID 之后分页。
// 授权已过期或已冻结的任务不参与排队，减少无效扫描。
func (s *Store) ListDueQueued(now time.Time, afterID uint, limit int) ([]*gptdomain.Task, error) {
	var tasks []*gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND id > ? AND status = ? AND frozen_reason = ? AND grant_expires_at IS NOT NULL AND grant_expires_at > ? AND (next_action_at IS NULL OR next_action_at <= ?)",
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

package gormstore

import (
	"errors"
	"strings"
	"time"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// GetTaskByUpstreamUUID 按上游 UUID 反查任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByUpstreamUUID(uuid string) (*gptdomain.Task, error) {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return nil, nil
	}
	var task gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND upstream_uuid = ?", uuid).First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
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

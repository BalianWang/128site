package gormstore

import (
	"errors"
	"time"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// deniedRecoveryStatuses 不允许签发找回码或转移访问权的任务状态。
var deniedRecoveryStatuses = []any{
	string(gptdomain.StatusPendingPayment),
	string(gptdomain.StatusClosed),
	string(gptdomain.StatusSucceeded),
}

// GetTaskByParentOrderID 按父订单 ID 查询任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByParentOrderID(parentOrderID uint) (*gptdomain.Task, error) {
	var task gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND parent_order_id = ?", parentOrderID).
		First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// ListTasksByContactIndex 按站点 + 联系方式检索索引查询任务；找回码匹配在应用层完成。
func (s *Store) ListTasksByContactIndex(tenantID, contactIndex string) ([]*gptdomain.Task, error) {
	var tasks []*gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND tenant_id = ? AND contact_index = ?", tenantID, contactIndex).
		Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// ListTasks 按主键升序分页列出任务，供后台复核；afterID 为游标。
func (s *Store) ListTasks(afterID uint, limit int) ([]*gptdomain.Task, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var tasks []*gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND id > ?", afterID).
		Order("id ASC").Limit(limit).Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// IssueRecoveryDigest 条件写入找回码摘要与有效期；版本 / 状态 / 冻结不匹配时影响行数为 0。
func (s *Store) IssueRecoveryDigest(id uint, expectedVersion uint64, digest string, expiresAt time.Time, now time.Time) error {
	if id == 0 || digest == "" {
		return errors.New("recharge recovery issue missing input")
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND access_version = ? AND deleted_at IS NULL AND status NOT IN ? AND frozen_reason = ?",
			id, expectedVersion, deniedRecoveryStatuses, "").
		Updates(map[string]any{
			"recovery_digest":     digest,
			"recovery_expires_at": expiresAt,
			"updated_at":          now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge recovery issue rejected")
	}
	return nil
}

// TransferOnRecovery 条件复核状态、冻结、有效期与访问版本后消费旧找回码、绑定目标摘要并递增版本。
func (s *Store) TransferOnRecovery(id uint, expectedVersion uint64, targetDigest string, now time.Time) (bool, error) {
	if id == 0 || targetDigest == "" {
		return false, nil
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND access_version = ? AND recovery_digest IS NOT NULL AND deleted_at IS NULL "+
			"AND status NOT IN ? AND frozen_reason = ? AND (recovery_expires_at IS NULL OR recovery_expires_at > ?)",
			id, expectedVersion, deniedRecoveryStatuses, "", now).
		Updates(map[string]any{
			"browser_digest":      targetDigest,
			"access_version":      expectedVersion + 1,
			"recovery_digest":     nil,
			"recovery_expires_at": nil,
			// 找回转移作废旧挑战与在途授权引用，旧设备无法再确认旧单。
			"challenge_digest":     nil,
			"challenge_expires_at": nil,
			"target_digest":        nil,
			"target_account_id":    nil,
			"grant_ref_ciphertext": "",
			"grant_expires_at":     nil,
			"updated_at":           now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

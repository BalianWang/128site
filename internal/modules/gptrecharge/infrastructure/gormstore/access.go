package gormstore

import (
	"errors"
	"time"

	"github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// GetTaskByParentOrderID 按父订单 ID 查询任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByParentOrderID(parentOrderID uint) (*domain.Task, error) {
	var task domain.Task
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

// ListTasksByContactIndex 按联系方式检索索引查询任务；找回码匹配在应用层完成。
func (s *Store) ListTasksByContactIndex(contactIndex string) ([]*domain.Task, error) {
	var tasks []*domain.Task
	err := s.db.Where("deleted_at IS NULL AND contact_index = ?", contactIndex).
		Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// IssueRecoveryDigest 写入找回码摘要；旧摘要被覆盖，旧码随之作废。
func (s *Store) IssueRecoveryDigest(id uint, digest string, now time.Time) error {
	if id == 0 {
		return errors.New("recharge task id missing")
	}
	result := s.db.Model(&domain.Task{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Updates(map[string]any{
			"recovery_digest": digest,
			"updated_at":      now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge recovery issue failed")
	}
	return nil
}

// TransferOnRecovery 条件消费旧找回码、绑定目标浏览器摘要并递增访问版本。
// 版本不匹配或任务已转移时返回 (false, nil)；成功后旧找回码摘要清空。
// 在途提交代次（attempt_no）与上游绑定保持不变。
func (s *Store) TransferOnRecovery(id uint, expectedVersion uint64, targetDigest string, now time.Time) (bool, error) {
	if id == 0 || targetDigest == "" {
		return false, nil
	}
	result := s.db.Model(&domain.Task{}).
		Where("id = ? AND access_version = ? AND recovery_digest IS NOT NULL AND deleted_at IS NULL", id, expectedVersion).
		Updates(map[string]any{
			"browser_digest":  targetDigest,
			"access_version":  expectedVersion + 1,
			"recovery_digest": nil,
			"updated_at":      now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

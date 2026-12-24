package gormstore

import (
	"errors"
	"time"

	"github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// Store 是充值领域持久化端口的 GORM 实现。
type Store struct {
	db *gorm.DB
}

var _ contract.Store = (*Store)(nil)

// New 基于给定数据库句柄创建充值仓储；句柄可以是全局连接或事务句柄。
func New(db *gorm.DB) *Store {
	return &Store{db: db}
}

// BindTx 将充值端口绑定到调用方已打开的事务，不向应用层暴露具体类型。
func (s *Store) BindTx(tx *gorm.DB) contract.Store {
	if tx == nil {
		return s
	}
	return &Store{db: tx}
}

// Claim 在同一事务内完成状态条件更新与事件追加：先按版本与当前状态
// 条件更新，受影响行数必须恰好为 1，随后追加事件；任一步失败整体回滚。
// Claim 在同一事务内完成状态条件更新与事件追加：先按版本与当前状态
// 条件更新，受影响行数必须恰好为 1，随后追加事件；任一步失败整体回滚。
func (s *Store) Claim(id uint, version uint64, from, to domain.Status, now time.Time) (bool, error) {
	if !domain.CanTransition(from, to) {
		return false, nil
	}

	claimed := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task domain.Task
		if err := tx.First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}

		result := tx.Model(&domain.Task{}).
			Where("id = ? AND version = ? AND status = ? AND deleted_at IS NULL", id, version, string(from)).
			Updates(map[string]any{
				"status":     string(to),
				"version":    version + 1,
				"updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}

		event := domain.Event{
			TaskID:     id,
			AttemptNo:  task.AttemptNo,
			Event:      string(to),
			FromStatus: from,
			ToStatus:   to,
			At:         now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}

		claimed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return claimed, nil
}

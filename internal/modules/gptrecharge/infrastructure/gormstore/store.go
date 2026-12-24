package gormstore

import (
	"errors"
	"strings"
	"time"

	"github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/jackc/pgx/v5/pgconn"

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
func (s *Store) Claim(id uint, version uint64, from, to domain.Status, now time.Time) (bool, error) {
	if !domain.CanTransition(from, to) {
		return false, nil
	}

	claimed := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task domain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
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

// CreateTask 在调用方事务内落库任务。
func (s *Store) CreateTask(task *domain.Task) error {
	if task == nil {
		return errors.New("recharge task is nil")
	}
	if err := s.db.Create(task).Error; err != nil {
		if isUniqueViolation(err) {
			return contract.ErrSlotConflict
		}
		return err
	}
	return nil
}

// isUniqueViolation 识别跨方言唯一索引冲突（PG 23505 / MySQL 1062 / SQLite UNIQUE 约束）。
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique constraint failed") ||
		strings.Contains(message, "duplicate entry") ||
		strings.Contains(message, "duplicate key")
}

// GetTaskByRequestKey 按站点 + 请求键查询任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByRequestKey(tenantID, requestKey string) (*domain.Task, error) {
	var task domain.Task
	err := s.db.Where("deleted_at IS NULL AND tenant_id = ? AND request_key = ?", tenantID, requestKey).
		First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// GetTaskByPendingSlot 按站点 + 占位摘要查询在途任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByPendingSlot(tenantID, slot string) (*domain.Task, error) {
	var task domain.Task
	err := s.db.Where("deleted_at IS NULL AND tenant_id = ? AND pending_slot = ?", tenantID, slot).
		First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// GetTaskByChildOrderID 按子订单 ID 查询任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByChildOrderID(childID uint) (*domain.Task, error) {
	var task domain.Task
	err := s.db.Where("deleted_at IS NULL AND child_order_id = ?", childID).
		First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// ClearPendingSlot 条件清空未付占位摘要。
func (s *Store) ClearPendingSlot(id uint, now time.Time) error {
	if id == 0 {
		return nil
	}
	result := s.db.Model(&domain.Task{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Updates(map[string]interface{}{
			"pending_slot": nil,
			"updated_at":   now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge task slot clear failed")
	}
	return nil
}

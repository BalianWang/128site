package gormstore

import (
	"errors"
	"strings"
	"time"

	"github.com/dujiao-next/internal/crypto"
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

// DecryptContactCiphertext 解密联系方式密文；密钥缺失或密文损坏返回错误。
// 仅后台授权审计场景调用，明文不落库、不进日志。
func (s *Store) DecryptContactCiphertext(ciphertext string) (string, error) {
	if strings.TrimSpace(ciphertext) == "" {
		return "", nil
	}
	if len(s.aesKey) == 0 {
		return "", errors.New("recharge contact encryption key missing")
	}
	plaintext, err := crypto.Decrypt(s.aesKey, ciphertext)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(plaintext), nil
}

// terminalReviewStatuses 不允许再登记后台复核结论的终态。
var terminalReviewStatuses = []string{
	string(gptdomain.StatusSucceeded),
	string(gptdomain.StatusClosed),
}

// RecordAdminReview 落库后台人工复核结论并追加事件；终态任务返回 (false, nil)。
func (s *Store) RecordAdminReview(id uint, reason, evidenceRef, operator string, now time.Time) (bool, error) {
	if id == 0 || strings.TrimSpace(reason) == "" {
		return false, nil
	}
	recorded := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		isTerminal := false
		for _, terminal := range terminalReviewStatuses {
			if string(task.Status) == terminal {
				isTerminal = true
				break
			}
		}
		if isTerminal {
			return nil
		}
		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND deleted_at IS NULL", id).
			Updates(map[string]any{
				"reason":     strings.TrimSpace(reason),
				"updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}
		event := gptdomain.Event{
			TaskID:      id,
			AttemptNo:   task.AttemptNo,
			Event:       "admin_review",
			FromStatus:  task.Status,
			Operator:    strings.TrimSpace(operator),
			EvidenceRef: strings.TrimSpace(evidenceRef),
			At:          now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		recorded = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return recorded, nil
}

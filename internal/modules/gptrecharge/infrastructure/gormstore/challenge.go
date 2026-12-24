package gormstore

import (
	"errors"
	"time"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// IssueChallenge 在事务内签发一次性挑战；条件复核版本、状态与冻结，
// 覆盖旧挑战摘要与到期时间；受影响行数必须恰好为 1。
func (s *Store) IssueChallenge(id uint, expectedVersion uint64, challengeDigest string, expiresAt time.Time, now time.Time) error {
	if id == 0 || challengeDigest == "" {
		return errors.New("recharge challenge issue missing input")
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND status = ? AND frozen_reason = ? AND deleted_at IS NULL",
			id, expectedVersion, string(gptdomain.StatusAwaitingAuth), "").
		Updates(map[string]any{
			"challenge_digest":     challengeDigest,
			"challenge_expires_at": expiresAt,
			"target_digest":       nil,
			"grant_ref_ciphertext": "",
			"grant_expires_at":    nil,
			"updated_at":           now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge challenge issue rejected")
	}
	return nil
}

// BindGrantPreview 事务内绑定已预览授权引用密文、目标摘要与授权期限；
// 条件复核版本、状态、冻结、在途挑战与挑战有效期；受影响行数必须恰好为 1。
func (s *Store) BindGrantPreview(id uint, expectedVersion uint64, grantCiphertext, targetDigest string, grantExpiresAt time.Time, now time.Time) error {
	if id == 0 || grantCiphertext == "" || targetDigest == "" {
		return errors.New("recharge grant preview missing input")
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND status = ? AND frozen_reason = ? AND challenge_digest IS NOT NULL "+
			"AND challenge_expires_at IS NOT NULL AND challenge_expires_at > ? AND deleted_at IS NULL",
			id, expectedVersion, string(gptdomain.StatusAwaitingAuth), "", now).
		Updates(map[string]any{
			"grant_ref_ciphertext": grantCiphertext,
			"target_digest":         targetDigest,
			"grant_expires_at":      grantExpiresAt,
			"updated_at":            now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge grant preview rejected")
	}
	return nil
}

// ConsumeChallenge 条件复核挑战摘要、到期时间与目标摘要后消费挑战；
// 命中一行返回 true，并发竞争 / 版本过期 / 已消费 / 过期 / 目标不符返回 (false, nil)。
func (s *Store) ConsumeChallenge(id uint, expectedVersion uint64, challengeDigest, targetDigest string, now time.Time) (bool, error) {
	if id == 0 || challengeDigest == "" || targetDigest == "" {
		return false, nil
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND status = ? AND frozen_reason = ? AND challenge_digest = ? "+
			"AND challenge_expires_at IS NOT NULL AND challenge_expires_at > ? AND target_digest = ? AND deleted_at IS NULL",
			id, expectedVersion, string(gptdomain.StatusAwaitingAuth), "", challengeDigest, now, targetDigest).
		Updates(map[string]any{
			"challenge_digest":      nil,
			"challenge_expires_at": nil,
			"updated_at":            now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// GetAttributedReceipt 按履约父单查询已归属实收；不存在返回 (nil, nil)。
func (s *Store) GetAttributedReceipt(fulfillmentOrderID uint) (*gptdomain.Receipt, error) {
	if fulfillmentOrderID == 0 {
		return nil, nil
	}
	var receipt gptdomain.Receipt
	err := s.db.Where("fulfillment_order_id = ? AND disposition = ? AND deleted_at IS NULL",
		fulfillmentOrderID, gptdomain.ReceiptDispositionAttributed).
		First(&receipt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &receipt, nil
}

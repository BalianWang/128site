package gormstore

import (
	"errors"
	"time"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// ErrChallengeRaceLost 表示消费挑战后的领取 CAS 未命中（并发竞争 / 版本过期 / 状态已变）；
// 必须随事务回滚，挑战保留可用，不得在挑战已擦除的情况下提交不一致状态。
var ErrChallengeRaceLost = errors.New("recharge challenge race lost")

// IssueChallenge 在事务内签发一次性挑战；条件复核版本、状态、冻结，
// 覆盖旧挑战摘要与到期时间并**推进版本**：重签即让旧挑战（及其迟到的预览、确认）
// 整体失效，不能只覆盖摘要——否则旧挑战的迟到预览会写进新挑战的上下文（缺陷 20）。
// 受影响行数必须恰好为 1。
func (s *Store) IssueChallenge(id uint, expectedVersion uint64, challengeDigest string, expiresAt time.Time, now time.Time) error {
	if id == 0 || challengeDigest == "" {
		return errors.New("recharge challenge issue missing input")
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND status = ? AND frozen_reason = ? AND deleted_at IS NULL",
			id, expectedVersion, string(gptdomain.StatusAwaitingAuth), "").
		Updates(map[string]any{
			// 重签推进乐观版本：旧版本上的迟到写入（预览/确认）一律命中 0 行。
			"version":                 expectedVersion + 1,
			"challenge_digest":        challengeDigest,
			"challenge_expires_at":    expiresAt,
			"target_digest":           nil,
			"target_account_id":       nil,
			"target_email_ciphertext": "",
			"grant_ref_ciphertext":    "",
			"grant_expires_at":        nil,
			"updated_at":              now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge challenge issue rejected")
	}
	return nil
}

// BindGrantPreview 事务内绑定已预览授权引用密文、目标摘要、目标账号 ID 与授权期限；
// 条件复核版本、状态、冻结、在途挑战与挑战有效期；受影响行数必须恰好为 1。
func (s *Store) BindGrantPreview(id uint, expectedVersion uint64, challengeDigest, grantCiphertext, targetDigest, targetAccountID, targetEmailCiphertext string, grantExpiresAt, now time.Time) error {
	if id == 0 || challengeDigest == "" || grantCiphertext == "" || targetDigest == "" || targetAccountID == "" || targetEmailCiphertext == "" {
		return errors.New("recharge grant preview missing input")
	}
	// 挑战摘要参与 CAS：预览只能绑定到"发起它的那个挑战"，重签后旧挑战的迟到预览
	// 命中 0 行被拒，不会写进新挑战上下文（缺陷 20）。
	//
	// 同一挑战内目标只锁定一次（缺陷 N05）：条件里要求目标尚未绑定，或已绑定的就是
	// 本次同一目标（重复预览幂等）；异目标覆盖命中 0 行被拒。写入同时推进版本，
	// 让并发读到旧版本的第二次预览也落空——只靠应用层读后比较挡不住两个请求都读到空。
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND status = ? AND frozen_reason = ? AND challenge_digest = ? "+
			"AND challenge_expires_at IS NOT NULL AND challenge_expires_at > ? AND deleted_at IS NULL "+
			"AND (target_digest IS NULL OR target_digest = '' OR target_digest = ?)",
			id, expectedVersion, string(gptdomain.StatusAwaitingAuth), "", challengeDigest, now, targetDigest).
		Updates(map[string]any{
			"version":                 expectedVersion + 1,
			"grant_ref_ciphertext":    grantCiphertext,
			"target_digest":           targetDigest,
			"target_account_id":       targetAccountID,
			"target_email_ciphertext": targetEmailCiphertext,
			"grant_expires_at":        grantExpiresAt,
			"updated_at":              now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge grant preview rejected")
	}
	return nil
}

// ConsumeChallengeAndQueue 在同一事务内复核挑战摘要、到期时间与目标摘要，消费挑战，
// 并把任务从 awaiting_auth 领取到 queued、追加事件；任一步失败整体回滚，挑战不被擦除。
// 挑战复核未命中返回 (false, nil)；领取 CAS 未命中返回 ErrChallengeRaceLost，事务回滚。
func (s *Store) ConsumeChallengeAndQueue(id uint, expectedVersion uint64, challengeDigest, targetDigest string, now time.Time) (bool, error) {
	if id == 0 || challengeDigest == "" || targetDigest == "" {
		return false, nil
	}

	claimed := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}

		consume := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND status = ? AND frozen_reason = ? AND challenge_digest = ? "+
				"AND challenge_expires_at IS NOT NULL AND challenge_expires_at > ? AND target_digest = ? AND deleted_at IS NULL",
				id, expectedVersion, string(gptdomain.StatusAwaitingAuth), "", challengeDigest, now, targetDigest).
			Updates(map[string]any{
				"challenge_digest":     nil,
				"challenge_expires_at": nil,
				"updated_at":           now,
			})
		if consume.Error != nil {
			return consume.Error
		}
		if consume.RowsAffected != 1 {
			return nil
		}

		claim := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND status = ? AND deleted_at IS NULL",
				id, expectedVersion, string(gptdomain.StatusAwaitingAuth)).
			Updates(map[string]any{
				"status":     string(gptdomain.StatusQueued),
				"version":    expectedVersion + 1,
				"updated_at": now,
			})
		if claim.Error != nil {
			return claim.Error
		}
		// 领取 CAS 未命中：必须返回错误让事务回滚，挑战保留可用；
		// 否则挑战已擦除而任务仍 awaiting_auth，形成静默不一致。
		if claim.RowsAffected != 1 {
			return ErrChallengeRaceLost
		}

		event := gptdomain.Event{
			TaskID:     id,
			AttemptNo:  task.AttemptNo,
			Event:      string(gptdomain.StatusQueued),
			FromStatus: gptdomain.StatusAwaitingAuth,
			ToStatus:   gptdomain.StatusQueued,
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

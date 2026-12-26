package gormstore

import (
	"errors"
	"strings"
	"time"

	"github.com/dujiao-next/internal/crypto"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// deniedRecoveryStatuses 不允许签发找回码的任务状态：只排除关单与履约终态。
// 待付款单也允许签发（付款前可保存码），但 transferableRecoveryStatuses 仍不允许
// 付款前换绑浏览器（缺陷 24）。
var deniedRecoveryStatuses = []any{
	string(gptdomain.StatusClosed),
	string(gptdomain.StatusSucceeded),
}

// transferableRecoveryStatuses 允许转移访问权的任务状态：只有"尚未外发"的任务可以换绑浏览器。
// 已外发（submitting / manual_review / refund_pending 等）的单据必须保留原单核查，
// 换绑会让新设备接管一张已经提交给上游的单，与"已外发保留原单核查"冲突。
// 精确边界以"worker 是否已领取"为准：queued 尚未领取可换绑；一旦进入 submitting 及之后
// （含 verification / processing）即视为已外发，一律不可转移；pending_payment 依设计 §28
// "付款前可保存码、付款后方可转移"亦不在白名单内。矩阵直测见 TestTransferOnRecoveryStatusGate。
var transferableRecoveryStatuses = []any{
	string(gptdomain.StatusQueued),
	string(gptdomain.StatusAwaitingAuth),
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

// ListTasksFiltered 按过滤条件分页列出任务，供后台复核；返回当前页任务与满足条件的总数。
func (s *Store) ListTasksFiltered(filter gptcontract.TaskListFilter) ([]*gptdomain.Task, int64, error) {
	q := s.db.Table("gpt_recharge_tasks AS t").Where("t.deleted_at IS NULL")
	if tenant := strings.TrimSpace(filter.TenantID); tenant != "" {
		q = q.Where("t.tenant_id = ?", tenant)
	}
	if status := strings.TrimSpace(filter.Status); status != "" {
		q = q.Where("t.status = ?", status)
	}
	if contact := strings.TrimSpace(filter.Contact); contact != "" {
		q = q.Where("t.contact_index = ?", s.contactIndex(contact))
	}
	if filter.CreatedFrom != nil {
		q = q.Where("t.created_at >= ?", *filter.CreatedFrom)
	}
	if filter.CreatedTo != nil {
		q = q.Where("t.created_at <= ?", *filter.CreatedTo)
	}
	if filter.OverdueBefore != nil {
		// 超时口径只认父单不可变 paid_at；JOIN orders 取 paid_at，不读任务 updated_at。
		// 仅 awaiting_auth 属于"已付款待补交"，其余状态不在待办范围。
		q = q.Joins("JOIN orders AS o ON o.id = t.parent_order_id AND o.deleted_at IS NULL").
			Where("t.status = ? AND o.paid_at IS NOT NULL AND o.paid_at <= ?",
				string(gptdomain.StatusAwaitingAuth), *filter.OverdueBefore)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, pageSize := normalizePage(filter.Page, filter.PageSize)
	var tasks []*gptdomain.Task
	err := q.Order("t.id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&tasks).Error
	if err != nil {
		return nil, 0, err
	}
	return tasks, total, nil
}

// ListTasksByParentOrderIDs 按父订单 ID 批量反查任务；供后台收款行补挂任务嵌套视图。
func (s *Store) ListTasksByParentOrderIDs(orderIDs []uint) ([]*gptdomain.Task, error) {
	if len(orderIDs) == 0 {
		return nil, nil
	}
	var tasks []*gptdomain.Task
	err := s.db.Where("deleted_at IS NULL AND parent_order_id IN ?", orderIDs).Find(&tasks).Error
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

// TransferOnRecovery 在事务内比较原码摘要后消费找回码、绑定目标摘要、递增访问版本与代次，
// 并把已在排队的任务退回待授权。
//
// codeDigest 必须由调用方按提交上来的明文码重新计算：只在事务外读出的候选行上比对摘要
// 是不够的——读与写之间重发过找回码（旧码已被覆盖）时，过期码仍会被消费（缺陷 07）。
// 转移清授权的同时推进 version 与（queued 时）attempt_no：已读出授权的旧 Worker 的
// CAS 必然失败，队列里旧代次的投递也会被代次复核拒绝，避免"旧授权继续领取"。
func (s *Store) TransferOnRecovery(id uint, expectedVersion uint64, codeDigest, targetDigest string, now time.Time) (bool, error) {
	if id == 0 || targetDigest == "" || codeDigest == "" {
		return false, nil
	}

	transferred := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if task.RecoveryDigest == nil || *task.RecoveryDigest != codeDigest {
			// 事务内摘要复核失败：码已被重发覆盖或从未签发。
			return nil
		}
		if !gptdomain.CanTransition(task.Status, gptdomain.StatusAwaitingAuth) {
			return nil
		}
		if task.UpstreamUUID != nil && strings.TrimSpace(*task.UpstreamUUID) != "" {
			// 已外发：保留原单核查，不允许换绑。
			return nil
		}

		requeue := task.Status == gptdomain.StatusQueued
		updates := map[string]any{
			"browser_digest": targetDigest,
			"access_version": expectedVersion + 1,
			"version":        task.Version + 1,
			// 摘要改写为"已消费"标记而不是清空：买家在响应丢失后重试时，服务端要靠它
			// 精确回执本次转移的原单，而不是在同联系方式的其它单里猜（R04 / N17 残留）。
			"recovery_digest":     gptdomain.ConsumedRecoveryDigest(codeDigest),
			"recovery_expires_at": nil,
			// 找回转移作废旧挑战与在途授权引用，旧设备无法再确认旧单。
			"challenge_digest":     nil,
			"challenge_expires_at": nil,
			"target_digest":        nil,
			"target_account_id":    nil,
			// 与 RequeueForAuthorization / RevokeAndAdvanceAttempt 同口径：退回待授权
			// 即擦除全部在途授权材料，含目标邮箱密文（复审 R02-O1 同类出口）。
			"target_email_ciphertext": "",
			"grant_ref_ciphertext":    "",
			"grant_expires_at":        nil,
			"updated_at":              now,
		}
		if requeue {
			// 已排队任务：转移即作废原授权链路，退回待授权并推进代次。
			updates["status"] = string(gptdomain.StatusAwaitingAuth)
			updates["attempt_no"] = task.AttemptNo + 1
			updates["next_action_at"] = nil
		}

		// 摘要与状态再进一次 SQL 条件：Go 侧比较基于事务内快照，PG Read Committed 下
		// 并发重发可能在快照与 UPDATE 之间生效，只有写语句自身带上摘要/状态约束才真正闭环。
		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND access_version = ? AND deleted_at IS NULL "+
				"AND status IN ? AND frozen_reason = ? AND recovery_digest = ? "+
				"AND (upstream_uuid IS NULL OR upstream_uuid = '') "+
				"AND (recovery_expires_at IS NULL OR recovery_expires_at > ?)",
				id, task.Version, expectedVersion, transferableRecoveryStatuses, "", codeDigest, now).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}

		event := gptdomain.Event{
			TaskID:     id,
			AttemptNo:  task.AttemptNo,
			Event:      "recovery_transfer",
			FromStatus: task.Status,
			ToStatus:   gptdomain.Status(task.Status),
			Operator:   "customer",
			At:         now,
		}
		if requeue {
			event.ToStatus = gptdomain.StatusAwaitingAuth
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		transferred = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return transferred, nil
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
		if gptdomain.IsTerminalReview(task.Status) {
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

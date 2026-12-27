package gormstore

import (
	"errors"
	"fmt"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

// GetTaskByID 按主键查询任务；不存在返回 (nil, nil)。
func (s *Store) GetTaskByID(id uint) (*gptdomain.Task, error) {
	if id == 0 {
		return nil, nil
	}
	var task gptdomain.Task
	err := s.db.Where("deleted_at IS NULL").First(&task, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// ClaimSubmit 事务内把 queued 原子领取到 submitting，固化本代次幂等键、执行租约与
// 不可变意图事件。版本 / 代次 / 状态 / 冻结 / 已绑定 UUID 任一不匹配返回 (false, nil)。
func (s *Store) ClaimSubmit(id uint, expectedVersion uint64, attemptNo int, idempotencyKey string, leaseAt, now time.Time) (bool, error) {
	if id == 0 || idempotencyKey == "" {
		return false, nil
	}
	if !gptdomain.CanTransition(gptdomain.StatusQueued, gptdomain.StatusSubmitting) {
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

		// 事实有效性必须与领取在同一条 CAS 里复核（缺陷 N08）：应用层在取额度、读卡、
		// 等数据库锁之前读过一次事实，从那次判断到这里可能已经跨过有效期；过期事实仍被
		// 领取就会拿它去外发。两条链路二选一：legacy 授权要求引用 / 目标 / 有效期齐备；
		// 会话链路任务不带 legacy grant 字段（引用 / 目标 / 目标邮箱均空），其会话可用性
		// 由提交前闸门与领取后的复核拦截。
		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND attempt_no = ? AND status = ? AND frozen_reason = ? "+
				"AND upstream_uuid IS NULL AND deleted_at IS NULL AND ( "+
				"  (grant_expires_at IS NOT NULL AND grant_expires_at > ? AND grant_ref_ciphertext <> '' AND target_account_id IS NOT NULL) "+
				"  OR (grant_ref_ciphertext = '' AND target_account_id IS NULL AND target_email_ciphertext = '') "+
				")",
				id, expectedVersion, attemptNo, string(gptdomain.StatusQueued), "", now).
			Updates(map[string]any{
				"status":          string(gptdomain.StatusSubmitting),
				"version":         expectedVersion + 1,
				"idempotency_key": idempotencyKey,
				"next_action_at":  leaseAt,
				"updated_at":      now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}

		dedup := dedupKeyFor(fmt.Sprintf("submit:%d:%d", id, attemptNo))
		event := gptdomain.Event{
			TaskID:     id,
			AttemptNo:  task.AttemptNo,
			Event:      "submit_intent",
			FromStatus: gptdomain.StatusQueued,
			ToStatus:   gptdomain.StatusSubmitting,
			Operator:   "worker",
			DedupKey:   &dedup,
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

// RequeueForAuthorization 事务内把授权已失效的 queued 任务退回 awaiting_auth：
// 推进版本与提交代次（作废旧代次的队列投递与在飞领取），清空授权与挑战，并留证事件。
// 只做 queued → awaiting_auth 的受控回收，不碰 submitting / processing 等在途状态。
func (s *Store) RequeueForAuthorization(id uint, expectedVersion uint64, attemptNo int, reason string, now time.Time) (bool, error) {
	if id == 0 {
		return false, nil
	}
	if !gptdomain.CanTransition(gptdomain.StatusQueued, gptdomain.StatusAwaitingAuth) {
		return false, nil
	}

	requeued := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if task.AttemptNo != attemptNo {
			return nil
		}

		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND attempt_no = ? AND status = ? AND frozen_reason = ? AND upstream_uuid IS NULL AND deleted_at IS NULL",
				id, expectedVersion, attemptNo, string(gptdomain.StatusQueued), "").
			Updates(map[string]any{
				"status":               string(gptdomain.StatusAwaitingAuth),
				"version":              expectedVersion + 1,
				"attempt_no":           task.AttemptNo + 1,
				"challenge_digest":     nil,
				"challenge_expires_at": nil,
				"target_digest":        nil,
				"target_account_id":    nil,
				// 授权目标邮箱密文同属在途授权材料：退回待授权后不得残留，否则下一次
				// 授权之前仍留着一份可解密的目标邮箱（复审 R02-O1）。
				"target_email_ciphertext": "",
				"grant_ref_ciphertext":    "",
				"grant_expires_at":        nil,
				"next_action_at":          nil,
				"reason":                  strings.TrimSpace(reason),
				"updated_at":              now,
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
			Event:       "requeue_authorization",
			FromStatus:  gptdomain.StatusQueued,
			ToStatus:    gptdomain.StatusAwaitingAuth,
			Operator:    "worker",
			EvidenceRef: strings.TrimSpace(reason),
			At:          now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		requeued = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return requeued, nil
}

// ReleaseSubmitForExpiredGrant 事务内撤销一次"授权在本代次领取之后过期"的提交（缺陷
// N08 / S02）。外呼前的最后一道闸门只允许在领取之后用当前时钟复核，撤销就必须是这条
// 闸门的反向动作：条件更新要求版本 / 代次 / submitting / 未绑定 UUID / 未冻结全部匹配，
// 命中才退回 awaiting_auth，并推进版本与提交代次把本次领取、租约与幂等键一并作废，
// 同时清空在途授权材料——下代次必须重新授权，不能拿旧授权再领一次。
func (s *Store) ReleaseSubmitForExpiredGrant(id uint, expectedVersion uint64, attemptNo int, reason string, now time.Time) (bool, error) {
	if id == 0 {
		return false, nil
	}
	if !gptdomain.CanTransition(gptdomain.StatusSubmitting, gptdomain.StatusAwaitingAuth) {
		return false, nil
	}

	released := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}

		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND attempt_no = ? AND status = ? AND frozen_reason = ? "+
				"AND upstream_uuid IS NULL AND deleted_at IS NULL",
				id, expectedVersion, attemptNo, string(gptdomain.StatusSubmitting), "").
			Updates(map[string]any{
				"status":               string(gptdomain.StatusAwaitingAuth),
				"version":              expectedVersion + 1,
				"attempt_no":           task.AttemptNo + 1,
				"challenge_digest":     nil,
				"challenge_expires_at": nil,
				"target_digest":        nil,
				"target_account_id":    nil,
				// 过期授权本身就是不可再用的事实：引用、期限与目标邮箱密文一起清掉，
				// 免得下一次提交拿一份已经失效的授权继续外呼（缺陷 19 / R02-O1）。
				"target_email_ciphertext": "",
				"grant_ref_ciphertext":    "",
				"grant_expires_at":        nil,
				"idempotency_key":         "",
				"next_action_at":          nil,
				"reason":                  strings.TrimSpace(reason),
				"updated_at":              now,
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
			Event:       "requeue_authorization",
			FromStatus:  gptdomain.StatusSubmitting,
			ToStatus:    gptdomain.StatusAwaitingAuth,
			Operator:    "worker",
			EvidenceRef: strings.TrimSpace(reason),
			At:          now,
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

// RecordAccepted 事务内保存受理 UUID、擦除在途授权与挑战，并 submitting→processing。
// 版本 / 状态 / 已绑定 UUID 不匹配返回 (false, nil)。
func (s *Store) RecordAccepted(id uint, expectedVersion uint64, accepted gptcontract.Accepted, attribution gptcontract.Attribution, now time.Time) (bool, error) {
	if id == 0 || accepted.UpstreamUUID == "" {
		return false, nil
	}
	if !gptdomain.CanTransition(gptdomain.StatusSubmitting, gptdomain.StatusProcessing) {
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

		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND status = ? AND upstream_uuid IS NULL AND deleted_at IS NULL",
				id, expectedVersion, string(gptdomain.StatusSubmitting)).
			Updates(map[string]any{
				"status":                  string(gptdomain.StatusProcessing),
				"version":                 expectedVersion + 1,
				"upstream_uuid":           accepted.UpstreamUUID,
				"attributed_order_type":   attribution.OrderType,
				"attributed_plan_type":    attribution.PlanType,
				"attributed_card_digest":  attribution.CardDigest,
				"attributed_email_digest": attribution.EmailDigest,
				"attributed_attempt_no":   attribution.AttemptNo,
				"challenge_digest":        nil,
				"challenge_expires_at":    nil,
				"target_digest":           nil,
				"target_account_id":       nil,
				"grant_ref_ciphertext":    "",
				"grant_expires_at":        nil,
				"next_action_at":          nil,
				"updated_at":              now,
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
			Event:       "accepted",
			FromStatus:  gptdomain.StatusSubmitting,
			ToStatus:    gptdomain.StatusProcessing,
			Operator:    "worker",
			EvidenceRef: accepted.UpstreamUUID,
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

// MarkManualReview 事务内把不确定结果冻结到 manual_review，保留脱敏证据；
// 不擦除已有授权事实。仅允许 submitting→manual_review（状态机显式边）；版本 / 状态不匹配返回 (false, nil)。
func (s *Store) MarkManualReview(id uint, expectedVersion uint64, attemptNo int, reason, evidenceRef string, failure gptdomain.FailureEvidence, now time.Time) (bool, error) {
	if id == 0 || reason == "" {
		return false, nil
	}
	if !gptdomain.CanTransition(gptdomain.StatusSubmitting, gptdomain.StatusManualReview) {
		return false, nil
	}

	marked := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}

		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND status = ? AND deleted_at IS NULL",
				id, expectedVersion, string(gptdomain.StatusSubmitting)).
			Updates(map[string]any{
				"status":         string(gptdomain.StatusManualReview),
				"version":        expectedVersion + 1,
				"reason":         reason,
				"frozen_reason":  reason,
				"next_action_at": nil,
				"updated_at":     now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}

		event := gptdomain.Event{
			TaskID:            id,
			AttemptNo:         attemptNo,
			Event:             string(gptdomain.StatusManualReview),
			FromStatus:        task.Status,
			ToStatus:          gptdomain.StatusManualReview,
			Operator:          "worker",
			EvidenceRef:       evidenceRef,
			FailureHTTPStatus: failure.HTTPStatus,
			FailureCode:       failure.Code,
			At:                now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		marked = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return marked, nil
}

// LatestDefiniteFailureEvidence 读取指定代次最近一条 manual_review 失败冻结事件的受控
// 证据；事件存在但状态 / 业务码均缺失时按无证据返回 (nil, nil)。
func (s *Store) LatestDefiniteFailureEvidence(taskID uint, attemptNo int) (*gptdomain.FailureEvidence, error) {
	if taskID == 0 {
		return nil, nil
	}
	var event gptdomain.Event
	err := s.db.
		Where("task_id = ? AND attempt_no = ? AND event = ?", taskID, attemptNo, string(gptdomain.StatusManualReview)).
		Order("id DESC").First(&event).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if event.FailureHTTPStatus == 0 && event.FailureCode == 0 {
		return nil, nil
	}
	return &gptdomain.FailureEvidence{
		AttemptNo:  event.AttemptNo,
		HTTPStatus: event.FailureHTTPStatus,
		Code:       event.FailureCode,
	}, nil
}

// HasOtherAttemptFailureEvidence 是否存在其它代次的 manual_review 失败冻结事件。
func (s *Store) HasOtherAttemptFailureEvidence(taskID uint, currentAttempt int) (bool, error) {
	if taskID == 0 {
		return false, nil
	}
	var count int64
	err := s.db.Model(&gptdomain.Event{}).
		Where("task_id = ? AND attempt_no <> ? AND event = ?", taskID, currentAttempt, string(gptdomain.StatusManualReview)).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// ListTaskOutboundEvidence 列出任务全部代次的受理引用事件；事件名与 LatestLateAccepted
// 口径一致（accepted_evidence / late_evidence），只回当代次与上游单号。
func (s *Store) ListTaskOutboundEvidence(taskID uint) ([]gptcontract.OutboundEvidence, error) {
	if taskID == 0 {
		return nil, nil
	}
	var events []gptdomain.Event
	err := s.db.
		Where("task_id = ? AND event IN ? AND evidence_ref <> ''", taskID,
			[]string{acceptedEvidenceEvent, "late_evidence"}).
		Order("id ASC").Find(&events).Error
	if err != nil {
		return nil, err
	}
	out := make([]gptcontract.OutboundEvidence, 0, len(events))
	for _, e := range events {
		out = append(out, gptcontract.OutboundEvidence{
			AttemptNo:    e.AttemptNo,
			UpstreamUUID: strings.TrimSpace(e.EvidenceRef),
		})
	}
	return out, nil
}

// RecordHoldRisk 追加退款保留预占的风险原因事件；只留受控 token 与脱敏引用，不改状态。
func (s *Store) RecordHoldRisk(taskID uint, attemptNo int, reasonToken, evidenceRef string, now time.Time) (bool, error) {
	if taskID == 0 || strings.TrimSpace(reasonToken) == "" {
		return false, nil
	}
	event := gptdomain.Event{
		TaskID:      taskID,
		AttemptNo:   attemptNo,
		Event:       "refund_hold_risk",
		Operator:    "system",
		EvidenceRef: strings.TrimSpace(reasonToken),
		At:          now,
	}
	if strings.TrimSpace(evidenceRef) != "" {
		event.EvidenceRef = strings.TrimSpace(reasonToken) + ":" + strings.TrimSpace(evidenceRef)
	}
	if err := s.db.Create(&event).Error; err != nil {
		return false, err
	}
	return true, nil
}

// ResumeExpiredReview 会话过期类人工复核单的受控恢复：复核版本 / 原状态（manual_review）
// 与冻结原因（FrozenReasonSessionExpired）后，清冻结原因回到 awaiting_auth。
// 条件不命中返回 (false, nil)；不推进提交代次、不清空在途授权材料。
func (s *Store) ResumeExpiredReview(id uint, expectedVersion uint64, now time.Time) (bool, error) {
	if id == 0 {
		return false, nil
	}
	resumed := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND status = ? AND frozen_reason = ? AND deleted_at IS NULL",
				id, expectedVersion, string(gptdomain.StatusManualReview), gptdomain.FrozenReasonSessionExpired).
			Updates(map[string]any{
				"status":        string(gptdomain.StatusAwaitingAuth),
				"frozen_reason": "",
				"version":       expectedVersion + 1,
				"updated_at":    now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}
		event := gptdomain.Event{
			TaskID:     id,
			AttemptNo:  task.AttemptNo,
			Event:      "resume_after_session_expired",
			FromStatus: gptdomain.StatusManualReview,
			ToStatus:   gptdomain.StatusAwaitingAuth,
			Operator:   "customer",
			At:         now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		resumed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return resumed, nil
}

// acceptedEvidenceEvent 受理引用证据的事件名。与 late_evidence 分开取名，是为了让
// "迟到的受理回包"与"本代次受理异常现场"在审计里可区分，查询时一并认。
const acceptedEvidenceEvent = "accepted_evidence"

// RecordAcceptedEvidence 登记受理异常现场的上游受理引用：只落证据事件，不改状态、
// 不推进版本、不写 upstream_uuid。任务已由 MarkManualReview 冻结，这里补的是"上游
// 到底建了哪一单"这条事实，后台据此做只读补查（缺陷 N08 残留）。
func (s *Store) RecordAcceptedEvidence(id uint, attemptNo int, reason, upstreamUUID string, now time.Time) (bool, error) {
	upstreamUUID = strings.TrimSpace(upstreamUUID)
	if id == 0 || upstreamUUID == "" {
		return false, nil
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "accepted_evidence"
	}

	created := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		dedup := dedupKeyFor(fmt.Sprintf("accepted:%d:%d", id, attemptNo))
		event := gptdomain.Event{
			TaskID:     id,
			AttemptNo:  attemptNo,
			Event:      acceptedEvidenceEvent,
			FromStatus: task.Status,
			ToStatus:   task.Status,
			Operator:   "worker",
			// upstream_uuid 列宽 80 < evidence_ref 列宽 255，原样落库不会截断。
			EvidenceRef: upstreamUUID,
			DedupKey:    &dedup,
			At:          now,
		}
		if err := tx.Create(&event).Error; err != nil {
			if isUniqueViolation(err) {
				return nil
			}
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return created, nil
}

// LatestLateAccepted 取本代次受理引用证据里保存的上游 UUID；没有返回空串。
// 冻结先赢（冲正 / 收款冲突 / 人工）时受理回执只落成证据事件、任务上的 upstream_uuid
// 永远是空，后台只读补查要靠它把原请求找回来（缺陷 N08）。受理引用有两个来源：
// 迟到回包（late_evidence）与受理异常现场（accepted_evidence），一并认；
// 上游报错类证据不带可补查的请求标识，仍按不可补查处理。
func (s *Store) LatestLateAccepted(id uint, attemptNo int) (string, error) {
	if id == 0 {
		return "", nil
	}
	rows := make([]gptdomain.Event, 0, 1)
	err := s.db.
		Where("task_id = ? AND attempt_no = ? AND event IN ? AND evidence_ref <> ''",
			id, attemptNo, []string{"late_evidence", acceptedEvidenceEvent}).
		Order("id DESC").Limit(1).Find(&rows).Error
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return strings.TrimSpace(rows[0].EvidenceRef), nil
}

// FreezeLateEvidence 登记旧代次迟到结果的脱敏证据并尽力冻结任务：证据事件按
// task+attempt 去重，先落库；冻结用重读后的当前版本/状态 CAS，行已被推进导致
// 未命中不影响证据留痕。不覆盖当前代次、UUID 与状态事实；返回是否冻结成功。
func (s *Store) FreezeLateEvidence(id uint, attemptNo int, reason, evidenceRef string, now time.Time) (bool, error) {
	if id == 0 || reason == "" {
		return false, nil
	}

	frozen := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var task gptdomain.Task
		if err := tx.Where("deleted_at IS NULL").First(&task, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}

		// 1. 证据事件先落库：仅脱敏字段，按 task+attempt 去重；重复迟到回执不重复写。
		dedup := dedupKeyFor(fmt.Sprintf("late:%d:%d", id, attemptNo))
		event := gptdomain.Event{
			TaskID:      id,
			AttemptNo:   attemptNo,
			Event:       "late_evidence",
			FromStatus:  task.Status,
			EvidenceRef: evidenceRef,
			Operator:    "worker",
			DedupKey:    &dedup,
			At:          now,
		}
		if err := tx.Create(&event).Error; err != nil {
			if !isUniqueViolation(err) {
				return err
			}
		}

		// 2. 尽力冻结：以重读后的当前版本/状态 CAS；未命中保留事件，不覆盖当前事实。
		// 冻结原因只补空：冲正 / 收款冲突 / 人工复核抢先在冻结的任务，其原因是资金事实的
		// 第一现场，迟到回执不得把它改写成"迟到的受理回包"（缺陷 N08）。
		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND status = ? AND deleted_at IS NULL",
				id, task.Version, string(task.Status)).
			Updates(map[string]any{
				"frozen_reason": gorm.Expr("CASE WHEN frozen_reason = '' THEN ? ELSE frozen_reason END", reason),
				"reason":        gorm.Expr("CASE WHEN reason = '' THEN ? ELSE reason END", reason),
				"version":       task.Version + 1,
				"updated_at":    now,
			})
		if result.Error != nil {
			return result.Error
		}
		frozen = result.RowsAffected == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	return frozen, nil
}

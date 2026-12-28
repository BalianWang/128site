package gormstore

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/shared/money"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// refundClaimableDispositions 允许认领本地退款的收款行处置。
var refundClaimableDispositions = []string{
	gptdomain.ReceiptDispositionAttributed,
	gptdomain.ReceiptDispositionException,
}

// GetReceiptByIDForUpdate 锁内读取收款行；不存在返回 (nil, nil)。
func (s *Store) GetReceiptByIDForUpdate(id uint) (*gptdomain.Receipt, error) {
	if id == 0 {
		return nil, nil
	}
	var receipt gptdomain.Receipt
	err := s.db.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND deleted_at IS NULL", id).
		First(&receipt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &receipt, nil
}

// ClaimReceiptRefund 条件认领收款行退款：仅在原处置为 attributed/exception 且尚无
// 请求号时写入稳定唯一的退款请求号；命中一行返回 true。经办人快照随任务事件留痕。
func (s *Store) ClaimReceiptRefund(receipt *gptdomain.Receipt, requestNo, operator string, operatorID uint, now time.Time) (bool, error) {
	if receipt == nil || strings.TrimSpace(requestNo) == "" || operatorID == 0 {
		return false, nil
	}
	claimedAt := now.UTC()
	// 重新认领只追加新请求事实：上一次的终止依据、核验证据与终止标记必须原样保留，
	// 否则"上次凭什么终止"在重领后无从追溯（缺陷 N15）。
	result := s.db.Model(&gptdomain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL AND refund_request_no IS NULL AND disposition IN ?",
			receipt.ID, refundClaimableDispositions).
		Updates(map[string]any{
			"refund_request_no":  requestNo,
			"refund_operator_id": operatorID,
			"refund_claimed_at":  claimedAt,
			"refund_history": appendRefundFact(s.loadRefundHistory(receipt.ID), refundFact{
				Action:     "claim",
				RequestNo:  requestNo,
				OperatorID: operatorID,
				At:         claimedAt,
			}),
			"updated_at": now,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// ConfirmReceiptRefund 渠道退款核实到账后落账：处置置 refunded，持久化可选渠道退款号。
// 已落账的收款行重复调用由应用层幂等复核，本方法不重复写账本。
// CAS 守卫：只允许从已认领在途退款的 attributed/exception 行进入 refunded；
// 已 reversed / refunded / refund_cancelled 的行不得被无条件翻转，避免退款事实与
// 冲正账本互相覆盖。
func (s *Store) ConfirmReceiptRefund(receipt *gptdomain.Receipt, proof gptcontract.RefundProof, now time.Time) error {
	if receipt == nil {
		return errors.New("recharge receipt is nil")
	}
	updates := map[string]any{
		"disposition": gptcontract.ReceiptDispositionRefunded,
		"updated_at":  now,
		// 核验留痕：核验时间、脱敏证据引用与经办人随账本一并持久化（缺陷 16）。
		"refund_verified_at":  proof.VerifiedAt.UTC(),
		"refund_evidence_ref": strings.TrimSpace(proof.EvidenceRef),
		"refund_verified_by":  proof.OperatorID,
	}
	channelRefundNo := ""
	if proof.ChannelRefundNo != nil {
		channelRefundNo = strings.TrimSpace(*proof.ChannelRefundNo)
		updates["channel_refund_no"] = channelRefundNo
	}
	// 落账事实同样追加：认领人、核验人、证据与渠道退款号各留一条，便于两名财务交接时
	// 一眼看清谁认领、谁核验（缺陷 N15）。
	updates["refund_history"] = appendRefundFact(s.loadRefundHistory(receipt.ID), refundFact{
		Action:          "confirm",
		RequestNo:       receiptRefundRequestNo(receipt),
		OperatorID:      receiptRefundOperatorID(receipt),
		VerifiedBy:      proof.OperatorID,
		EvidenceRef:     strings.TrimSpace(proof.EvidenceRef),
		ChannelRefundNo: channelRefundNo,
		Amount:          proof.Amount.String(),
		At:              proof.VerifiedAt.UTC(),
	})
	result := s.db.Model(&gptdomain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL AND disposition IN ? AND refund_request_no IS NOT NULL",
			receipt.ID, refundClaimableDispositions).
		Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge receipt confirm rejected")
	}
	return nil
}

// reversalFactsUpdates 冲正登记的统一字段集：处置、扣回金额、脱敏证据引用、核验人、
// 核验时间与短标签。扣回金额必须落独立列而不是塞进 audit_reason 自由文本——重放核对与
// 对账都要拿它逐字比对，塞文本既会被 varchar(64) 截断，也没法可靠比较（缺陷 N07）。
func reversalFactsUpdates(disposition string, amount money.Amount, channelRefundNo, evidenceRef string,
	operatorID uint, auditTag string, now time.Time) map[string]any {
	updates := map[string]any{
		"disposition":         disposition,
		"reversal_amount":     amount,
		"refund_evidence_ref": strings.TrimSpace(evidenceRef),
		"refund_verified_at":  now,
		"audit_reason":        auditReasonFor(auditTag),
		"updated_at":          now,
	}
	if operatorID != 0 {
		updates["refund_verified_by"] = operatorID
	}
	if no := strings.TrimSpace(channelRefundNo); no != "" {
		updates["channel_refund_no"] = no
	}
	return updates
}

// MarkReceiptReversed 登记渠道外部退款 / 冲正：处置置 reversed，保留原实收事实与
// 脱敏证据引用；不回写已成功交付、不释放预留卡。
// CAS 守卫：已被本地退款认领（refund_request_no 非空）的在途行拒绝冲正，
// 退款与冲正互不抢占（设计 §4 互斥）。
func (s *Store) MarkReceiptReversed(receipt *gptdomain.Receipt, reversalAmount money.Amount,
	channelRefundNo, evidenceRef string, operatorID uint, now time.Time) error {
	if receipt == nil {
		return errors.New("recharge receipt is nil")
	}
	updates := reversalFactsUpdates(gptcontract.ReceiptDispositionReversed, reversalAmount,
		channelRefundNo, evidenceRef, operatorID, "channel_reversal", now)
	if strings.TrimSpace(channelRefundNo) != "" {
		updates["channel_refund_no"] = strings.TrimSpace(channelRefundNo)
	}
	result := s.db.Model(&gptdomain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL AND disposition IN ? AND refund_request_no IS NULL",
			receipt.ID, refundClaimableDispositions).
		Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge receipt reversal rejected")
	}
	return nil
}

// MarkReceiptPartiallyReversed 登记渠道外部部分冲正（少收）：处置置 partial_reversed，
// 原实收金额、归属与交付事实一律不变；本次扣回金额与证据引用写入审计原因，可选记录
// 渠道退款号。partial_reversed 不在可认领退款处置白名单内，因此天然挡住本地再退款。
func (s *Store) MarkReceiptPartiallyReversed(receipt *gptdomain.Receipt, clawback money.Amount,
	channelRefundNo, evidenceRef string, operatorID uint, now time.Time) error {
	if receipt == nil {
		return errors.New("recharge receipt is nil")
	}
	updates := reversalFactsUpdates(gptcontract.ReceiptDispositionPartialReversed, clawback,
		channelRefundNo, evidenceRef, operatorID, "partial_reversal", now)
	result := s.db.Model(&gptdomain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL AND disposition IN ? AND refund_request_no IS NULL",
			receipt.ID, refundClaimableDispositions).
		Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gptcontract.ErrRefundNotEligible
	}
	return nil
}

// ResolveUnpaidReceiptRefund 未决退款核实渠道已终止且确证未退后解冻：只清除在途请求号，
// **保留原处置**（attributed / exception）作为归属事实，记录审计原因；不恢复旧授权或
// queued 代次。把处置改成 refund_cancelled 会让任务回到可履约状态却查不到 attributed。
func (s *Store) ResolveUnpaidReceiptRefund(receipt *gptdomain.Receipt, proof gptcontract.RefundProof, now time.Time) error {
	if receipt == nil {
		return errors.New("recharge receipt is nil")
	}
	// 解冻同样留痕：核验时间、经办人、脱敏回执引用与终止依据，避免"只清标记、
	// 查不到谁凭什么解冻"（缺陷 16）。
	result := s.db.Model(&gptdomain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL AND disposition IN ? AND refund_request_no IS NOT NULL",
			receipt.ID, refundClaimableDispositions).
		Updates(map[string]any{
			"refund_request_no":         nil,
			"refund_verified_at":        proof.VerifiedAt.UTC(),
			"refund_verified_by":        proof.OperatorID,
			"refund_evidence_ref":       strings.TrimSpace(proof.EvidenceRef),
			"refund_channel_terminated": proof.ChannelTerminated,
			"refund_termination_ref":    strings.TrimSpace(proof.TerminationRef),
			"refund_history": appendRefundFact(s.loadRefundHistory(receipt.ID), refundFact{
				Action:            "resolve_unpaid",
				RequestNo:         receiptRefundRequestNo(receipt),
				OperatorID:        proof.OperatorID,
				VerifiedBy:        proof.OperatorID,
				EvidenceRef:       strings.TrimSpace(proof.EvidenceRef),
				TerminationRef:    strings.TrimSpace(proof.TerminationRef),
				ChannelTerminated: proof.ChannelTerminated,
				At:                proof.VerifiedAt.UTC(),
			}),
			"audit_reason": auditReasonFor("unpaid_refund_resolved:" + receipt.Disposition),
			"updated_at":   now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge receipt unpaid resolve rejected")
	}
	return nil
}

// ListReceiptsByOrderID 按父单检索全部收款行（含异常款），按 ID 排序供对账复核。
func (s *Store) ListReceiptsByOrderID(orderID uint) ([]*gptdomain.Receipt, error) {
	if orderID == 0 {
		return nil, nil
	}
	var receipts []*gptdomain.Receipt
	err := s.db.Where("order_id = ? AND deleted_at IS NULL", orderID).
		Order("id ASC").Find(&receipts).Error
	if err != nil {
		return nil, err
	}
	return receipts, nil
}

// FreezeTask 冻结任务（外部冲正、同流水实收冲突共用）：状态边允许时推进到
// manual_review，否则保留原状态并置冻结原因；已受理 UUID、授权与历史交付事实一律
// 不擦除、不回池。
func (s *Store) FreezeTask(task *gptdomain.Task, reason, evidenceRef string, now time.Time) (bool, error) {
	if task == nil || task.ID == 0 || strings.TrimSpace(reason) == "" {
		return false, nil
	}
	// 冻结原因只补空：任务若已被人工复核或其他渠道事实冻结，保留首个原因作为
	// 审计事实，冲正不得覆盖。原因字段用 CASE 原地保留，避免"读-改-写"竞态。
	updates := map[string]any{
		"frozen_reason": gorm.Expr("CASE WHEN frozen_reason = '' THEN ? ELSE frozen_reason END", reason),
		"reason":        gorm.Expr("CASE WHEN reason = '' THEN ? ELSE reason END", reason),
		"version":       task.Version + 1,
		"updated_at":    now,
	}
	target := task.Status
	if gptdomain.CanTransition(task.Status, gptdomain.StatusManualReview) {
		target = gptdomain.StatusManualReview
		updates["status"] = string(target)
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND status = ? AND deleted_at IS NULL",
			task.ID, task.Version, string(task.Status)).
		Updates(updates)
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		return false, nil
	}
	event := gptdomain.Event{
		TaskID:      task.ID,
		AttemptNo:   task.AttemptNo,
		Event:       string(target),
		FromStatus:  task.Status,
		ToStatus:    target,
		Operator:    operatorForFreeze(reason),
		EvidenceRef: evidenceRef,
		At:          now,
	}
	if err := s.db.Create(&event).Error; err != nil {
		return false, err
	}
	return true, nil
}

// ClaimRefundTransition 退款链路的任务状态 CAS：复核版本 / 原状态 / 未删除 / 未冻结，
// 命中一行推进到目标状态、版本 +1，并追加带经办人的事件。冻结任务不参与退款迁移；
// 状态机不允许的迁移返回 (false, nil)。
func (s *Store) ClaimRefundTransition(task *gptdomain.Task, from, to gptdomain.Status, operator string, now time.Time) (bool, error) {
	if task == nil || task.ID == 0 {
		return false, nil
	}
	if !gptdomain.CanTransition(from, to) {
		return false, nil
	}
	updates := map[string]any{
		"status":     string(to),
		"version":    task.Version + 1,
		"updated_at": now,
	}
	if to == gptdomain.StatusAwaitingAuth {
		// 退回"全新授权"必须连同旧授权一起作废（缺陷 N06）：解冻后旧挑战、目标与授权
		// 引用都还在的话，买家可以直接用解冻前那份授权确认，等于绕过二次授权。
		// 与授权过期释放（ReleaseExpiredQueued）同一口径：清挑战 / 目标 / 引用与期限，
		// 推进提交代次，让旧代次的迟到预览、确认与受理回包全部失效。
		updates["attempt_no"] = task.AttemptNo + 1
		updates["challenge_digest"] = nil
		updates["challenge_expires_at"] = nil
		updates["target_digest"] = nil
		updates["target_account_id"] = nil
		updates["target_email_ciphertext"] = ""
		updates["grant_ref_ciphertext"] = ""
		updates["grant_expires_at"] = nil
		updates["next_action_at"] = nil
		updates["reason"] = "refund_resolved_requeue_authorization"
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND status = ? AND deleted_at IS NULL AND frozen_reason = ?",
			task.ID, task.Version, string(from), "").
		Updates(updates)
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		return false, nil
	}
	event := gptdomain.Event{
		TaskID:     task.ID,
		AttemptNo:  task.AttemptNo,
		Event:      string(to),
		FromStatus: from,
		ToStatus:   to,
		Operator:   operator,
		At:         now,
	}
	if err := s.db.Create(&event).Error; err != nil {
		return false, err
	}
	return true, nil
}

// eventRefundDecision 是登记可退款裁决的受控事件类型；普通复核备注使用 admin_review，
// 二者在事件表中严格分离，备注不能授权退款。
const eventRefundDecision = "refund_decision"

// decisionDedupKey 把裁决绑定的收款行 / 版本 / 代次编进事件去重键，供认领时精确回读。
func decisionDedupKey(receiptID uint, version uint64, attemptNo int) string {
	return "receipt:" + strconv.FormatUint(uint64(receiptID), 10) +
		"/v:" + strconv.FormatUint(version, 10) +
		"/a:" + strconv.Itoa(attemptNo)
}

// parseDecisionDedupKey 回读去重键；格式不符返回 ok=false。
func parseDecisionDedupKey(key string) (receiptID uint, version uint64, attemptNo int, ok bool) {
	receiptPart, rest, hasVersion := strings.Cut(key, "/v:")
	versionPart, attemptPart, hasAttempt := strings.Cut(rest, "/a:")
	head, idPart, hasReceipt := strings.Cut(receiptPart, ":")
	if !hasVersion || !hasAttempt || !hasReceipt || head != "receipt" {
		return 0, 0, 0, false
	}
	id, err := strconv.ParseUint(idPart, 10, 64)
	if err != nil || id == 0 {
		return 0, 0, 0, false
	}
	version, err = strconv.ParseUint(versionPart, 10, 64)
	if err != nil {
		return 0, 0, 0, false
	}
	attemptNo, err = strconv.Atoi(attemptPart)
	if err != nil {
		return 0, 0, 0, false
	}
	return uint(id), version, attemptNo, true
}

// RecordRefundDecision 同事务登记可退款裁决事件；终态任务、快照过期、非失败冻结、
// 收款行不匹配 / 存在未解决冲突或冲正事实时一律不登记。裁决不改动任务状态、版本、
// 代次与其他冻结。预期版本条件不命中即拒绝，不用重读版本覆盖经办人看到的快照版本。
func (s *Store) RecordRefundDecision(task *gptdomain.Task, receiptID uint, evidenceRef, operator string, now time.Time) (bool, error) {
	if task == nil || task.ID == 0 || receiptID == 0 {
		return false, nil
	}
	evidenceRef = strings.TrimSpace(evidenceRef)
	operator = strings.TrimSpace(operator)
	if evidenceRef == "" || operator == "" {
		return false, nil
	}
	recorded := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var current gptdomain.Task
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("deleted_at IS NULL").First(&current, task.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		// 预期版本 / 代次条件：调用方快照已被并发推进即拒绝登记。
		if current.Version != task.Version || current.AttemptNo != task.AttemptNo {
			return nil
		}
		if gptdomain.IsTerminalReview(current.Status) {
			return nil
		}
		// 资格两元判定（原因 + 同尝试受控证据），与应用层 RecordRefundDecision 同一口径。
		evidence, err := latestDefiniteFailureEvidenceTx(tx, current.ID, current.AttemptNo)
		if err != nil {
			return err
		}
		evidenceSnapshot := gptdomain.FailureEvidence{AttemptNo: current.AttemptNo}
		if evidence != nil {
			evidenceSnapshot = *evidence
		}
		if verdict := gptdomain.RefundDecisionEligibility(current.FrozenReason, current.AttemptNo, evidenceSnapshot); !verdict.Eligible {
			return nil
		}
		// 收款行归属与未解决冲突 / 冲正事实锁内复核：首因白名单通过不代表裁决可受理，
		// 收据行上的矛盾观测、冲正金额或证据冲突标记独立阻断。
		var receipt gptdomain.Receipt
		rerr := tx.Where("id = ? AND deleted_at IS NULL", receiptID).First(&receipt).Error
		if errors.Is(rerr, gorm.ErrRecordNotFound) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
		if gptdomain.ReceiptBlockedForRefundDecision(&receipt) {
			return nil
		}
		blocked, err := hasChannelFreezeEvent(tx, current.ID)
		if err != nil {
			return err
		}
		if blocked {
			return nil
		}
		event := gptdomain.Event{
			TaskID:      current.ID,
			AttemptNo:   current.AttemptNo,
			Event:       eventRefundDecision,
			FromStatus:  current.Status,
			ToStatus:    gptdomain.Status(current.FrozenReason),
			Operator:    operator,
			EvidenceRef: evidenceRef,
			DedupKey:    strPtr(decisionDedupKey(receiptID, current.Version, current.AttemptNo)),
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

// latestDefiniteFailureEvidenceTx 在给定事务内读取指定代次最近一条明确失败冻结事件的
// 受控证据；无事件或字段缺失返回 (nil, nil)。供退款裁决资格锁内复核。
func latestDefiniteFailureEvidenceTx(tx *gorm.DB, taskID uint, attemptNo int) (*gptdomain.FailureEvidence, error) {
	var event gptdomain.Event
	err := tx.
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

// hasChannelFreezeEvent 是否存在渠道事实冻结（收款行冲突 / 外部冲正）事件。FreezeTask
// 保留首因用于审计，后续冲突只补空原因，未解决的冲突 / 冲正事实只能从冻结事件识别。
func hasChannelFreezeEvent(tx *gorm.DB, taskID uint) (bool, error) {
	var count int64
	err := tx.Model(&gptdomain.Event{}).
		Where("task_id = ? AND operator IN ?", taskID, []string{
			gptdomain.FreezeOperatorPayment,
			gptdomain.FreezeOperatorReversal,
		}).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// LatestRefundDecision 读取任务最近一条裁决；没有或格式损坏时返回 (nil, nil)。
func (s *Store) LatestRefundDecision(taskID uint) (*gptcontract.RefundDecision, error) {
	if taskID == 0 {
		return nil, nil
	}
	var event gptdomain.Event
	err := s.db.Where("task_id = ? AND event = ?", taskID, eventRefundDecision).
		Order("id DESC").First(&event).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	receiptID, version, attemptNo, ok := parseDecisionDedupKey(derefStr(event.DedupKey))
	if !ok {
		return nil, nil
	}
	return &gptcontract.RefundDecision{
		TaskID:       event.TaskID,
		ReceiptID:    receiptID,
		Version:      version,
		AttemptNo:    attemptNo,
		FrozenReason: string(event.ToStatus),
		EvidenceRef:  strings.TrimSpace(event.EvidenceRef),
		Operator:     strings.TrimSpace(event.Operator),
		At:           event.At,
	}, nil
}

// ClaimRefundAfterDecision 已裁决失败冻结的专用 CAS：只认裁决绑定的同一收款行 / 版本 /
// 代次 / 原状态 / 冻结原因全部匹配的裁决，命中后 manual_review → refund_pending 并清除
// 本次失败冻结。收款行存在未解决冲突 / 冲正事实时整笔不命中、随事务回滚。
func (s *Store) ClaimRefundAfterDecision(task *gptdomain.Task, receiptID uint, operator string, now time.Time) (bool, error) {
	if task == nil || task.ID == 0 || receiptID == 0 {
		return false, nil
	}
	if !gptdomain.CanTransition(gptdomain.StatusManualReview, gptdomain.StatusRefundPending) {
		return false, nil
	}
	// 纵深防御：认领前在仓储层复核最近一条裁决仍绑定本收款行 / 版本 / 代次，不只靠应用层比对。
	var verdict gptdomain.Event
	err := s.db.Where("task_id = ? AND event = ?", task.ID, eventRefundDecision).
		Order("id DESC").First(&verdict).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	verdictReceipt, verdictVersion, verdictAttempt, ok := parseDecisionDedupKey(derefStr(verdict.DedupKey))
	if !ok || verdictReceipt != receiptID || verdictAttempt != task.AttemptNo || verdictVersion != task.Version {
		return false, nil
	}
	var receipt gptdomain.Receipt
	rerr := s.db.Where("id = ? AND deleted_at IS NULL", receiptID).First(&receipt).Error
	if errors.Is(rerr, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if rerr != nil {
		return false, rerr
	}
	if gptdomain.ReceiptBlockedForRefundDecision(&receipt) {
		return false, nil
	}
	updates := map[string]any{
		"status":        string(gptdomain.StatusRefundPending),
		"version":       task.Version + 1,
		"frozen_reason": "",
		"reason":        "",
		"updated_at":    now,
	}
	result := s.db.Model(&gptdomain.Task{}).
		Where("id = ? AND version = ? AND status = ? AND frozen_reason = ? AND attempt_no = ? AND deleted_at IS NULL",
			task.ID, task.Version, string(gptdomain.StatusManualReview), task.FrozenReason, task.AttemptNo).
		Updates(updates)
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		return false, nil
	}
	event := gptdomain.Event{
		TaskID:     task.ID,
		AttemptNo:  task.AttemptNo,
		Event:      string(gptdomain.StatusRefundPending),
		FromStatus: gptdomain.StatusManualReview,
		ToStatus:   gptdomain.StatusRefundPending,
		Operator:   strings.TrimSpace(operator),
		DedupKey: strPtr("claim:" + strconv.FormatUint(uint64(receiptID), 10) +
			"/v:" + strconv.FormatUint(task.Version, 10) +
			"/a:" + strconv.Itoa(task.AttemptNo)),
		At: now,
	}
	if err := s.db.Create(&event).Error; err != nil {
		return false, err
	}
	return true, nil
}

// RestoreManualReviewAfterUnpaid 已外发任务被证实未打款后退回人工复核：按审计恢复的失败
// 类别重新冻结并推进版本，旧裁决随之失效。CAS 绑定 refund_pending + 当前版本 / 代次，
// 条件不命中返回 (false, nil)；未恢复出失败类别时由调用方传入阻断用冻结原因。
func (s *Store) RestoreManualReviewAfterUnpaid(task *gptdomain.Task, frozenReason, operator string, now time.Time) (bool, error) {
	if task == nil || task.ID == 0 || strings.TrimSpace(frozenReason) == "" {
		return false, nil
	}
	operator = strings.TrimSpace(operator)
	if operator == "" {
		operator = "worker"
	}
	restored := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var current gptdomain.Task
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("deleted_at IS NULL").First(&current, task.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if current.Status != gptdomain.StatusRefundPending {
			return nil
		}
		if current.Version != task.Version || current.AttemptNo != task.AttemptNo {
			return nil
		}
		result := tx.Model(&gptdomain.Task{}).
			Where("id = ? AND version = ? AND attempt_no = ? AND status = ? AND deleted_at IS NULL",
				task.ID, task.Version, task.AttemptNo, string(gptdomain.StatusRefundPending)).
			Updates(map[string]any{
				"status":         string(gptdomain.StatusManualReview),
				"frozen_reason":  frozenReason,
				"reason":         frozenReason,
				"version":        current.Version + 1,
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
			TaskID:      current.ID,
			AttemptNo:   current.AttemptNo,
			Event:       string(gptdomain.StatusManualReview),
			FromStatus:  current.Status,
			ToStatus:    gptdomain.StatusManualReview,
			Operator:    operator,
			EvidenceRef: "unpaid_restored:" + frozenReason,
			At:          now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		restored = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return restored, nil
}

// operatorForFreeze 冻结事件经办人标签：按冻结来源区分，便于审计回溯。
func operatorForFreeze(reason string) string {
	switch reason {
	case gptcontract.FreezeReasonReceiptConflict, gptcontract.FreezeReasonRecheckInconclusive:
		return gptdomain.FreezeOperatorPayment
	default:
		return gptdomain.FreezeOperatorReversal
	}
}

// refundFact 是一条追加式退款事实；Action 取值 claim / resolve_unpaid / confirm /
// partial_reversal / reversed，够回答"谁在什么时候凭哪份依据做了哪一步"。
type refundFact struct {
	Action            string    `json:"action"`
	RequestNo         string    `json:"request_no,omitempty"`
	OperatorID        uint      `json:"operator_id,omitempty"`
	VerifiedBy        uint      `json:"verified_by,omitempty"`
	EvidenceRef       string    `json:"evidence_ref,omitempty"`
	TerminationRef    string    `json:"termination_ref,omitempty"`
	ChannelTerminated bool      `json:"channel_terminated,omitempty"`
	ChannelRefundNo   string    `json:"channel_refund_no,omitempty"`
	Amount            string    `json:"amount,omitempty"`
	At                time.Time `json:"at"`
}

// appendRefundFact 把一条事实追加到收款行历史（JSON 数组）。历史解析失败时从空数组重来
// 并保留一条 history_reset 说明，绝不让脏历史阻断资金操作（缺陷 N15）。
func appendRefundFact(history string, fact refundFact) string {
	facts := make([]refundFact, 0, 4)
	trimmed := strings.TrimSpace(history)
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &facts); err != nil {
			facts = []refundFact{{Action: "history_reset", At: fact.At,
				EvidenceRef: truncateRef(trimmed)}}
		}
	}
	facts = append(facts, fact)
	encoded, err := json.Marshal(facts)
	if err != nil {
		return history
	}
	return string(encoded)
}

// strPtr 返回字符串指针；DedupKey 列在领域模型上为可空指针。
func strPtr(v string) *string { return &v }

// derefStr 安全解包可空字符串指针。
func derefStr(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// truncateRef 给脏历史留一个可追溯的痕迹，避免整段丢弃后完全无从追查。
func truncateRef(raw string) string {
	const limit = 120
	if len(raw) <= limit {
		return raw
	}
	return raw[:limit]
}

// receiptRefundRequestNo 安全取出在途请求号，供历史事实留痕。
func receiptRefundRequestNo(receipt *gptdomain.Receipt) string {
	if receipt == nil || receipt.RefundRequestNo == nil {
		return ""
	}
	return *receipt.RefundRequestNo
}

// receiptRefundOperatorID 安全取出认领人，供历史事实区分"认领人"与"核验人"。
func receiptRefundOperatorID(receipt *gptdomain.Receipt) uint {
	if receipt == nil || receipt.RefundOperatorID == nil {
		return 0
	}
	return *receipt.RefundOperatorID
}

// loadRefundHistory 读库里最新的历史，而不是用调用方手上可能过期的快照：一次认领、
// 一次解冻、一次落账各自追加，任何一步都不能把前一步的事实覆盖掉（缺陷 N15）。
func (s *Store) loadRefundHistory(receiptID uint) string {
	if s == nil || receiptID == 0 {
		return ""
	}
	var history string
	if err := s.db.Model(&gptdomain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL", receiptID).
		Pluck("refund_history", &history).Error; err != nil {
		return ""
	}
	return history
}

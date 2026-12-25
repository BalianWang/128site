package gormstore

import (
	"errors"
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
	result := s.db.Model(&gptdomain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL AND refund_request_no IS NULL AND disposition IN ?",
			receipt.ID, refundClaimableDispositions).
		Updates(map[string]any{
			"refund_request_no":         requestNo,
			"refund_operator_id":        operatorID,
			"refund_claimed_at":         claimedAt,
			"refund_evidence_ref":       "",
			"refund_verified_at":        nil,
			"refund_channel_terminated": false,
			"refund_termination_ref":    "",
			"updated_at":                now,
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
	if proof.ChannelRefundNo != nil {
		updates["channel_refund_no"] = strings.TrimSpace(*proof.ChannelRefundNo)
	}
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
			"audit_reason":              auditReasonFor("unpaid_refund_resolved:" + receipt.Disposition),
			"updated_at":                now,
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

// operatorForFreeze 冻结事件经办人标签：按冻结来源区分，便于审计回溯。
func operatorForFreeze(reason string) string {
	if reason == gptcontract.FreezeReasonReceiptConflict {
		return "payment"
	}
	return "reversal"
}

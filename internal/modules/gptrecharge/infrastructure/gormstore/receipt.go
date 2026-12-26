package gormstore

import (
	"errors"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	domain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/shared/money"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// normalizePage 收敛后台分页参数：页码 ≥1，页大小默认 20、上限 100。
func normalizePage(page, pageSize int) (int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return page, pageSize
}

// CreateReceipt 在调用方事务内落库实收/异常款记录。
func (s *Store) CreateReceipt(receipt *domain.Receipt) error {
	if receipt == nil {
		return errors.New("recharge receipt is nil")
	}
	if err := s.db.Create(receipt).Error; err != nil {
		if isUniqueViolation(err) {
			return errors.New("recharge receipt trade no unique conflict")
		}
		return err
	}
	return nil
}

// PromotePendingReceipt 把同号的待核证据行原子转正为已归属实收（缺陷 N09）。
// 只有处置仍为 pending_evidence 的行才能被转正：并发下另一条路径若已把它处置成
// 异常款/已归属，本次影响行数为 0，调用方按冲突回滚，绝不覆盖既有账务结论。
// 已被打上"证据冲突"标记（domain.ReceiptAuditReasonEvidenceConflict）的待核行同样不成立：
// 冲突结论只能由人工核对改写，不能被任何一侧的重放覆盖（缺陷 1A）。
// 金额与币种属于原待核事实，转正不改写；渠道交易号即唯一索引键，同样不动。
func (s *Store) PromotePendingReceipt(pendingID uint, receipt *domain.Receipt) (bool, error) {
	if pendingID == 0 || receipt == nil || receipt.PaymentID == nil || receipt.OrderID == nil ||
		receipt.FulfillmentOrderID == nil {
		return false, nil
	}
	result := s.db.Model(&domain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL AND disposition = ? AND audit_reason NOT LIKE ?",
			pendingID, domain.ReceiptDispositionPendingEvidence, "%"+domain.ReceiptAuditReasonEvidenceConflict+"%").
		Updates(map[string]any{
			"disposition":          receipt.Disposition,
			"payment_id":           *receipt.PaymentID,
			"order_id":             *receipt.OrderID,
			"fulfillment_order_id": *receipt.FulfillmentOrderID,
			"gateway_order_no":     receipt.GatewayOrderNo,
			"evidence_source":      receipt.EvidenceSource,
			"proof_kind":           receipt.ProofKind,
			"audit_reason":         receipt.AuditReason,
			"updated_at":           receipt.UpdatedAt,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// PromotePendingReceiptToException 把同号的待核证据行原子转成异常实收行（缺陷 N09 / R01）。
// 只改处置与归属：金额、币种、渠道交易号属于原待核事实，已在调用方逐项核对一致，不再改写；
// 履约归属显式置空——异常款不得参与履约，也不能占用按履约单唯一的位置。
// 带"证据冲突"标记的待核行同样不参与转异常：先由人工核实判定归属（缺陷 1A）。
func (s *Store) PromotePendingReceiptToException(pendingID uint, receipt *domain.Receipt) (bool, error) {
	if pendingID == 0 || receipt == nil || receipt.PaymentID == nil || receipt.OrderID == nil {
		return false, nil
	}
	result := s.db.Model(&domain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL AND disposition = ? AND audit_reason NOT LIKE ?",
			pendingID, domain.ReceiptDispositionPendingEvidence, "%"+domain.ReceiptAuditReasonEvidenceConflict+"%").
		Updates(map[string]any{
			"disposition":          receipt.Disposition,
			"payment_id":           *receipt.PaymentID,
			"order_id":             *receipt.OrderID,
			"fulfillment_order_id": nil,
			"gateway_order_no":     receipt.GatewayOrderNo,
			"evidence_source":      receipt.EvidenceSource,
			"proof_kind":           receipt.ProofKind,
			"audit_reason":         receipt.AuditReason,
			"updated_at":           receipt.UpdatedAt,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// MarkPendingReceiptConflict 在待核证据行上落持久冲突标记（缺陷 1A）。
// 冲突是持久裁决状态：原行的金额、币种、归属、渠道交易号都是当初的待核事实，一律不改写，
// 只把"这条流水上出现过矛盾证据"写进 audit_reason（因果链：原待核原因 -> evidence_conflict）
// 并留痕差异金额与脱敏来源；处置仍是 pending_evidence，转正 / 转异常的条件更新从此不再成立，
// 于是此后任何一侧的重放都在读取时撞上硬闸，而不是重新按单侧证据裁决一遍。
func (s *Store) MarkPendingReceiptConflict(pendingID uint, conflict *domain.Receipt) (bool, error) {
	if pendingID == 0 || conflict == nil {
		return false, nil
	}
	result := s.db.Model(&domain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL AND disposition = ? AND audit_reason NOT LIKE ?",
			pendingID, domain.ReceiptDispositionPendingEvidence, "%"+domain.ReceiptAuditReasonEvidenceConflict+"%").
		Updates(map[string]any{
			"audit_reason":          conflict.AuditReason,
			"conflict_amount":       conflict.ConflictAmount,
			"conflict_evidence_ref": strings.TrimSpace(conflict.ConflictEvidenceRef),
			"updated_at":            conflict.UpdatedAt,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// RecordReceiptAmountConflict 在既有收款行上留痕"同一交易号出现另一种金额"的观测
// （缺陷 N10）：只写差异金额与脱敏来源，不改写金额、币种与处置。行不存在返回错误，
// 由调用方回滚整个记账事务。
func (s *Store) RecordReceiptAmountConflict(receiptID uint, amount money.Amount, evidenceRef string, now time.Time) error {
	if receiptID == 0 {
		return errors.New("recharge receipt id is empty")
	}
	result := s.db.Model(&domain.Receipt{}).
		Where("id = ? AND deleted_at IS NULL", receiptID).
		Updates(map[string]any{
			"conflict_amount":       amount,
			"conflict_evidence_ref": strings.TrimSpace(evidenceRef),
			"updated_at":            now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("recharge receipt conflict target missing")
	}
	return nil
}

// ListReceiptsFiltered 按过滤条件分页列出实收行，供财务复核；返回当前页收款行与总数。
func (s *Store) ListReceiptsFiltered(filter gptcontract.ReceiptListFilter) ([]*domain.Receipt, int64, error) {
	q := s.db.Model(&domain.Receipt{}).Where("deleted_at IS NULL")
	if disposition := strings.TrimSpace(filter.Disposition); disposition != "" {
		q = q.Where("disposition = ?", disposition)
	}
	if tradeNo := strings.TrimSpace(filter.TradeNo); tradeNo != "" {
		q = q.Where("channel_trade_no = ?", tradeNo)
	}
	if filter.CreatedFrom != nil {
		q = q.Where("created_at >= ?", *filter.CreatedFrom)
	}
	if filter.CreatedTo != nil {
		q = q.Where("created_at <= ?", *filter.CreatedTo)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, pageSize := normalizePage(filter.Page, filter.PageSize)
	var receipts []*domain.Receipt
	err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&receipts).Error
	if err != nil {
		return nil, 0, err
	}
	return receipts, total, nil
}

// InsertPendingReceipt 让唯一索引裁决首次并发写入，避免唯一冲突使 PostgreSQL 事务中止。
func (s *Store) InsertPendingReceipt(receipt *domain.Receipt) (bool, error) {
	if receipt == nil || receipt.Disposition != domain.ReceiptDispositionPendingEvidence {
		return false, errors.New("invalid pending receipt")
	}
	result := s.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "provider"}, {Name: "merchant_account"}, {Name: "channel_trade_no"}},
		DoNothing: true,
	}).Create(receipt)
	return result.RowsAffected == 1, result.Error
}

// GetReceiptByTrade 只锁待核行。已归属和异常款的退款路径先锁收款行再锁父单，
// 支付回调已持有父单锁，重复通知不得按相反顺序再锁这些行。
func (s *Store) GetReceiptByTrade(provider, merchantAccount, channelTradeNo string) (*domain.Receipt, error) {
	var receipt domain.Receipt
	err := s.db.Where("provider = ? AND merchant_account = ? AND channel_trade_no = ? AND deleted_at IS NULL",
		provider, merchantAccount, channelTradeNo).First(&receipt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if receipt.Disposition == domain.ReceiptDispositionPendingEvidence {
		// 以锁定后的最新状态为准。等待时若已被处置，终止本次事务，不能当作没有流水。
		var locked domain.Receipt
		err := s.db.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND disposition = ? AND deleted_at IS NULL", receipt.ID, domain.ReceiptDispositionPendingEvidence).
			First(&locked).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, gptcontract.ErrSettleConflict
		}
		if err != nil {
			return nil, err
		}
		return &locked, nil
	}
	return &receipt, nil
}

// GetAttributedReceipt 按履约父单查询已归属实收；不存在返回 (nil, nil)。
func (s *Store) GetAttributedReceipt(fulfillmentOrderID uint) (*domain.Receipt, error) {
	if fulfillmentOrderID == 0 {
		return nil, nil
	}
	var receipt domain.Receipt
	err := s.db.Where("fulfillment_order_id = ? AND disposition = ? AND deleted_at IS NULL",
		fulfillmentOrderID, domain.ReceiptDispositionAttributed).
		First(&receipt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &receipt, nil
}

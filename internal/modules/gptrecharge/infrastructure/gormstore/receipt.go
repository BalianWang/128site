package gormstore

import (
	"errors"
	"strings"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	domain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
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

// GetReceiptByTrade 按收款渠道、商户号与渠道交易号查询实收记录；不存在返回 (nil, nil)。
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
	return &receipt, nil
}

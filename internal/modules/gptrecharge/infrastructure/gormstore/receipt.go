package gormstore

import (
	"errors"

	"github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"gorm.io/gorm"
)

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

// ListReceipts 按主键升序分页列出实收行，供财务复核；afterID 为游标。
func (s *Store) ListReceipts(afterID uint, limit int) ([]*domain.Receipt, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var receipts []*domain.Receipt
	err := s.db.Where("deleted_at IS NULL AND id > ?", afterID).
		Order("id ASC").Limit(limit).Find(&receipts).Error
	if err != nil {
		return nil, err
	}
	return receipts, nil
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

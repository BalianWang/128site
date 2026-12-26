package application

import (
	"errors"
	"strings"
	"time"

	cardsecretrecharge "github.com/dujiao-next/internal/modules/cardsecret/application/recharge"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
)

// ListCardSecretInput 卡密列表输入
type ListCardSecretInput struct {
	ProductID uint
	SKUID     uint
	BatchID   uint
	Status    string
	Secret    string
	BatchNo   string
	Page      int
	PageSize  int
}

// ListCardSecrets 获取卡密列表
func (s *Service) ListCardSecrets(input ListCardSecretInput) ([]cardsecretdomain.Secret, int64, error) {
	if input.SKUID > 0 && input.ProductID == 0 {
		return nil, 0, ErrInvalid
	}
	if input.ProductID > 0 && input.SKUID > 0 {
		if _, err := s.resolveCardSecretSKU(input.ProductID, input.SKUID); err != nil {
			return nil, 0, err
		}
	}

	items, total, err := s.secretRepo.List(cardsecretcontract.ListFilter{
		ProductID: input.ProductID,
		SKUID:     input.SKUID,
		BatchID:   input.BatchID,
		Status:    strings.TrimSpace(input.Status),
		Secret:    strings.TrimSpace(input.Secret),
		BatchNo:   strings.TrimSpace(input.BatchNo),
		Page:      input.Page,
		PageSize:  input.PageSize,
	})
	if err != nil {
		return nil, 0, ErrFetchFailed
	}
	return items, total, nil
}

func (s *Service) buildRepositoryFilter(input ListCardSecretInput) cardsecretcontract.ListFilter {
	return cardsecretcontract.ListFilter{
		ProductID: input.ProductID,
		SKUID:     input.SKUID,
		BatchID:   input.BatchID,
		Status:    strings.TrimSpace(input.Status),
		Secret:    strings.TrimSpace(input.Secret),
		BatchNo:   strings.TrimSpace(input.BatchNo),
		Page:      input.Page,
		PageSize:  input.PageSize,
	}
}

func (s *Service) hasListFilter(input ListCardSecretInput) bool {
	filter := s.buildRepositoryFilter(input)
	return filter.ProductID > 0 ||
		filter.SKUID > 0 ||
		filter.BatchID > 0 ||
		filter.Status != "" ||
		filter.Secret != "" ||
		filter.BatchNo != ""
}

// BatchUpdateCardSecretStatus 批量更新卡密状态
func (s *Service) BatchUpdateCardSecretStatus(ids []uint, batchID uint, filter ListCardSecretInput, status string) (int64, error) {
	normalizedStatus := strings.TrimSpace(status)
	switch normalizedStatus {
	case cardsecretdomain.StatusAvailable, cardsecretdomain.StatusReserved, cardsecretdomain.StatusUsed:
	default:
		return 0, ErrInvalid
	}
	normalizedIDs, err := s.resolveBatchTargetCardSecretIDs(ids, batchID, filter)
	if err != nil {
		return 0, err
	}
	rows, err := s.secretRepo.BatchUpdateStatus(normalizedIDs, normalizedStatus, time.Now())
	if err != nil {
		if errors.Is(err, cardsecretcontract.ErrProtectedRechargeSecret) {
			return 0, err
		}
		return 0, ErrUpdateFailed
	}
	return rows, nil
}

// BatchDeleteCardSecrets 批量删除卡密
func (s *Service) BatchDeleteCardSecrets(ids []uint, batchID uint, filter ListCardSecretInput) (int64, error) {
	normalizedIDs, err := s.resolveBatchTargetCardSecretIDs(ids, batchID, filter)
	if err != nil {
		return 0, err
	}
	rows, err := s.secretRepo.BatchDeleteByIDs(normalizedIDs)
	if err != nil {
		if errors.Is(err, cardsecretcontract.ErrProtectedRechargeSecret) {
			return 0, err
		}
		return 0, ErrDeleteFailed
	}
	return rows, nil
}

// UpdateCardSecret 更新卡密。
// 口径：内部卡对普通后台不可见——先经普通 GetByID 读取，内部卡返回 nil，
// 服务层返回 ErrNotFound；仓储 Update 的用途守卫作为纵深防御兜底，
// handler 对 ErrProtectedRechargeSecret 按 400 处理。
func (s *Service) UpdateCardSecret(id uint, secret, status string) (*cardsecretdomain.Secret, error) {
	if id == 0 {
		return nil, ErrInvalid
	}
	item, err := s.secretRepo.GetByID(id)
	if err != nil {
		return nil, ErrFetchFailed
	}
	if item == nil {
		return nil, ErrNotFound
	}
	trimmedSecret := strings.TrimSpace(secret)
	if trimmedSecret != "" {
		// 普通编辑与导入同一口径：保留前缀（PLUS-/PRO5-/PRO20-/PRO50-）一律拒绝，避免把
		// 内部卡前缀写进普通库存后进入普通导出/发货链（缺陷 26）。拒绝时旧值原样保留，
		// 不做任何部分写入。
		if _, ok := cardsecretrecharge.ReservedPrefix(trimmedSecret); ok {
			return nil, ErrRechargeReservedPrefix
		}
		item.Secret = trimmedSecret
	}
	trimmedStatus := strings.TrimSpace(status)
	if trimmedStatus != "" {
		switch trimmedStatus {
		case cardsecretdomain.StatusAvailable, cardsecretdomain.StatusReserved, cardsecretdomain.StatusUsed:
			item.Status = trimmedStatus
		default:
			return nil, ErrInvalid
		}
	}
	item.UpdatedAt = time.Now()
	if err := s.secretRepo.Update(item); err != nil {
		if errors.Is(err, cardsecretcontract.ErrProtectedRechargeSecret) {
			return nil, err
		}
		return nil, ErrUpdateFailed
	}
	return item, nil
}

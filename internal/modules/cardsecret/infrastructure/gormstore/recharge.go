package gormstore

import (
	"errors"
	"time"

	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrRechargeHoldNotFound 核销/释放未匹配到本单预留的内部卡。以契约层单点为唯一
// 定义，应用层只导入契约即可用 errors.Is 判定，不必依赖本实现包。
var ErrRechargeHoldNotFound = cardsecretcontract.ErrRechargeHoldNotFound

// RechargeStore 是充值专用卡密操作端口的 GORM 实现，独立于普通 Store。
type RechargeStore struct {
	db *gorm.DB
}

var _ cardsecretcontract.RechargeRepository = (*RechargeStore)(nil)

// NewRechargeStore 基于给定数据库句柄创建充值仓储；句柄可以是全局连接或事务句柄。
func NewRechargeStore(db *gorm.DB) *RechargeStore {
	return &RechargeStore{db: db}
}

// BindTx 将充值端口绑定到调用方已打开的事务，不向应用层暴露具体类型。
func (r *RechargeStore) BindTx(tx *gorm.DB) cardsecretcontract.RechargeRepository {
	if tx == nil {
		return r
	}
	return &RechargeStore{db: tx}
}

// ReserveRecharge 按同 SKU 可用内部卡 FIFO（id asc）取首张预留给子单。
// 先锁队首，再以旧状态条件更新判定并发胜者；SQLite 由条件更新受影响行数裁决，
// PostgreSQL 由行锁 + 条件更新裁决。隔离卡一律不参与分配。
func (r *RechargeStore) ReserveRecharge(skuID, childID uint, now time.Time) (uint, error) {
	if skuID == 0 || childID == 0 {
		return 0, nil
	}
	now = now.UTC()

	var card cardsecretdomain.Secret
	err := r.db.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("sku_id = ? AND purpose = ? AND status = ? AND quarantined_at IS NULL AND deleted_at IS NULL",
			skuID, cardsecretdomain.PurposeRecharge, cardsecretdomain.StatusAvailable).
		Order("id asc").First(&card).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	result := r.db.Model(&cardsecretdomain.Secret{}).
		Where("id = ? AND sku_id = ? AND purpose = ? AND status = ? AND quarantined_at IS NULL AND deleted_at IS NULL",
			card.ID, skuID, cardsecretdomain.PurposeRecharge, cardsecretdomain.StatusAvailable).
		Updates(map[string]interface{}{
			"status":      cardsecretdomain.StatusReserved,
			"order_id":    childID,
			"reserved_at": now,
			"updated_at":  now,
		})
	if result.Error != nil {
		return 0, result.Error
	}
	if result.RowsAffected != 1 {
		// 队首已被并发事务抢先占用，不跳过队首另取。
		return 0, nil
	}
	return card.ID, nil
}

// FinishRecharge 核销或安全释放本单预留卡。只匹配用途、SKU、卡 ID、reserved
// 状态与持有子单，恰好更新一行；隔离标志不影响既有占用关系。
func (r *RechargeStore) FinishRecharge(cardID, skuID, childID uint, consume bool, now time.Time) error {
	if cardID == 0 || skuID == 0 || childID == 0 {
		return ErrRechargeHoldNotFound
	}
	now = now.UTC()

	updates := map[string]interface{}{"updated_at": now}
	if consume {
		updates["status"] = cardsecretdomain.StatusUsed
		updates["order_id"] = childID
		updates["used_at"] = now
		updates["reserved_at"] = nil
	} else {
		updates["status"] = cardsecretdomain.StatusAvailable
		updates["order_id"] = nil
		updates["reserved_at"] = nil
	}

	result := r.db.Model(&cardsecretdomain.Secret{}).
		Where("id = ? AND sku_id = ? AND purpose = ? AND status = ? AND order_id = ? AND deleted_at IS NULL",
			cardID, skuID, cardsecretdomain.PurposeRecharge, cardsecretdomain.StatusReserved, childID).
		Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrRechargeHoldNotFound
	}
	return nil
}

// ListReservedByChildOrderID 列出持有该子单的**完整**预留关系（含隔离卡，id asc）。
// 关单与退款必须看到隔离卡：否则隔离后关单会因零张卡回滚、"隔离 + 正常"时两张被
// 误判成唯一一张，退款还会把"有占卡但被隔离"当成无占卡（缺陷 N14）。
func (r *RechargeStore) ListReservedByChildOrderID(childID uint) ([]cardsecretdomain.Secret, error) {
	if childID == 0 {
		return nil, nil
	}
	var items []cardsecretdomain.Secret
	err := r.db.Where("order_id = ? AND purpose = ? AND status = ? AND deleted_at IS NULL",
		childID, cardsecretdomain.PurposeRecharge, cardsecretdomain.StatusReserved).
		Order("id asc").Find(&items).Error
	return items, err
}

// QuarantineReserved 把本子单预留卡标记为风险隔离：只写 quarantined_at，不改变
// reserved 状态与持有子单；隔离卡仍归本子单，不可被分配或回池。
func (r *RechargeStore) QuarantineReserved(cardID, childID uint, now time.Time) error {
	if cardID == 0 || childID == 0 {
		return ErrRechargeHoldNotFound
	}
	now = now.UTC()
	result := r.db.Model(&cardsecretdomain.Secret{}).
		Where("id = ? AND order_id = ? AND purpose = ? AND status = ? AND deleted_at IS NULL",
			cardID, childID, cardsecretdomain.PurposeRecharge, cardsecretdomain.StatusReserved).
		Updates(map[string]interface{}{"quarantined_at": now, "updated_at": now})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrRechargeHoldNotFound
	}
	return nil
}

// ListReleasableReservedByChildOrderID 只列出可外发的预留卡（排除隔离卡，id asc）。
// 隔离卡不可分配、不可转普通可售，发卡与交付读卡必须用这个视角（缺陷 08 / N14）。
func (r *RechargeStore) ListReleasableReservedByChildOrderID(childID uint) ([]cardsecretdomain.Secret, error) {
	if childID == 0 {
		return nil, nil
	}
	var items []cardsecretdomain.Secret
	err := r.db.Where("order_id = ? AND purpose = ? AND status = ? AND quarantined_at IS NULL AND deleted_at IS NULL",
		childID, cardsecretdomain.PurposeRecharge, cardsecretdomain.StatusReserved).
		Order("id asc").Find(&items).Error
	return items, err
}

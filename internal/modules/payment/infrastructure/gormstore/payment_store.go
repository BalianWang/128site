package gormstore

import (
	"errors"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/dujiao-next/internal/persistence/gormutil"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Store 是支付记录的 GORM 实现。
type Store struct {
	db                    *gorm.DB
	guestCredentialSecret string
}

// New 创建支付 Store。
func New(db *gorm.DB, guestCredentialSecret string) *Store {
	secret := strings.TrimSpace(guestCredentialSecret)
	if secret == "" {
		panic("payment store: guest credential secret is required")
	}
	return &Store{db: db, guestCredentialSecret: secret}
}

// Create 创建支付记录
func (r *Store) Create(payment *paymentdomain.Payment) error {
	return r.db.Create(payment).Error
}

// Update 更新支付记录
func (r *Store) Update(payment *paymentdomain.Payment) error {
	return r.db.Save(payment).Error
}

// GetByID 根据 ID 获取支付记录
func (r *Store) GetByID(id uint) (*paymentdomain.Payment, error) {
	var payment paymentdomain.Payment
	if err := r.db.Where("deleted_at IS NULL").First(&payment, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &payment, nil
}

// GetByIDs 根据 ID 列表获取支付记录
func (r *Store) GetByIDs(ids []uint) ([]paymentdomain.Payment, error) {
	if len(ids) == 0 {
		return []paymentdomain.Payment{}, nil
	}
	var payments []paymentdomain.Payment
	if err := r.db.Where("id IN ? AND deleted_at IS NULL", ids).Find(&payments).Error; err != nil {
		return nil, err
	}
	return payments, nil
}

// GetByGatewayOrderNo 根据网关订单号获取支付记录
func (r *Store) GetByGatewayOrderNo(gatewayOrderNo string) (*paymentdomain.Payment, error) {
	gatewayOrderNo = strings.TrimSpace(gatewayOrderNo)
	if gatewayOrderNo == "" {
		return nil, nil
	}
	var payment paymentdomain.Payment
	result := r.db.Where("gateway_order_no = ? AND deleted_at IS NULL", gatewayOrderNo).Order("id desc").Limit(1).Find(&payment)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	return &payment, nil
}

// FindRechargeAttempt 按完整网关单号反查充值支付尝试：最多读取两行，
// 仅当存在唯一且未删除的有效记录时返回；零条返回 (nil, nil)，多条返回歧义错误。
// 禁止回退到商城订单号或按最新记录认领。
func (r *Store) FindRechargeAttempt(gatewayNo string) (*paymentdomain.Payment, error) {
	gatewayNo = strings.TrimSpace(gatewayNo)
	if gatewayNo == "" {
		return nil, nil
	}
	var rows []paymentdomain.Payment
	err := r.db.Where("gateway_order_no = ? AND deleted_at IS NULL", gatewayNo).
		Order("id ASC").
		Limit(2).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if len(rows) > 1 {
		return nil, paymentcontract.ErrRechargeAttemptAmbiguous
	}
	return &rows[0], nil
}

// 充值收款行处置状态，与 gptrecharge 领域的 ReceiptDisposition 枚举逐字一致。
// 跨模块不能引用对方领域包，因此只在这里落一次字面量，供孤儿判定使用。
// 除 pending_evidence（仍待核）外，其余处置都代表这笔实收已有裁决结论，不再需要查单。
// refund_cancelled 目前没有写入路径（退款终止时解冻保留原处置），列在这里是前向兼容：
// 一旦该处置被落库，已确证未退的实收同样不应再进孤儿队列。
const (
	receiptDispositionAttributed      = "attributed"
	receiptDispositionException       = "exception"
	receiptDispositionRefunded        = "refunded"
	receiptDispositionReversed        = "reversed"
	receiptDispositionRefundCancelled = "refund_cancelled"
	receiptDispositionPartialReversed = "partial_reversed"
)

// ListOrphanRechargePayments 按主键游标分页列出"支付已成功但仍需核实归属"的充值支付。
// 订单 biz_type 限定 gpt_recharge；孤儿判定与归属都在数据库内完成，不回退按最新记录挑选。
//
// 判据是"这笔支付没有任何已裁决收款行"，而不是"没有 attributed 行"：迟到 / 重复 /
// 金额异常等已登记异常款落的是 exception 行，它按 payment_id 记账、不占
// fulfillment_order_id 的唯一槽位；只排 attributed 会让同一笔支付每分钟被重新拉出来
// 查一次网关（缺陷 39）。已退（refunded）、冲正（reversed）、部分冲正（partial_reversed）
// 与退款终止（refund_cancelled）都把 attributed/exception 行的处置改写过去，同样必须排除，
// 否则正常全退的支付会重新落进孤儿队列。pending_evidence 不参与排除——那正是仍待核实的
// 证据行。新增处置枚举必须登记到 disposed 列表：漏登记只会多查一次，不会漏账。
//
// 关联口径是"这笔支付自己"（payment_id）或"同一条渠道流水"（provider_ref），不再按
// 父单上任意一条实收行判定：同一父单第二次支付成功（B）在 A 已归属后仍无自己的收款行，
// 若按 fulfillment_order_id 关联就会被 A 的归属掩盖、永远进不了补查（缺陷 N11）。
// fulfillment_order_id 只在历史行（payment_id 为空）上兜底，避免早期数据反复查单。
func (r *Store) ListOrphanRechargePayments(afterID uint, limit int) ([]paymentdomain.Payment, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows []paymentdomain.Payment
	disposed := []string{
		receiptDispositionAttributed,
		receiptDispositionException,
		receiptDispositionRefunded,
		receiptDispositionReversed,
		receiptDispositionRefundCancelled,
		receiptDispositionPartialReversed,
	}
	err := r.db.Model(&paymentdomain.Payment{}).
		Joins("JOIN orders o ON o.id = payments.order_id").
		Where("payments.deleted_at IS NULL AND o.deleted_at IS NULL").
		Where("o.biz_type = ?", constants.FulfillmentTypeGPTRecharge).
		Where("payments.status = ?", constants.PaymentStatusSuccess).
		Where("NOT EXISTS (SELECT 1 FROM gpt_recharge_receipts r WHERE r.deleted_at IS NULL "+
			"AND r.disposition IN ? "+
			"AND (r.payment_id = payments.id "+
			"OR (payments.provider_ref <> '' AND r.channel_trade_no = payments.provider_ref) "+
			"OR (r.payment_id IS NULL AND r.fulfillment_order_id = payments.order_id)))", disposed).
		Where("payments.id > ?", afterID).
		Order("payments.id ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// GetLatestByProviderRef 根据第三方流水号获取最新支付记录
func (r *Store) GetLatestByProviderRef(providerRef string) (*paymentdomain.Payment, error) {
	providerRef = strings.TrimSpace(providerRef)
	if providerRef == "" {
		return nil, nil
	}
	var payment paymentdomain.Payment
	result := r.db.Where("provider_ref = ? AND deleted_at IS NULL", providerRef).Order("id desc").Limit(1).Find(&payment)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	return &payment, nil
}

// ListByOrderID 获取订单支付记录
func (r *Store) ListByOrderID(orderID uint) ([]paymentdomain.Payment, error) {
	var payments []paymentdomain.Payment
	if err := r.db.Where("order_id = ? AND deleted_at IS NULL", orderID).Order("id desc").Find(&payments).Error; err != nil {
		return nil, err
	}
	return payments, nil
}

// GetLatestPendingByOrder 获取订单最新待支付记录
func (r *Store) GetLatestPendingByOrder(orderID uint, now time.Time) (*paymentdomain.Payment, error) {
	var payment paymentdomain.Payment
	result := r.db.
		Select("payments.*, payment_channels.name AS channel_name").
		Joins("LEFT JOIN payment_channels ON payment_channels.id = payments.channel_id AND payment_channels.deleted_at IS NULL").
		Where("payments.deleted_at IS NULL AND payments.order_id = ? AND payments.status IN ? AND payments.superseded_at IS NULL AND payments.fee_policy IN ? AND (payments.expired_at IS NULL OR payments.expired_at > ?) AND ((payments.pay_url IS NOT NULL AND payments.pay_url <> '') OR (payments.qr_code IS NOT NULL AND payments.qr_code <> ''))",
			orderID,
			[]string{constants.PaymentStatusInitiated, constants.PaymentStatusPending},
			[]string{constants.PaymentFeePolicyNone, constants.PaymentFeePolicyMerchantAbsorbed, constants.PaymentFeePolicyCustomerSurcharge},
			now,
		).Order("payments.id desc").Limit(1).Find(&payment)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	return &payment, nil
}

// GetLatestPendingByOrderChannel 获取订单+渠道最新待支付记录
func (r *Store) GetLatestPendingByOrderChannel(orderID uint, channelID uint, now time.Time) (*paymentdomain.Payment, error) {
	var payment paymentdomain.Payment
	result := r.db.Where("deleted_at IS NULL AND order_id = ? AND channel_id = ? AND status IN ? AND superseded_at IS NULL AND (expired_at IS NULL OR expired_at > ?) AND ((pay_url IS NOT NULL AND pay_url <> '') OR (qr_code IS NOT NULL AND qr_code <> ''))",
		orderID,
		channelID,
		[]string{constants.PaymentStatusInitiated, constants.PaymentStatusPending},
		now,
	).Order("id desc").Limit(1).Find(&payment)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	return &payment, nil
}

// SupersedePendingByOrderID 将同一订单的旧支付链接替换为指定的新支付记录。
func (r *Store) SupersedePendingByOrderID(orderID, replacementPaymentID uint, supersededAt time.Time) (int64, error) {
	if orderID == 0 || replacementPaymentID == 0 {
		return 0, nil
	}
	result := r.db.Model(&paymentdomain.Payment{}).
		Where("deleted_at IS NULL AND order_id = ? AND id <> ? AND status IN ?", orderID, replacementPaymentID, []string{constants.PaymentStatusInitiated, constants.PaymentStatusPending}).
		Updates(map[string]interface{}{
			"status":                   constants.PaymentStatusExpired,
			"expired_at":               supersededAt,
			"superseded_at":            supersededAt,
			"superseded_by_payment_id": replacementPaymentID,
			"updated_at":               supersededAt,
		})
	return result.RowsAffected, result.Error
}

// ExpirePendingByOrderIDs 将指定订单的未完成支付记录标记为过期。
func (r *Store) ExpirePendingByOrderIDs(orderIDs []uint, expiredAt time.Time) (int64, error) {
	if len(orderIDs) == 0 {
		return 0, nil
	}
	result := r.db.Model(&paymentdomain.Payment{}).
		Where("deleted_at IS NULL AND order_id IN ? AND status IN ?", orderIDs, []string{constants.PaymentStatusInitiated, constants.PaymentStatusPending}).
		Updates(map[string]interface{}{
			"status":     constants.PaymentStatusExpired,
			"expired_at": expiredAt,
			"updated_at": expiredAt,
		})
	return result.RowsAffected, result.Error
}

// ListAdmin 管理端支付列表
func (r *Store) ListAdmin(filter paymentcontract.ListFilter) ([]paymentdomain.Payment, int64, error) {
	query := r.db.Model(&paymentdomain.Payment{}).Where("payments.deleted_at IS NULL")

	if filter.UserID != 0 {
		query = query.
			Joins("LEFT JOIN orders ON orders.id = payments.order_id AND orders.deleted_at IS NULL").
			Joins("LEFT JOIN wallet_recharge_orders ON wallet_recharge_orders.payment_id = payments.id").
			Where("(orders.user_id = ? OR wallet_recharge_orders.user_id = ?)", filter.UserID, filter.UserID)
	}
	if filter.OrderID != 0 {
		query = query.Where("payments.order_id = ?", filter.OrderID)
	}
	if filter.ChannelID != 0 {
		query = query.Where("payments.channel_id = ?", filter.ChannelID)
	}
	if filter.ProviderType != "" {
		query = query.Where("payments.provider_type = ?", filter.ProviderType)
	}
	if filter.ChannelType != "" {
		query = query.Where("payments.channel_type = ?", filter.ChannelType)
	}
	if filter.Status != "" {
		query = query.Where("payments.status = ?", filter.Status)
	}
	if filter.CreatedFrom != nil {
		query = query.Where("payments.created_at >= ?", *filter.CreatedFrom)
	}
	if filter.CreatedTo != nil {
		query = query.Where("payments.created_at <= ?", *filter.CreatedTo)
	}

	if filter.Lightweight {
		query = query.Select(
			"payments.id",
			"payments.order_id",
			"payments.channel_id",
			"payments.provider_type",
			"payments.channel_type",
			"payments.interaction_mode",
			"payments.amount",
			"payments.fee_rate",
			"payments.fee_amount",
			"payments.fee_policy",
			"payments.exception_code",
			"payments.currency",
			"payments.status",
			"payments.provider_ref",
			"payments.created_at",
			"payments.updated_at",
			"payments.paid_at",
			"payments.expired_at",
			"payments.superseded_at",
			"payments.superseded_by_payment_id",
			"payments.callback_at",
		)
	}

	var total int64
	if !filter.SkipCount {
		if err := query.Count(&total).Error; err != nil {
			return nil, 0, err
		}
	}

	query = gormutil.ApplyPagination(query, filter.Page, filter.PageSize)

	var payments []paymentdomain.Payment
	if err := query.Order("payments.id desc").Find(&payments).Error; err != nil {
		return nil, 0, err
	}
	if filter.Lightweight {
		if err := r.fillPaymentDisplayChannelTypes(payments); err != nil {
			return nil, 0, err
		}
	}
	return payments, total, nil
}

// fillPaymentDisplayChannelTypes 为 lightweight 支付列表补充展示用渠道类型。
func (r *Store) fillPaymentDisplayChannelTypes(payments []paymentdomain.Payment) error {
	if len(payments) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(payments))
	indexByID := make(map[uint]int, len(payments))
	for idx := range payments {
		ids = append(ids, payments[idx].ID)
		indexByID[payments[idx].ID] = idx
	}
	type displayRow struct {
		ID                 uint
		DisplayChannelType string
	}
	var rows []displayRow
	displayChannelTypeExpr := gormutil.JSONTextExpr(r.db, "provider_payload", "display_channel_type")
	if err := r.db.Model(&paymentdomain.Payment{}).
		Select("id", displayChannelTypeExpr+" AS display_channel_type").
		Where("id IN ? AND deleted_at IS NULL", ids).
		Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		idx, ok := indexByID[row.ID]
		if !ok {
			continue
		}
		payments[idx].DisplayChannelType = strings.TrimSpace(row.DisplayChannelType)
	}
	return nil
}

// GetByIDForUpdate 事务中加行锁读取支付单,不存在返回 (nil, nil)。
func (r *Store) GetByIDForUpdate(id uint) (*paymentdomain.Payment, error) {
	if id == 0 {
		return nil, nil
	}
	var payment paymentdomain.Payment
	if err := r.db.Clauses(clause.Locking{Strength: "UPDATE"}).Where("deleted_at IS NULL").First(&payment, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &payment, nil
}

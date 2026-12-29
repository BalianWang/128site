package gormstore

import (
	"time"

	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"

	"github.com/dujiao-next/internal/constants"
	dashboard "github.com/dujiao-next/internal/modules/dashboard/contract"

	"gorm.io/gorm"
)

// Store is the GORM adapter for dashboard persistence ports.
type Store struct {
	db *gorm.DB
}

func New(db *gorm.DB) *Store {
	return &Store{db: db}
}

func paidOrderStatuses() []string {
	return []string{
		constants.OrderStatusPaid,
		constants.OrderStatusFulfilling,
		constants.OrderStatusPartiallyDelivered,
		constants.OrderStatusPartiallyRefunded,
		constants.OrderStatusDelivered,
		constants.OrderStatusCompleted,
	}
}

// onlinePaymentBase 构造外部支付（非钱包余额）的时间范围基础查询。
// includeTestOrders=false 时按支付关联订单的 SKU 快照排除内部测试单。
func onlinePaymentBase(db *gorm.DB, startAt, endAt time.Time, includeTestOrders bool) *gorm.DB {
	timeWhere, timeArgs := timeRangeQuery(db, "payments.created_at", startAt, endAt)
	args := append(timeArgs, constants.PaymentProviderWallet)
	query := db.Model(&paymentdomain.Payment{}).
		Where("payments.deleted_at IS NULL").
		Where(timeWhere+" AND payments.provider_type <> ?", args...)
	if !includeTestOrders {
		excludeSQL, excludeArgs := excludeInternalTestOrders(db, "payments.order_id")
		query = query.Where(excludeSQL, excludeArgs...)
	}
	return query
}

var _ dashboard.Repository = (*Store)(nil)

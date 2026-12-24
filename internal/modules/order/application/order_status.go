package application

import (
	"time"

	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	"github.com/dujiao-next/internal/constants"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
)

// SyncParentStatus 汇总父订单状态并写入
func SyncParentStatus(orderStore ordercontract.Store, parentID uint, now time.Time) (string, error) {
	if parentID == 0 {
		return "", nil
	}
	parent, err := orderStore.GetByID(parentID)
	if err != nil {
		return "", err
	}
	if parent == nil || parent.ParentID != nil {
		return "", nil
	}
	if parent.Status == constants.OrderStatusCanceled {
		return parent.Status, nil
	}
	newStatus := CalcParentStatus(parent.Children, parent.Status)
	if newStatus == "" || newStatus == parent.Status {
		return parent.Status, nil
	}
	updates := map[string]interface{}{
		"updated_at": now,
	}
	if err := orderStore.UpdateStatus(parent.ID, newStatus, updates); err != nil {
		return "", err
	}
	return newStatus, nil
}

// CalcParentStatus 委托领域层纯汇总逻辑，应用层与其它模块共用同一实现。
func CalcParentStatus(children []orderdomain.Order, currentStatus string) string {
	return orderdomain.CalcParentStatus(children, currentStatus)
}

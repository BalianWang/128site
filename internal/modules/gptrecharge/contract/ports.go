package contract

import (
	"time"

	"github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// Store 是充值领域在持久化端口上的窄接口。绑定同一事务的实现由
// gormstore 提供，应用层不感知具体 ORM 连接。
type Store interface {
	// Claim 按版本条件把任务从 from 迁移到 to，并在同一事务内追加事件。
	// 版本或当前状态不匹配、迁移不被状态机允许时返回 (false, nil)。
	Claim(id uint, version uint64, from, to domain.Status, now time.Time) (bool, error)
}

// RechargeTx 由已绑定事务的工作单元实现，用于在既有订单/支付事务内
// 获取充值领域端口；缺能力时调用方中止充值事务。
type RechargeTx interface {
	Recharge() Store
}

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

	// CreateTask 在调用方事务内落库待付款任务。
	CreateTask(task *domain.Task) error
	// GetTaskByRequestKey 按站点 + 购买请求键查询任务；不存在返回 (nil, nil)。
	GetTaskByRequestKey(tenantID, requestKey string) (*domain.Task, error)
	// GetTaskByPendingSlot 按站点 + 未付占位摘要查询在途任务；不存在返回 (nil, nil)。
	GetTaskByPendingSlot(tenantID, slot string) (*domain.Task, error)
	// GetTaskByChildOrderID 按子订单 ID 查询任务；不存在返回 (nil, nil)。
	GetTaskByChildOrderID(childID uint) (*domain.Task, error)
	// GetTaskByParentOrderID 按父订单 ID 查询任务；不存在返回 (nil, nil)。
	GetTaskByParentOrderID(parentOrderID uint) (*domain.Task, error)
	// ListTasksByContactIndex 按站点 + 联系方式检索索引查询任务；找回码匹配在应用层完成。
	ListTasksByContactIndex(tenantID, contactIndex string) ([]*domain.Task, error)
	// IssueRecoveryDigest 条件写入找回码摘要与有效期；条件含访问版本、可转移状态与冻结判定，
	// 版本 / 状态 / 冻结不匹配时影响行数为 0。调用方须先校验当前访问持有权。
	IssueRecoveryDigest(id uint, expectedVersion uint64, digest string, expiresAt time.Time, now time.Time) error
	// TransferOnRecovery 在事务内复核状态、冻结、有效期与访问版本后消费旧找回码、
	// 绑定目标浏览器摘要并递增访问版本；条件不匹配时返回 (false, nil)。
	TransferOnRecovery(id uint, expectedVersion uint64, targetDigest string, now time.Time) (bool, error)
	// ClearPendingSlot 清空任务未付占位摘要，付款或关单后调用。
	ClearPendingSlot(id uint, now time.Time) error

	// CreateReceipt 在调用方事务内落库实收/异常款记录。
	CreateReceipt(receipt *domain.Receipt) error
	// GetReceiptByTrade 按收款渠道、商户号与渠道交易号查询实收记录；不存在返回 (nil, nil)。
	GetReceiptByTrade(provider, merchantAccount, channelTradeNo string) (*domain.Receipt, error)

	// IssueChallenge 在事务内签发一次性挑战；条件含版本、状态、冻结与在途状态，
	// 覆盖旧挑战摘要与到期时间；不匹配时影响行数为 0。
	IssueChallenge(id uint, expectedVersion uint64, challengeDigest string, expiresAt time.Time, now time.Time) error
	// BindGrantPreview 事务内绑定已预览授权引用密文、目标摘要、目标账号 ID 与授权期限；
	// 条件含版本、状态、冻结与在途挑战；不匹配时影响行数为 0。
	BindGrantPreview(id uint, expectedVersion uint64, grantCiphertext, targetDigest, targetAccountID string, grantExpiresAt, now time.Time) error
	// ConsumeChallengeAndQueue 在同一事务内复核并消费挑战、把任务从 awaiting_auth
	// 领取到 queued 并追加事件；任一步失败整体回滚，挑战不被擦除。命中一行返回 true。
	ConsumeChallengeAndQueue(id uint, expectedVersion uint64, challengeDigest, targetDigest string, now time.Time) (bool, error)
	// GetAttributedReceipt 按履约父单查询已归属实收；不存在返回 (nil, nil)。
	GetAttributedReceipt(fulfillmentOrderID uint) (*domain.Receipt, error)
}

// RechargeTx 由已绑定事务的工作单元实现，用于在既有订单/支付事务内
// 获取充值领域端口；缺能力时调用方中止充值事务。
type RechargeTx interface {
	Recharge() Store
}

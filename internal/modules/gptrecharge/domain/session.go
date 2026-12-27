package domain

import "time"

// SessionState 是充值会话的状态。字符串原值与设计 §6.1 状态表逐字对应。
type SessionState string

const (
	// SessionAttached 已绑定订单待付款。
	SessionAttached SessionState = "attached"
	// SessionConsumed 已提交上游。
	SessionConsumed SessionState = "consumed"
	// SessionExpired TTL 到期失效。
	SessionExpired SessionState = "expired"
	// SessionErased 凭据已擦除（终态）。
	SessionErased SessionState = "erased"
)

// SessionTTL 会话自提交时刻起的有效时长；补交/换号即新行，旧行不续期。
const SessionTTL = 30 * time.Minute

// 擦除原因，取值集合与设计 §7.4 固定一致，拼写供后续任务按标识符引用。
const (
	// EraseReasonConsumed 已提交上游且得到明确结局。
	EraseReasonConsumed = "consumed"
	// EraseReasonExpired 未付款到期。
	EraseReasonExpired = "expired"
	// EraseReasonBuyerDestroyed 买家主动销毁。
	EraseReasonBuyerDestroyed = "buyer_destroyed"
	// EraseReasonOrderCancelled 订单超时取消。
	EraseReasonOrderCancelled = "order_cancelled"
	// EraseReasonRefunded 订单退款。
	EraseReasonRefunded = "refunded"
	// EraseReasonSuperseded 换号补交新会话，旧行被取代。
	EraseReasonSuperseded = "superseded"
	// EraseReasonManualReview 转人工复核。
	EraseReasonManualReview = "manual_review"
)

// Session 是 gpt_recharge_sessions 表的充值会话聚合。
// 字段与设计 §6.1 一一对应；PayloadCiphertext 是唯一密文列，
// 会话原文（accessToken / sessionToken）不落库、不设独立明文列。
type Session struct {
	ID                uint   `gorm:"primarykey"`
	TenantID          string `gorm:"type:varchar(64);not null;index:idx_gpt_sessions_tenant_state,priority:1"`
	RefDigest         string `gorm:"type:varchar(128);not null;uniqueIndex"`
	BrowserDigest     string `gorm:"type:varchar(128);not null;index"`
	PayloadCiphertext string `gorm:"type:text;not null"`
	EmailIndex        string `gorm:"type:varchar(128);not null;index"`
	// EmailMasked / AccountMasked 是不可逆展示值：在提交受理成功那一刻由已解密内存值就地算好，
	// 供后台队列识别；不含完整邮箱 / 账号，不可由密文回推。擦除密文时保留这两列。
	EmailMasked   string       `gorm:"type:varchar(128);not null;default:''"`
	AccountMasked string       `gorm:"type:varchar(128);not null;default:''"`
	State         SessionState `gorm:"type:varchar(16);not null;index:idx_gpt_sessions_tenant_state,priority:2"`
	OrderID       *uint        `gorm:"uniqueIndex"`
	ExpiresAt     time.Time    `gorm:"not null;index"`
	ConsumedAt    *time.Time
	ErasedAt      *time.Time
	EraseReason   string `gorm:"type:varchar(32);not null;default:''"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// TableName 返回会话表名。
func (Session) TableName() string {
	return "gpt_recharge_sessions"
}

// CanEraseSession 判断给定状态是否允许执行凭据擦除。
// 仅 attached/consumed/expired 可擦除；erased 与任何未知值返回 false，
// 保证幂等擦除与状态机正确性。
func CanEraseSession(state SessionState) bool {
	switch state {
	case SessionAttached, SessionConsumed, SessionExpired:
		return true
	default:
		return false
	}
}

package contract

import (
	"context"
	"errors"
	"time"
)

// 会话解析与本地预校验错误哨兵。错误串只含受控类别与字段名，绝不拼接会话原文、
// accessToken 或 sessionToken 原文。
var (
	// ErrSessionMalformed 会话 JSON 不是合法对象，或访问令牌结构无法解析。
	ErrSessionMalformed = errors.New("recharge session malformed")
	// ErrSessionMissingField 会话缺少必需字段；外层错误按 %w 包裹并带字段名。
	ErrSessionMissingField = errors.New("recharge session missing field")
	// ErrSessionAccessTokenExpired 访问令牌的 exp 已过本地当前时间（本端不验签，仅判过期）。
	ErrSessionAccessTokenExpired = errors.New("recharge session access token expired")
	// ErrSessionEmailInvalid 会话邮箱格式非法。
	ErrSessionEmailInvalid = errors.New("recharge session email invalid")
	// ErrSessionTokenMissing 会话令牌（sessionToken / session / cookie）为空。
	ErrSessionTokenMissing = errors.New("recharge session token missing")
	// ErrSessionNotFound 会话不存在，或浏览器凭证与提交者不一致。
	ErrSessionNotFound = errors.New("recharge session not found")
	// ErrSessionNotAttachable 当前会话状态不允许执行本次状态推进（已消费 / 已擦除 / 已到期）。
	ErrSessionNotAttachable = errors.New("recharge session not attachable")
	// ErrSessionOrderConflict 会话已绑定其它订单，1:1 绑定冲突。
	ErrSessionOrderConflict = errors.New("recharge session order conflict")
)

// SessionCredentialSource 是履约提交边界读取与擦除充值凭据的窄端口。
// LoadForSubmit 按绑定订单 ID 解出会话凭据；EraseAfterSubmit 在得到结局后擦除凭据本体。
// 明文凭据只在提交上游的调用栈内存在，不进日志、错误串与持久化存储。
type SessionCredentialSource interface {
	LoadForSubmit(ctx context.Context, orderID uint) (Credential, uint, error)
	EraseAfterSubmit(ctx context.Context, sessionID uint, reason string) error
}

// Credential 是跨包唯一的充值凭据值类型：任何包只认这一个定义，不得另建同名或同义类型。
// 只收录会话四个字段，其余上游字段一律丢弃；明文凭据只在提交上游的调用栈内存在，
// 不进日志、错误串、URL 与持久化存储。
type Credential struct {
	Email        string
	AccountID    string
	AccessToken  string
	SessionToken string
}

// SessionFact 后台列表批量回读的会话脱敏事实：只有状态、掩码邮箱、掩码账号与擦除时点，
// 不携带完整邮箱、账号或任何凭据原文。
type SessionFact struct {
	OrderID       uint
	State         string
	EmailMasked   string
	AccountMasked string
	ErasedAt      *time.Time
}

// SessionReveal 后台二次确认审计后回读的单笔会话事实：仅邮箱为受控明文 PII，账号回掩码；
// 令牌 / 密文原文一律不进响应。Revealable=false 表示密文已擦除或无绑定会话。
type SessionReveal struct {
	State       string
	Email       string
	AccountID   string
	ErasedAt    *time.Time
	Fingerprint string
	Revealable  bool
}

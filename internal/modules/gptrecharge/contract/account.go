package contract

import (
	"context"
	"errors"
	"time"
)

// 账号订阅核验的受控状态枚举。check_status 只描述"这次核验是否拿到了可读响应"，
// subscription_status 描述"账号当前处于什么订阅态"；二者不可混用。
const (
	// AccountCheckOK 核验成功：上游三端点均返回可解析响应。
	AccountCheckOK = "ok"
	// AccountCheckUnavailable 核验不可用：超时 / 4xx / 5xx / 传输错误 / 响应无法解析，
	// 一律 fail-closed，绝不当成 free 放行。
	AccountCheckUnavailable = "unavailable"

	// SubscriptionNone 无生效订阅（free 或空套餐），可充值。
	SubscriptionNone = "none"
	// SubscriptionActive 套餐在有效期内，不可充值（已取消自动续订仍算在有效期内）。
	SubscriptionActive = "active"
	// SubscriptionExpired 套餐已过期，可充值。
	SubscriptionExpired = "expired"
	// SubscriptionUnknown 套餐状态无法确认（非 free 但缺到期时间 / 不可解析），不可充值。
	SubscriptionUnknown = "unknown"
)

// 账号核验哨兵错误。错误串只含受控类别语义，绝不拼接 accessToken、邮箱、账号或上游自由文本。
var (
	// ErrAccountCheckUnavailable 核验不可用：网络 / 超时 / 上游状态码 / 响应解析失败。
	// 下单路径必须 fail-closed 拒绝。
	ErrAccountCheckUnavailable = errors.New("recharge account check unavailable")
	// ErrAccountActiveSubscription 账号已有未到期订阅，禁止充值。
	ErrAccountActiveSubscription = errors.New("recharge account has active subscription")
	// ErrAccountStatusUnknown 套餐状态无法确认，保守拒绝。
	ErrAccountStatusUnknown = errors.New("recharge account status unknown")
)

// AccountProfile 是探测上游后得到的账号事实。明文凭据不进入本结构；
// 本结构可在应用层流转，但对外只通过 AccountSnapshot 受控视图。
type AccountProfile struct {
	Email string
	Name  string
	// AccountID 是上游当前账号标识，仅用于串联 accounts/check 与 subscriptions 两端点。
	AccountID string
	// PlanType 已做大小写 / 空白归一化（空串视为 free）。
	PlanType string
	// ActiveUntil 到期时刻；零值表示上游未给到期时间。
	ActiveUntil time.Time
	// Canceled 已取消自动续订；仅展示 / 日志用，不改变判定（取消但未到期仍算 active）。
	Canceled bool
	// Source 固定 "chatgpt"。
	Source string
	// CheckedAt 是本次探测时刻；缓存命中时沿用首次探测时刻，不随重读刷新。
	CheckedAt time.Time
}

// AccountSnapshot 是对前端的受控账号视图：不含 token、不含上游自由文本，
// 字段名与提交会话响应契约逐字对应（规格 §2）。
type AccountSnapshot struct {
	Email              string     `json:"email"`
	Name               string     `json:"name"`
	PlanType           string     `json:"plan_type"`
	PlanLabel          string     `json:"plan_label"`
	ActiveUntil        *time.Time `json:"active_until,omitempty"`
	SubscriptionStatus string     `json:"subscription_status"`
	CheckStatus        string     `json:"check_status"`
	CheckedAt          time.Time  `json:"checked_at"`
}

// AccountProbe 是上游账号信息探测端口（基础设施侧实现）。
// 失败返回包裹 ErrAccountCheckUnavailable 的错误；错误串只允许受控类别 token。
type AccountProbe interface {
	Probe(ctx context.Context, accessToken string) (AccountProfile, error)
}

// AccountChecker 是账号核验用例端口：缓存编排 + 判定。
// Snapshot 失败不报错，CheckStatus=unavailable；EnsureRechargeable fail-closed。
type AccountChecker interface {
	Snapshot(ctx context.Context, tenantID, sessionRef, accessToken string) AccountSnapshot
	EnsureRechargeable(ctx context.Context, tenantID, sessionRef, accessToken string) error
}

// SessionAccountChecker 给订单侧用：按 session_ref 解凭据后再判定，
// accessToken 不出 gpt 模块；订单侧只看到三个核验哨兵。
type SessionAccountChecker interface {
	EnsureSessionRechargeable(ctx context.Context, tenantID, browserDigest, sessionRef string) error
}

// SessionAccountSnapshotter 给会话提交入口用：按 session_ref 解凭据后产出受控账号快照。
// 与 SessionAccountChecker 同一适配器实现，分别服务提交回执与下单闸门两条路径。
type SessionAccountSnapshotter interface {
	SnapshotBySession(ctx context.Context, tenantID, browserDigest, sessionRef string) AccountSnapshot
}

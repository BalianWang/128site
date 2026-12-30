package contract

import (
	"context"
	"errors"
	"time"
)

// 账号订阅核验的受控状态枚举。check_status 只描述"这次核验是否拿到了可读响应"，
// subscription_status 描述"账号当前处于什么订阅态"；二者不可混用。
const (
	// AccountCheckOK 核验成功：拿到了足以判定的账号事实（accounts/check 可解析，
	// 且 subscriptions 段给出 absent / records 之一；订阅段"没有记录"不算失败）。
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

// SubscriptionLookup 是 subscriptions 端点这次给出的**结论类别**，与 PlanType 一起决定
// SubscriptionStatus（判定表见 SPEC §0）。
//
// 为什么要把它单独建模：upstream 对"没有订阅记录的账号"（典型就是 free）返回 404，
// 对"订阅接口本身出问题"返回 5xx/超时/看不懂的形状。二者此前被混成同一个探测失败，
// 结果 free 账号永远被判成"核验不可用"而拒售。分成三类后，"没有记录"可以据实判成
// 可充值，"读不到"仍然 fail-closed，两者互不掩盖。
type SubscriptionLookup string

const (
	// SubscriptionLookupUnset 订阅段没有给出结论（探测未走到该段 / 未接线的实现）。
	// 判定层对零值沿用历史口径，仅作兼容，生产探测客户端永远显式赋值。
	SubscriptionLookupUnset SubscriptionLookup = ""
	// SubscriptionLookupAbsent 上游明确表示"没有订阅记录"：HTTP 404，或 2xx 的空容器
	// （`[]` / `{}` / `null` / `{"subscriptions":[]}`）。free 账号的正常形态。
	SubscriptionLookupAbsent SubscriptionLookup = "absent"
	// SubscriptionLookupRecords 上游给出至少一条订阅条目（到期时间可能仍缺失）。
	SubscriptionLookupRecords SubscriptionLookup = "records"
)

// AccountProfile 是探测上游后得到的账号事实。明文凭据不进入本结构；
// 本结构可在应用层流转，但对外只通过 AccountSnapshot 受控视图。
type AccountProfile struct {
	Email string
	Name  string
	// AccountID 是上游当前账号标识，仅用于串联 accounts/check 与 subscriptions 两端点。
	AccountID string
	// PlanType 已做大小写 / 空白归一化（空串视为 free）。判定的事实源是 accounts/check。
	PlanType string
	// SubscriptionLookup 是 subscriptions 段的结论类别（见上方常量与 SPEC §0 判定表）。
	SubscriptionLookup SubscriptionLookup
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
	VerifyRechargeable(ctx context.Context, tenantID, sessionRef, accessToken string) (AccountProfile, error)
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

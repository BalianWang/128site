package contract

import (
	"context"
	"errors"
	"time"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// Channel 标识充值下单的商户路由通道。
type Channel string

const (
	// ChannelReal 真实易支付/真实商户通道（PLUS/PRO5/PRO20/PRO50）。
	ChannelReal Channel = "real"
	// ChannelMock 内部测试 SKU MOCK001 对应的模拟商户通道。
	ChannelMock Channel = "mock"
	// ChannelUnknown 未知套餐/未配置通道；调用方必须 fail-closed 拒绝。
	ChannelUnknown Channel = "unknown"
)

// 测试通道受控拒绝原因（只允许这些固定令牌进入日志/告警 detail，
// 不得携带账号邮箱、会话凭据、卡密、API Key 或上游自由文本）。
const (
	ReasonNotReady            = "not_ready"
	ReasonAccountNotAllowed   = "account_not_allowed"
	ReasonDailyLimitExceeded  = "daily_limit_exceeded"
	ReasonCountUnavailable    = "daily_count_unavailable"
	ReasonVerifyFailed        = "account_verify_failed"
	ReasonVerifierUnavailable = "verifier_unavailable"
)

// 测试通道拒绝/依赖异常的哨兵错误。应用层与订单用例通过 errors.Is 识别；
// 错误文案只含固定事件与 reason 令牌，不含身份或上游原文。
var (
	// ErrTestChannelUnavailable 通道未就绪（开关/配置/模拟客户端/核验依赖缺失）。
	ErrTestChannelUnavailable = errors.New("gpt test channel unavailable")
	// ErrTestAccountNotAllowed 账号不在测试白名单（含空账号 ID）。
	ErrTestAccountNotAllowed = errors.New("gpt test account not allowed")
	// ErrTestDailyLimitExceeded 命中 MOCK001 的 UTC+8 自然日全局新建单量上限
	// （含限额为 0 的 fail-closed 情形；上限按 SKU 全局计数，不按账号拆分）。
	ErrTestDailyLimitExceeded = errors.New("gpt test sku daily order limit exceeded")
	// ErrTestOrderCountUnavailable 配额计数失败或计数端口未装配；无法确认未超限即拒绝。
	ErrTestOrderCountUnavailable = errors.New("gpt test order count unavailable")
	// ErrTestAccountVerifyFailed 账号订阅核验失败（网络/上游/拒绝均不可放行）。
	ErrTestAccountVerifyFailed = errors.New("gpt test account verification failed")
)

// AccountIdentity 是会话核验通过后得到的最小账号身份。
// Email 仅用于受控的业务判断与下游请求，绝不进入结构化日志、事件或告警 detail。
type AccountIdentity struct {
	AccountID string
	Email     string
}

// AccountVerifier 在浏览器会话与订阅账号之间做只读核验；实现位于账号核验模块，
// 应用层不感知 HTTP、Cookie 或上游报文。
type AccountVerifier interface {
	// VerifySessionRechargeable 按租户、浏览器摘要与会话引用核验当前账号是否可充值；
	// 核验失败（含上游不可用、无有效订阅、会话失效）必须返回 error，调用方 fail-closed。
	VerifySessionRechargeable(ctx context.Context, tenantID, browserDigest, sessionRef string) (AccountIdentity, error)
}

// DailyOrderCounter 统计 MOCK001 自 since（UTC 日界）以来的新建订单数。
// 计数为 SKU 级全局口径：不按账号、租户或订单归属过滤（因此方法签名没有
// accountID/tenantID）；计数端口由订单存储实现，调用方在事务外做配额预检。
type DailyOrderCounter interface {
	CountOrdersBySKUSince(skuCode string, since time.Time) (int64, error)
}

// RechargeTaskLookup 按租户 + 幂等请求键查找充值任务（订单创建前的幂等预检）。
// 不存在时返回 (nil, nil)；查询错误必须由调用方 fail-closed。
type RechargeTaskLookup interface {
	GetTaskByRequestKey(tenantID, requestKey string) (*gptdomain.Task, error)
}

// RechargeTestChannel 是内部测试 SKU（MOCK001）下单门禁的窄契约。
// 所有配额/网络 I/O 都在事务外；事务内只允许调用纯内存的 AuthorizeCreate/
// AuthorizeMockCreate，避免在订单事务里做计数或账号网络请求。
type RechargeTestChannel interface {
	// Ready 测试通道配置与模拟客户端是否就绪；未就绪时所有创建/核验委托都被拒绝。
	Ready() bool

	// IsTestSKU 判断原始 SKU 编码是否为内部测试 SKU（归一化口径同 NormalizeSKUCode）。
	IsTestSKU(raw string) bool

	// CatalogFor 决定目录查询如何处理测试 SKU：
	// 空/非法 plan 永远返回 (false, false)；仅当查询 mock001 且通道 Ready 时
	// 返回 (false, true)（只展示测试 SKU）。includeTest 预留给“真实+测试混合目录”，
	// 当前默认目录始终排除测试 SKU，因此恒为 false。
	CatalogFor(planQuery string) (includeTest, onlyTest bool)

	// VerifyAccount 仅在 Ready 时委托 AccountVerifier；未就绪或核验失败返回错误。
	VerifyAccount(ctx context.Context, tenantID, browserDigest, sessionRef string) (AccountIdentity, error)

	// AllowCreate 事务外的完整创建预检：Ready + 账号白名单 + MOCK001 的
	// UTC+8 自然日全局单量配额（白名单只控制账号能否发起，不参与配额拆分）。
	// 配额计数失败、限额为 0 或已达上限均拒绝。
	AllowCreate(identity AccountIdentity) error

	// AuthorizeCreate 事务内新单路径的纯内存授权：只检查 Ready 与白名单，
	// 不查配额、不做网络 I/O。
	AuthorizeCreate(identity AccountIdentity) error

	// RouteForPlan 按归属 plan 编码返回商户路由：真实四档为 real，mock001 为 mock，
	// 未知为空串对应 unknown。该映射不依赖通道开关（拒绝由授权方法负责）。
	RouteForPlan(planCode string) Channel

	// AuthorizeMockCreate 模拟商户 Router 每次创建前的账号授权：
	// 仅 Ready + 白名单，不做全局日配额检查（配额在事务外 AllowCreate 已完成）。
	AuthorizeMockCreate(accountID string) error
}

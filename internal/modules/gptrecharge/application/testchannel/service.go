// Package testchannel 实现内部测试 SKU（MOCK001）的下单门禁策略：
// 就绪判定、账号白名单、UTC+8 自然日 MOCK001 全局单量配额、目录/路由真值表与
// 事务内外分级授权。本服务不发起任何网络调用，也不直接访问数据库：账号核验、
// 订单计数与告警都通过构造期注入的窄接口完成；任何依赖缺失或计数不确定都按
// fail-closed 拒绝。对外错误只携带固定哨兵文案与受控 reason，绝不拼接上游原文。
package testchannel

import (
	"context"
	"strings"
	"time"

	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/logger"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// 告警 kind：与结构化日志事件分开的受控告警令牌；detail 只放 reason。
const (
	AlertKindCountUnavailable  = "test_channel_count_unavailable"
	AlertKindVerifyFailed      = "test_channel_verify_failed"
	AlertKindVerifyUnavailable = "test_channel_verify_unavailable"
)

// cstZone 是配额自然日使用的 UTC+8 时区（中国业务时区，不依赖进程本地时区）。
var cstZone = time.FixedZone("Asia/Shanghai", 8*60*60)

// Options 构造测试通道策略所需的全部依赖。Config 为充值配置值对象；
// MockClientReady 由模拟商户客户端装配结果给出（客户端缺失/初始化失败时为 false）。
type Options struct {
	Config          config.GptRechargeConfig
	MockClientReady bool
	Verifier        gptcontract.AccountVerifier
	Counter         gptcontract.DailyOrderCounter
	Alerts          gptcontract.AlertSink
	Now             func() time.Time
}

// Service 是 RechargeTestChannel 的唯一生产实现；零值不可用，请用 New/NewDisabled 构造。
type Service struct {
	cfg       config.GptRechargeConfig
	mockReady bool
	verifier  gptcontract.AccountVerifier
	counter   gptcontract.DailyOrderCounter
	alerts    gptcontract.AlertSink
	now       func() time.Time
}

// 编译期确认实现了契约接口。
var _ gptcontract.RechargeTestChannel = (*Service)(nil)

// New 构造测试通道服务；Now 缺省为 time.Now，便于测试注入固定时钟。
func New(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{
		cfg:       opts.Config,
		mockReady: opts.MockClientReady,
		verifier:  opts.Verifier,
		counter:   opts.Counter,
		alerts:    opts.Alerts,
		now:       opts.Now,
	}
}

// NewDisabled 返回一个配置为空、模拟客户端未就绪的服务；
// 所有创建/核验/授权方法都拒绝，但纯元数据方法（IsTestSKU/RouteForPlan/CatalogFor）
// 仍可安全调用，供存量测试单的查询/回调/退款等不依赖开关的路径使用。
func NewDisabled() *Service {
	return New(Options{})
}

// Ready 委托配置层的 fail-closed 就绪判定。
func (s *Service) Ready() bool {
	return s.cfg.TestChannelConfigReady(s.mockReady)
}

// IsTestSKU 识别内部测试 SKU；与通道是否就绪无关（元数据判断）。
func (s *Service) IsTestSKU(raw string) bool {
	return gptcontract.IsInternalTestSKU(raw)
}

// CatalogFor 见接口注释。当前唯一的非空目录分支是：显式查询 mock001 且通道就绪，
// 此时只返回测试 SKU；其余查询（含真实套餐、非法/空 plan、通道未就绪）一律
// (false, false)，默认公开目录因此永远不会包含 MOCK001。
func (s *Service) CatalogFor(planQuery string) (includeTest, onlyTest bool) {
	plan := strings.ToLower(strings.TrimSpace(planQuery))
	if plan == gptcontract.TestPlanCode && s.Ready() {
		return false, true
	}
	return false, false
}

// RouteForPlan 见接口注释；纯映射，不做就绪判定。
func (s *Service) RouteForPlan(planCode string) gptcontract.Channel {
	skuCode, ok := gptcontract.SKUCodeForPlan(planCode)
	if !ok {
		return gptcontract.ChannelUnknown
	}
	if skuCode == gptcontract.TestSKUCode {
		return gptcontract.ChannelMock
	}
	return gptcontract.ChannelReal
}

// VerifyAccount 仅在就绪时委托核验端口；核验异常不记录上游错误原文
// （可能含账号/令牌/自由文本），只记录固定 reason 并向上包装错误。
func (s *Service) VerifyAccount(ctx context.Context, tenantID, browserDigest, sessionRef string) (gptcontract.AccountIdentity, error) {
	if !s.Ready() {
		return gptcontract.AccountIdentity{}, s.deny(gptcontract.ReasonNotReady, gptcontract.ErrTestChannelUnavailable)
	}
	if s.verifier == nil {
		return gptcontract.AccountIdentity{}, s.failDependency(
			gptcontract.ReasonVerifierUnavailable, AlertKindVerifyUnavailable,
			gptcontract.ErrTestChannelUnavailable)
	}

	identity, err := s.verifier.VerifySessionRechargeable(ctx, tenantID, browserDigest, sessionRef)
	if err != nil {
		// 有意不保留 err：上游错误文本可能含会话/账号派生自由文本，
		// 错误链只暴露固定哨兵与 reason（见 testChannelError）。
		return gptcontract.AccountIdentity{}, s.failDependency(
			gptcontract.ReasonVerifyFailed, AlertKindVerifyFailed,
			gptcontract.ErrTestAccountVerifyFailed)
	}
	return identity, nil
}

// AllowCreate 是事务外的完整预检：就绪 → 白名单 → UTC+8 当日 MOCK001 全局单量计数。
// 日限额是该 SKU 当日全部新单的全局上限（不按账号拆分；白名单只决定账号能否发起）。
// 配额计数错误、计数器缺失或限额 <=0 均按 fail-closed 拒绝。
func (s *Service) AllowCreate(identity gptcontract.AccountIdentity) error {
	if !s.Ready() {
		return s.deny(gptcontract.ReasonNotReady, gptcontract.ErrTestChannelUnavailable)
	}
	if !s.allowed(identity.AccountID) {
		return s.deny(gptcontract.ReasonAccountNotAllowed, gptcontract.ErrTestAccountNotAllowed)
	}
	if s.counter == nil {
		return s.failDependency(
			gptcontract.ReasonCountUnavailable, AlertKindCountUnavailable,
			gptcontract.ErrTestOrderCountUnavailable)
	}

	since := s.dayStart()
	count, err := s.counter.CountOrdersBySKUSince(gptcontract.TestSKUCode, since)
	if err != nil {
		// 不把计数存储的原始错误文本放进对外 error（可能含 SQL/参数等敏感信息）。
		return s.failDependency(
			gptcontract.ReasonCountUnavailable, AlertKindCountUnavailable,
			gptcontract.ErrTestOrderCountUnavailable)
	}

	limit := s.cfg.TestSKUDailyOrderLimit
	if limit <= 0 {
		// 0 与负数统一按 0 处理：任何已存在计数（含 0）都满足 count >= 0 而拒绝。
		limit = 0
	}
	if count >= int64(limit) {
		return s.deny(gptcontract.ReasonDailyLimitExceeded, gptcontract.ErrTestDailyLimitExceeded)
	}
	return nil
}

// AuthorizeCreate 是事务内新单路径的纯内存授权；不查配额、不调用网络。
func (s *Service) AuthorizeCreate(identity gptcontract.AccountIdentity) error {
	return s.authorizeAccount(identity.AccountID)
}

// AuthorizeMockCreate 供模拟商户 Router 在每次 Mock Create 前调用；
// 与 AuthorizeCreate 相同，只做 Ready+白名单，不做全局日配额检查
// （配额在事务外 AllowCreate 已按 SKU 全局计数完成）。
func (s *Service) AuthorizeMockCreate(accountID string) error {
	return s.authorizeAccount(accountID)
}

func (s *Service) authorizeAccount(accountID string) error {
	if !s.Ready() {
		return s.deny(gptcontract.ReasonNotReady, gptcontract.ErrTestChannelUnavailable)
	}
	if !s.allowed(accountID) {
		return s.deny(gptcontract.ReasonAccountNotAllowed, gptcontract.ErrTestAccountNotAllowed)
	}
	return nil
}

// allowed 对账号 ID 与白名单逐项去空白后精确比较；空账号永不命中。
func (s *Service) allowed(accountID string) bool {
	id := strings.TrimSpace(accountID)
	if id == "" {
		return false
	}
	for _, raw := range s.cfg.TestSKUAllowedAccountIDs {
		if strings.TrimSpace(raw) == id {
			return true
		}
	}
	return false
}

// dayStart 返回当前 UTC+8 自然日 00:00 对应的 UTC 时刻。
// 日期分量必须先转换到 CST 时区，否则进程处于 UTC 时会把日界算错 8 小时。
func (s *Service) dayStart() time.Time {
	now := s.now().In(cstZone)
	year, month, day := now.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, cstZone).UTC()
}

// deny 记录受控拒绝事件并返回固定形态的错误（哨兵文案 + reason）。
// 日志只允许出现 reason 字段；不记录账号、邮箱、会话引用或卡密。
func (s *Service) deny(reason string, sentinel error) error {
	logger.Warnw("gpt_recharge_test_channel_denied", "reason", reason)
	return &testChannelError{sentinel: sentinel, reason: reason}
}

// failDependency 处理无法确认放行的依赖错误（核验/计数）。原始错误可能含上游
// 自由文本或会话派生信息，因此既不写入日志/告警 detail，也不进入 Error() 与
// errors.Unwrap 链；只保留固定 reason 与哨兵，调用方按 errors.Is 分类。
func (s *Service) failDependency(reason, alertKind string, sentinel error) error {
	logger.Errorw("gpt_recharge_test_channel_denied", "reason", reason)
	s.alert(alertKind, reason)
	return &testChannelError{sentinel: sentinel, reason: reason}
}

// testChannelError 是测试通道对外错误的唯一具体类型。Error() 只包含哨兵的固定
// 文案与受控 reason 令牌；Unwrap 仅暴露哨兵，因此 errors.Is 仍可命中，
// 但不会经错误链泄露被有意丢弃的上游 cause 文本。
type testChannelError struct {
	sentinel error
	reason   string
}

func (e *testChannelError) Error() string {
	return e.sentinel.Error() + ": " + e.reason
}

// Unwrap 返回哨兵错误，支撑 errors.Is/errors.As；不返回任何上游原始错误。
func (e *testChannelError) Unwrap() error {
	return e.sentinel
}

// Reason 返回不含账号、会话、令牌或上游原文的固定受控原因令牌。
func (e *testChannelError) Reason() string {
	return e.reason
}

func (s *Service) alert(kind, detail string) {
	if s.alerts == nil {
		return
	}
	// 建单前尚无任务/订单，taskID 与 attemptNo 固定为 0；
	// 告警实现会在 taskID==0 时跳过订单补查，不会产生额外查询。
	s.alerts.AlertRecharge(kind, 0, 0, detail)
}

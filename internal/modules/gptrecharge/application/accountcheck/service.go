// Package accountcheck 是账号订阅核验用例：纯函数判定 + 内存缓存编排。
// 本层只依赖 contract 端口，不直接碰 HTTP 客户端与持久化；判定宁可保守，
// 任何"看不懂的上游响应"都归 unavailable / unknown，绝不当 free 放行。
package accountcheck

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// 编译期确保用例满足核验端口。
var _ gptcontract.AccountChecker = (*Service)(nil)

// defaultTTL 核验结果缓存默认有效期。
const defaultTTL = 60 * time.Second

// defaultMaxEntries 缓存条目上限；超出时按到期时刻最旧先淘汰。
const defaultMaxEntries = 1024

// Options 是核验用例构造参数。
type Options struct {
	Probe      gptcontract.AccountProbe
	Now        func() time.Time
	TTL        time.Duration
	MaxEntries int
}

// Service 编排探测端口与判定规则；Snapshot 与 EnsureRechargeable 共用同一 lookup。
type Service struct {
	probe      gptcontract.AccountProbe
	now        func() time.Time
	ttl        time.Duration
	maxEntries int

	mu    sync.Mutex
	cache map[string]cacheEntry
}

// cacheEntry 保存首次成功探测的 profile 与其失效时刻；缓存命中不刷新 CheckedAt。
type cacheEntry struct {
	profile   gptcontract.AccountProfile
	expiresAt time.Time
}

// NewService 构造核验用例；probe 为核心依赖，缺失时 fail-closed panic。
func NewService(opts Options) *Service {
	if opts.Probe == nil {
		panic("gpt recharge account check: probe is nil")
	}
	now := opts.Now
	if now == nil {
		// 必须是函数字面量：写 `time.Now().UTC` 会绑定构造那一刻的 Time 值，
		// 得到恒返回启动瞬间的时钟，缓存条目就永不到期（成功的 free 判定会被永久固化）。
		now = func() time.Time { return time.Now().UTC() }
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = defaultTTL
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultMaxEntries
	}
	return &Service{
		probe:      opts.Probe,
		now:        now,
		ttl:        ttl,
		maxEntries: maxEntries,
		cache:      make(map[string]cacheEntry),
	}
}

// Decide 是充值的唯一放行/拒绝裁决，按 SPEC §0 判定表执行。
//
// 为什么分两步而不是只看 plan_type：accounts/check 给出"这个账号是什么套餐"，
// subscriptions 给出"有没有订阅记录 / 到期到哪天"，这是两件不同的事实。
// 早先把"订阅段读不到"与"账号没有订阅"混成同一个不可用，导致 free 账号（订阅段返回
// 404 表示没有记录）永远被判成核验失败而拒售；现在把订阅段结论显式带在
// SubscriptionLookup 上，按"套餐 × 结论"分别判定。
//
//	套餐 \ 订阅段   absent（明确无记录）        records（有记录）        unset（未接线）
//	free/空          none（可充值）              看到期时间¹               none（历史口径）
//	非 free         unavailable（上游自相矛盾）   看到期时间¹             看到期时间¹
//
// ¹ 到期时间在未来 → active（拒）；已到期 → expired（可充值）；缺失 → unknown（拒）。
// 订阅段"读不到"根本不进本函数：探测层已按 unavailable 报错，调用方 503 拒售。
// 未接线（零值）只出现在测试夹具与尚未赋值的实现，沿用历史口径，绝不比历史更宽松：
// 非 free 仍必须拿到到期时间。
func Decide(profile gptcontract.AccountProfile, now time.Time) (string, error) {
	plan := strings.ToLower(strings.TrimSpace(profile.PlanType))
	isFree := plan == "" || plan == "free"

	switch profile.SubscriptionLookup {
	case gptcontract.SubscriptionLookupAbsent:
		// 上游明确"没有订阅记录"：free 账号的正常形态，可充值。
		if isFree {
			return gptcontract.SubscriptionNone, nil
		}
		// 套餐说非 free、订阅段却说没有记录：上游自相矛盾，无法确认，拒。
		return gptcontract.SubscriptionUnknown, gptcontract.ErrAccountCheckUnavailable
	case gptcontract.SubscriptionLookupRecords:
		// 有记录就一律看到期时间——free 也不例外：套餐字段说 free、订阅却仍在有效期内，
		// 按更安全的一侧（拒）处理，防止上游套餐字段滞后导致重复扣款。
	default:
		if isFree {
			return gptcontract.SubscriptionNone, nil
		}
	}
	if profile.ActiveUntil.IsZero() {
		return gptcontract.SubscriptionUnknown, gptcontract.ErrAccountStatusUnknown
	}
	if profile.ActiveUntil.After(now) {
		return gptcontract.SubscriptionActive, gptcontract.ErrAccountActiveSubscription
	}
	return gptcontract.SubscriptionExpired, nil
}

// Snapshot 产出受控账号视图；探测失败或判定为"无法确认"时不报错，
// CheckStatus=unavailable、SubscriptionStatus=unknown，已拿到的 email/name 尽力回传。
func (s *Service) Snapshot(ctx context.Context, tenantID, sessionRef, accessToken string) gptcontract.AccountSnapshot {
	profile, err := s.lookup(ctx, tenantID, sessionRef, accessToken)
	if err != nil {
		return unavailableSnapshot(profile, s.now())
	}
	status, decideErr := Decide(profile, s.now())
	if errors.Is(decideErr, gptcontract.ErrAccountCheckUnavailable) {
		// 判定为不可用（如"非 free 却无订阅记录"）与探测失败同义：卡片必须显示读不到，
		// 不能显示一个看起来正常、实际已被拒的账号。
		return unavailableSnapshot(profile, s.now())
	}
	return snapshotFromProfile(profile, status)
}

// unavailableSnapshot 是核验不可用的受控视图。
//
// 已认出的套餐要照实回传：卡片状态带说"读不到"，但把 Plus 账号说成 Free（前端在
// plan_type/plan_label 为空时按 Free 兜底）会误导买家以为"免费账号却不让充"。
// 套餐真没读到时两个字段都留空——注意不能借 planLabel 兜底，它把空串归一到 "Free"。
func unavailableSnapshot(profile gptcontract.AccountProfile, now time.Time) gptcontract.AccountSnapshot {
	snap := gptcontract.AccountSnapshot{
		Email:              profile.Email,
		Name:               profile.Name,
		CheckStatus:        gptcontract.AccountCheckUnavailable,
		SubscriptionStatus: gptcontract.SubscriptionUnknown,
		CheckedAt:          now,
	}
	if plan := strings.TrimSpace(profile.PlanType); plan != "" {
		snap.PlanType = profile.PlanType
		snap.PlanLabel = planLabel(plan)
	}
	return snap
}

// VerifyRechargeable 执行账号探测与订阅裁决，并把探测到的账号身份交给测试通道。
// 即使裁决拒绝，也返回已取得的 profile；调用方必须同时检查 error，不能仅凭身份非空放行。
func (s *Service) VerifyRechargeable(ctx context.Context, tenantID, sessionRef, accessToken string) (gptcontract.AccountProfile, error) {
	profile, err := s.lookup(ctx, tenantID, sessionRef, accessToken)
	if err != nil {
		// lookup 的错误已包裹 ErrAccountCheckUnavailable；原样上抛，保留类别。
		return profile, err
	}
	_, decideErr := Decide(profile, s.now())
	return profile, decideErr
}

// EnsureRechargeable fail-closed 闸门：核验不可用或账号不可充值一律返回哨兵错误。
func (s *Service) EnsureRechargeable(ctx context.Context, tenantID, sessionRef, accessToken string) error {
	_, err := s.VerifyRechargeable(ctx, tenantID, sessionRef, accessToken)
	return err
}

// lookup 先查缓存（命中不重呼），未命中走探测；只有成功结果入缓存——
// 探测失败（unavailable）不缓存，避免 60s 内持续拒单，也不放大上游故障面。
//
// 缓存的是**探测事实**（套餐 + 订阅段结论），不是判定结论：像"非 free 却说没有订阅记录"
// 这种由 Decide 判成不可用的 profile 仍会入缓存，因为再探测一次拿到的还是同一条自相矛盾
// 的事实，重呼只会放大外呼；它每次判定都照样拒（不会因为缓存变放行）。
//
// 注意：这是单进程内存缓存，多副本 / 多进程之间不共享，缓存只用于压低同一次点击
// 重试与短时重复探测的外呼次数，不承担强一致口径。
func (s *Service) lookup(ctx context.Context, tenantID, sessionRef, accessToken string) (gptcontract.AccountProfile, error) {
	key := cacheKey(tenantID, sessionRef)

	s.mu.Lock()
	if entry, ok := s.cache[key]; ok && entry.expiresAt.After(s.now()) {
		profile := entry.profile
		s.mu.Unlock()
		return profile, nil
	}
	s.mu.Unlock()

	profile, err := s.probe.Probe(ctx, accessToken)
	if err != nil {
		return profile, err
	}

	s.mu.Lock()
	s.storeLocked(key, profile)
	s.mu.Unlock()
	return profile, nil
}

// cacheKey 用站点 + 会话引用派生缓存键；绝不用 account_id / email 做键，
// 防止 A 会话的核验结果被 B 会话命中串号。
func cacheKey(tenantID, sessionRef string) string {
	return tenantID + "\x00" + sessionRef
}

// storeLocked 写入缓存并做过期清理与上限淘汰。调用方必须持有 s.mu。
func (s *Service) storeLocked(key string, profile gptcontract.AccountProfile) {
	now := s.now()
	for k, entry := range s.cache {
		if !entry.expiresAt.After(now) {
			delete(s.cache, k)
		}
	}
	if len(s.cache) >= s.maxEntries {
		s.evictOldestLocked()
	}
	s.cache[key] = cacheEntry{profile: profile, expiresAt: now.Add(s.ttl)}
}

// evictOldestLocked 淘汰到期时刻最早的一条；调用方必须持有 s.mu。
func (s *Service) evictOldestLocked() {
	oldestKey := ""
	oldestAt := time.Time{}
	for k, entry := range s.cache {
		if oldestKey == "" || entry.expiresAt.Before(oldestAt) {
			oldestKey, oldestAt = k, entry.expiresAt
		}
	}
	if oldestKey != "" {
		delete(s.cache, oldestKey)
	}
}

// snapshotFromProfile 把领域 profile 收敛为对外受控视图。
func snapshotFromProfile(profile gptcontract.AccountProfile, status string) gptcontract.AccountSnapshot {
	snap := gptcontract.AccountSnapshot{
		Email:              profile.Email,
		Name:               profile.Name,
		PlanType:           profile.PlanType,
		PlanLabel:          planLabel(profile.PlanType),
		SubscriptionStatus: status,
		CheckStatus:        gptcontract.AccountCheckOK,
		CheckedAt:          profile.CheckedAt,
	}
	if !profile.ActiveUntil.IsZero() {
		active := profile.ActiveUntil.UTC()
		snap.ActiveUntil = &active
	}
	return snap
}

// planLabel 套餐展示名：白名单归一，空按 free，其它保留原值并首字母大写。
func planLabel(plan string) string {
	switch strings.ToLower(strings.TrimSpace(plan)) {
	case "", "free":
		return "Free"
	case "plus":
		return "Plus"
	case "pro":
		return "Pro"
	case "team":
		return "Team"
	case "business":
		return "Business"
	default:
		return titleCase(plan)
	}
}

// titleCase 首字母大写、其余原样；空串返回空串。
func titleCase(plan string) string {
	plan = strings.TrimSpace(plan)
	if plan == "" {
		return ""
	}
	runes := []rune(plan)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

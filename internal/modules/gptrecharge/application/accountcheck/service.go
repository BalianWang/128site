// Package accountcheck 是账号订阅核验用例：纯函数判定 + 内存缓存编排。
// 本层只依赖 contract 端口，不直接碰 HTTP 客户端与持久化；判定宁可保守，
// 任何"看不懂的上游响应"都归 unavailable / unknown，绝不当 free 放行。
package accountcheck

import (
	"context"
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

// Decide 按规格 §0 顺序判定：free/空 → none；非 free 且未到期 → active；
// 非 free 且缺/不可解析到期时间 → unknown；非 free 且已过期 → expired。
// active_until == now 视为已过期（边界不宽容）。返回错误为三个核验哨兵之一。
func Decide(profile gptcontract.AccountProfile, now time.Time) (string, error) {
	plan := strings.ToLower(strings.TrimSpace(profile.PlanType))
	if plan == "" || plan == "free" {
		return gptcontract.SubscriptionNone, nil
	}
	if profile.ActiveUntil.IsZero() {
		return gptcontract.SubscriptionUnknown, gptcontract.ErrAccountStatusUnknown
	}
	if profile.ActiveUntil.After(now) {
		return gptcontract.SubscriptionActive, gptcontract.ErrAccountActiveSubscription
	}
	return gptcontract.SubscriptionExpired, nil
}

// Snapshot 产出受控账号视图；探测失败不报错，CheckStatus=unavailable、
// SubscriptionStatus=unknown，已拿到的 email/name 尽力回传。
func (s *Service) Snapshot(ctx context.Context, tenantID, sessionRef, accessToken string) gptcontract.AccountSnapshot {
	profile, err := s.lookup(ctx, tenantID, sessionRef, accessToken)
	if err != nil {
		return gptcontract.AccountSnapshot{
			Email:              profile.Email,
			Name:               profile.Name,
			CheckStatus:        gptcontract.AccountCheckUnavailable,
			SubscriptionStatus: gptcontract.SubscriptionUnknown,
			CheckedAt:          s.now(),
		}
	}
	status, _ := Decide(profile, s.now())
	return snapshotFromProfile(profile, status)
}

// EnsureRechargeable fail-closed 闸门：核验不可用或账号不可充值一律返回哨兵错误。
func (s *Service) EnsureRechargeable(ctx context.Context, tenantID, sessionRef, accessToken string) error {
	profile, err := s.lookup(ctx, tenantID, sessionRef, accessToken)
	if err != nil {
		// lookup 的错误已包裹 ErrAccountCheckUnavailable；原样上抛，保留类别。
		return err
	}
	_, err = Decide(profile, s.now())
	return err
}

// lookup 先查缓存（命中不重呼），未命中走探测；只有成功结果入缓存——
// unavailable 不缓存，避免 60s 内持续拒单，也不放大上游故障面。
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

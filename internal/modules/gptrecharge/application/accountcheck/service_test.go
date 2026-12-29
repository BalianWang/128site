package accountcheck

import (
	"context"
	"errors"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// fakeProbe 按脚本顺序返回 profile / 错误；记录调用次数与最后一次拿到的 token。
type fakeProbe struct {
	script []probeResult
	calls  int
	tokens []string
}

type probeResult struct {
	profile gptcontract.AccountProfile
	err     error
}

func (f *fakeProbe) Probe(_ context.Context, accessToken string) (gptcontract.AccountProfile, error) {
	f.calls++
	f.tokens = append(f.tokens, accessToken)
	i := f.calls - 1
	if i >= len(f.script) {
		i = len(f.script) - 1
	}
	return f.script[i].profile, f.script[i].err
}

func TestDecideMatrix(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	absent := gptcontract.SubscriptionLookupAbsent
	records := gptcontract.SubscriptionLookupRecords
	cases := []struct {
		name       string
		profile    gptcontract.AccountProfile
		wantStatus string
		wantErr    error
	}{
		// ---- 订阅段给出明确结论（生产路径）----
		{"free + 无订阅记录 → 可充值", gptcontract.AccountProfile{PlanType: "free", SubscriptionLookup: absent}, gptcontract.SubscriptionNone, nil},
		{"空套餐 + 无订阅记录 → 可充值", gptcontract.AccountProfile{PlanType: "", SubscriptionLookup: absent}, gptcontract.SubscriptionNone, nil},
		{"非 free + 无订阅记录 → 不可用（上游自相矛盾）", gptcontract.AccountProfile{PlanType: "plus", SubscriptionLookup: absent}, gptcontract.SubscriptionUnknown, gptcontract.ErrAccountCheckUnavailable},
		{"记录未到期 → 拒", gptcontract.AccountProfile{PlanType: "plus", SubscriptionLookup: records, ActiveUntil: now.Add(time.Hour)}, gptcontract.SubscriptionActive, gptcontract.ErrAccountActiveSubscription},
		{"记录已过期 → 可充值", gptcontract.AccountProfile{PlanType: "plus", SubscriptionLookup: records, ActiveUntil: now.Add(-time.Hour)}, gptcontract.SubscriptionExpired, nil},
		{"记录缺到期时间 → unknown 拒", gptcontract.AccountProfile{PlanType: "plus", SubscriptionLookup: records}, gptcontract.SubscriptionUnknown, gptcontract.ErrAccountStatusUnknown},
		// 套餐字段说 free、订阅记录却仍在有效期内：按更安全的一侧拒（防重复扣款）。
		{"free 但有未到期记录 → 仍拒", gptcontract.AccountProfile{PlanType: "free", SubscriptionLookup: records, ActiveUntil: now.Add(time.Hour)}, gptcontract.SubscriptionActive, gptcontract.ErrAccountActiveSubscription},
		{"free 且有已过期记录 → 可充值", gptcontract.AccountProfile{PlanType: "free", SubscriptionLookup: records, ActiveUntil: now.Add(-time.Hour)}, gptcontract.SubscriptionExpired, nil},

		// ---- 订阅段未接线（零值）：沿用历史口径，绝不比历史更宽松 ----
		{"free 套餐", gptcontract.AccountProfile{PlanType: "free"}, gptcontract.SubscriptionNone, nil},
		{"空套餐视为 free", gptcontract.AccountProfile{PlanType: ""}, gptcontract.SubscriptionNone, nil},
		{"空白套餐归一", gptcontract.AccountProfile{PlanType: "   "}, gptcontract.SubscriptionNone, nil},
		{"未到期 active", gptcontract.AccountProfile{PlanType: "plus", ActiveUntil: now.Add(time.Hour)}, gptcontract.SubscriptionActive, gptcontract.ErrAccountActiveSubscription},
		{"取消续订但未到期仍算 active", gptcontract.AccountProfile{PlanType: "Plus", ActiveUntil: now.Add(time.Hour), Canceled: true}, gptcontract.SubscriptionActive, gptcontract.ErrAccountActiveSubscription},
		{"已过期", gptcontract.AccountProfile{PlanType: "plus", ActiveUntil: now.Add(-time.Hour)}, gptcontract.SubscriptionExpired, nil},
		{"到期时刻等于 now 视为已过期", gptcontract.AccountProfile{PlanType: "plus", ActiveUntil: now}, gptcontract.SubscriptionExpired, nil},
		{"非 free 缺到期时间 → unknown", gptcontract.AccountProfile{PlanType: "pro"}, gptcontract.SubscriptionUnknown, gptcontract.ErrAccountStatusUnknown},
		{"大小写空白归一后判定", gptcontract.AccountProfile{PlanType: "  Pro "}, gptcontract.SubscriptionUnknown, gptcontract.ErrAccountStatusUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, err := Decide(tc.profile, now)
			if status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", status, tc.wantStatus)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func newTestService(probe *fakeProbe, now time.Time, ttl time.Duration) *Service {
	return NewService(Options{
		Probe: probe,
		Now:   func() time.Time { return now },
		TTL:   ttl,
	})
}

// 同一 session_ref 两次判定只外呼一次；缓存命中沿用首次探测的 profile。
func TestCacheHitCallsProbeOnce(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	probe := &fakeProbe{script: []probeResult{
		{profile: gptcontract.AccountProfile{PlanType: "plus", ActiveUntil: now.Add(time.Hour), CheckedAt: now}},
	}}
	svc := newTestService(probe, now, defaultTTL)

	for i := 0; i < 2; i++ {
		err := svc.EnsureRechargeable(context.Background(), "tenant-1", "ref-A", "tok-A")
		if !errors.Is(err, gptcontract.ErrAccountActiveSubscription) {
			t.Fatalf("call %d: err = %v", i, err)
		}
	}
	if probe.calls != 1 {
		t.Fatalf("probe calls = %d, want 1", probe.calls)
	}
}

// 不同 session_ref 不得串号：B 的核验结果不能命中 A 的缓存。
func TestCacheDoesNotCrossSession(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	probe := &fakeProbe{script: []probeResult{
		{profile: gptcontract.AccountProfile{PlanType: "plus", ActiveUntil: now.Add(time.Hour)}}, // A: active
		{profile: gptcontract.AccountProfile{PlanType: "free"}},                                  // B: none
	}}
	svc := newTestService(probe, now, defaultTTL)

	if err := svc.EnsureRechargeable(context.Background(), "tenant-1", "ref-A", "tok-A"); !errors.Is(err, gptcontract.ErrAccountActiveSubscription) {
		t.Fatalf("A err = %v", err)
	}
	if err := svc.EnsureRechargeable(context.Background(), "tenant-1", "ref-B", "tok-B"); err != nil {
		t.Fatalf("B err = %v, want nil（不得命中 A 的 active 结论）", err)
	}
	if probe.calls != 2 {
		t.Fatalf("probe calls = %d, want 2", probe.calls)
	}
}

// TTL 过期后重新外呼；过期条目被清理。
func TestCacheExpiresAfterTTL(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	clock := now
	probe := &fakeProbe{script: []probeResult{
		{profile: gptcontract.AccountProfile{PlanType: "free"}},
		{profile: gptcontract.AccountProfile{PlanType: "free"}},
	}}
	svc := NewService(Options{
		Probe: probe,
		Now:   func() time.Time { return clock },
		TTL:   time.Minute,
	})

	if err := svc.EnsureRechargeable(context.Background(), "tenant-1", "ref-A", "tok-A"); err != nil {
		t.Fatalf("first: %v", err)
	}
	clock = now.Add(2 * time.Minute)
	if err := svc.EnsureRechargeable(context.Background(), "tenant-1", "ref-A", "tok-A"); err != nil {
		t.Fatalf("second: %v", err)
	}
	if probe.calls != 2 {
		t.Fatalf("probe calls = %d, want 2（TTL 过期后重呼）", probe.calls)
	}
}

// 核验不可用不入缓存：连续两次都要外呼，避免 60s 内持续拒单。
func TestUnavailableIsNotCached(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	probe := &fakeProbe{script: []probeResult{
		{err: gptcontract.ErrAccountCheckUnavailable},
		{err: gptcontract.ErrAccountCheckUnavailable},
	}}
	svc := newTestService(probe, now, defaultTTL)

	for i := 0; i < 2; i++ {
		if err := svc.EnsureRechargeable(context.Background(), "tenant-1", "ref-A", "tok-A"); !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
			t.Fatalf("call %d: err = %v", i, err)
		}
	}
	if probe.calls != 2 {
		t.Fatalf("probe calls = %d, want 2（unavailable 不得缓存）", probe.calls)
	}
}

func TestSnapshotBestEffortOnUnavailable(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	probe := &fakeProbe{script: []probeResult{
		{profile: gptcontract.AccountProfile{Email: "a@b.com", Name: "Zhang"}, err: gptcontract.ErrAccountCheckUnavailable},
	}}
	svc := newTestService(probe, now, defaultTTL)

	snap := svc.Snapshot(context.Background(), "tenant-1", "ref-A", "tok-A")
	if snap.CheckStatus != gptcontract.AccountCheckUnavailable {
		t.Fatalf("CheckStatus = %q", snap.CheckStatus)
	}
	if snap.SubscriptionStatus != gptcontract.SubscriptionUnknown {
		t.Fatalf("SubscriptionStatus = %q", snap.SubscriptionStatus)
	}
	// 已拿到的身份信息尽力回传。
	if snap.Email != "a@b.com" || snap.Name != "Zhang" {
		t.Fatalf("部分身份丢失: %+v", snap)
	}
}

func TestSnapshotMapsProfile(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	activeUntil := now.Add(24 * time.Hour)
	probe := &fakeProbe{script: []probeResult{
		{profile: gptcontract.AccountProfile{
			Email:       "a@b.com",
			Name:        "Zhang San",
			PlanType:    "plus",
			ActiveUntil: activeUntil,
			CheckedAt:   now,
		}},
	}}
	svc := newTestService(probe, now, defaultTTL)

	snap := svc.Snapshot(context.Background(), "tenant-1", "ref-A", "tok-A")
	if snap.CheckStatus != gptcontract.AccountCheckOK {
		t.Fatalf("CheckStatus = %q", snap.CheckStatus)
	}
	if snap.SubscriptionStatus != gptcontract.SubscriptionActive {
		t.Fatalf("SubscriptionStatus = %q", snap.SubscriptionStatus)
	}
	if snap.PlanLabel != "Plus" {
		t.Fatalf("PlanLabel = %q", snap.PlanLabel)
	}
	if snap.ActiveUntil == nil || !snap.ActiveUntil.Equal(activeUntil) {
		t.Fatalf("ActiveUntil = %v", snap.ActiveUntil)
	}
}

// 无到期时间的快照必须省略 active_until 键。
func TestVerifyRechargeableReturnsAccountIdentity(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	profile := gptcontract.AccountProfile{
		AccountID: "upstream-account-1",
		Email:     "buyer@example.test",
		PlanType:  "free",
		CheckedAt: now,
	}
	probe := &fakeProbe{script: []probeResult{{profile: profile}}}
	svc := newTestService(probe, now, defaultTTL)

	got, err := svc.VerifyRechargeable(context.Background(), "tenant-1", "ref-1", "tok-1")
	if err != nil {
		t.Fatalf("VerifyRechargeable returned error: %v", err)
	}
	if got.AccountID != profile.AccountID || got.Email != profile.Email {
		t.Fatalf("identity = %+v, want account/email from probe profile", got)
	}

	// EnsureRechargeable 必须继续复用同一核验路径，不能出现第二套判定。
	if err := svc.EnsureRechargeable(context.Background(), "tenant-1", "ref-1", "tok-1"); err != nil {
		t.Fatalf("EnsureRechargeable returned error: %v", err)
	}
	if probe.calls != 1 {
		t.Fatalf("probe calls = %d, want cached second Ensure call", probe.calls)
	}
}

func TestVerifyRechargeableKeepsDecisionErrorAndProfile(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	profile := gptcontract.AccountProfile{
		AccountID:          "upstream-account-2",
		Email:              "paid@example.test",
		PlanType:           "plus",
		SubscriptionLookup: gptcontract.SubscriptionLookupRecords,
		ActiveUntil:        now.Add(time.Hour),
	}
	probe := &fakeProbe{script: []probeResult{{profile: profile}}}
	svc := newTestService(probe, now, defaultTTL)

	got, err := svc.VerifyRechargeable(context.Background(), "tenant-1", "ref-1", "tok-1")
	if !errors.Is(err, gptcontract.ErrAccountActiveSubscription) {
		t.Fatalf("err = %v, want ErrAccountActiveSubscription", err)
	}
	if got.AccountID != profile.AccountID || got.Email != profile.Email {
		t.Fatalf("profile must remain available to the shared lookup/decide path, got %+v", got)
	}
}

func TestSnapshotOmitsActiveUntilWhenZero(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	probe := &fakeProbe{script: []probeResult{
		{profile: gptcontract.AccountProfile{PlanType: "free", CheckedAt: now}},
	}}
	svc := newTestService(probe, now, defaultTTL)

	snap := svc.Snapshot(context.Background(), "tenant-1", "ref-A", "tok-A")
	if snap.ActiveUntil != nil {
		t.Fatalf("ActiveUntil 应为省略, got %v", *snap.ActiveUntil)
	}
	if snap.PlanLabel != "Free" {
		t.Fatalf("PlanLabel = %q", snap.PlanLabel)
	}
}

// 非 free 却说没有订阅记录：卡片必须显示"读不到"，不能显示一个看起来正常、实际已被拒的账号。
func TestSnapshotUnavailableWhenPaidPlanWithoutRecords(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	probe := &fakeProbe{script: []probeResult{
		{profile: gptcontract.AccountProfile{
			Email:              "a@b.com",
			PlanType:           "plus",
			SubscriptionLookup: gptcontract.SubscriptionLookupAbsent,
			CheckedAt:          now,
		}},
	}}
	svc := newTestService(probe, now, defaultTTL)

	snap := svc.Snapshot(context.Background(), "tenant-1", "ref-A", "tok-A")
	if snap.CheckStatus != gptcontract.AccountCheckUnavailable {
		t.Fatalf("CheckStatus = %q, want unavailable", snap.CheckStatus)
	}
	if snap.SubscriptionStatus != gptcontract.SubscriptionUnknown {
		t.Fatalf("SubscriptionStatus = %q, want unknown", snap.SubscriptionStatus)
	}
	if err := svc.EnsureRechargeable(context.Background(), "tenant-1", "ref-A", "tok-A"); !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
		t.Fatalf("下单闸门 err = %v, want ErrAccountCheckUnavailable", err)
	}
}

// Free 账号拿到"没有订阅记录"的明确结论：卡片必须是"可充值"，下单闸门必须放行。
func TestSnapshotFreeWithNoRecordsIsRechargeable(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	probe := &fakeProbe{script: []probeResult{
		{profile: gptcontract.AccountProfile{
			Email:              "a@b.com",
			Name:               "Balian",
			PlanType:           "free",
			SubscriptionLookup: gptcontract.SubscriptionLookupAbsent,
			CheckedAt:          now,
		}},
	}}
	svc := newTestService(probe, now, defaultTTL)

	snap := svc.Snapshot(context.Background(), "tenant-1", "ref-A", "tok-A")
	if snap.CheckStatus != gptcontract.AccountCheckOK {
		t.Fatalf("CheckStatus = %q, want ok", snap.CheckStatus)
	}
	if snap.SubscriptionStatus != gptcontract.SubscriptionNone {
		t.Fatalf("SubscriptionStatus = %q, want none", snap.SubscriptionStatus)
	}
	if snap.PlanLabel != "Free" {
		t.Fatalf("PlanLabel = %q, want Free", snap.PlanLabel)
	}
	if snap.ActiveUntil != nil {
		t.Fatalf("免费账号不该有到期时间: %v", *snap.ActiveUntil)
	}
	if err := svc.EnsureRechargeable(context.Background(), "tenant-1", "ref-A", "tok-A"); err != nil {
		t.Fatalf("下单闸门应放行, err = %v", err)
	}
}

// 核验不可用且套餐未读到：plan_type / plan_label 必须都为空白，绝不能借 planLabel 兜底成 "Free"
// （否则前端会显示"Free = 免费账号"，与"下单会被拒绝"自相矛盾）。
func TestSnapshotUnavailableKeepsPlanEmptyWhenUnknown(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	probe := &fakeProbe{script: []probeResult{
		{profile: gptcontract.AccountProfile{Email: "a@b.com"}, err: gptcontract.ErrAccountCheckUnavailable},
	}}
	svc := newTestService(probe, now, defaultTTL)

	snap := svc.Snapshot(context.Background(), "tenant-1", "ref-A", "tok-A")
	if snap.CheckStatus != gptcontract.AccountCheckUnavailable {
		t.Fatalf("CheckStatus = %q", snap.CheckStatus)
	}
	if snap.PlanType != "" || snap.PlanLabel != "" {
		t.Fatalf("套餐未读到时必须留空, got plan_type=%q plan_label=%q", snap.PlanType, snap.PlanLabel)
	}
	if snap.Email != "a@b.com" {
		t.Fatalf("已读到的邮箱仍应回传: %+v", snap)
	}
}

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
	cases := []struct {
		name       string
		profile    gptcontract.AccountProfile
		wantStatus string
		wantErr    error
	}{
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

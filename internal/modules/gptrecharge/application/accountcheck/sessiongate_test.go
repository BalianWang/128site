package accountcheck

import (
	"context"
	"errors"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// 适配器的两条消费路径必须分开验证：下单闸门解凭据失败要原样上抛哨兵（fail-closed），
// 提交回执解凭据失败只能退化成 unavailable 视图（页面还要渲染）。

type peekResult struct {
	cred gptcontract.Credential
	err  error
}

type fakePeeker struct {
	calls  int
	result peekResult
}

func (p *fakePeeker) PeekByRef(_ context.Context, tenantID, _, ref string) (gptcontract.Credential, error) {
	p.calls++
	if tenantID == "" || ref == "" {
		return gptcontract.Credential{}, gptcontract.ErrSessionNotFound
	}
	return p.result.cred, p.result.err
}

type fakeChecker struct {
	ensureCalls int
	snapCalls   int
	gotToken    string
}

func (c *fakeChecker) Snapshot(_ context.Context, _, _, accessToken string) gptcontract.AccountSnapshot {
	c.snapCalls++
	c.gotToken = accessToken
	return gptcontract.AccountSnapshot{
		PlanType:           "plus",
		SubscriptionStatus: gptcontract.SubscriptionActive,
		CheckStatus:        gptcontract.AccountCheckOK,
		CheckedAt:          time.Now().UTC(),
	}
}

func (c *fakeChecker) EnsureRechargeable(_ context.Context, _, _, accessToken string) error {
	c.ensureCalls++
	c.gotToken = accessToken
	return gptcontract.ErrAccountActiveSubscription
}

func TestSessionGateEnsureForwardsPeekFailure(t *testing.T) {
	peeker := &fakePeeker{result: peekResult{err: gptcontract.ErrSessionNotFound}}
	checker := &fakeChecker{}
	gate := NewSessionGate(peeker, checker)

	err := gate.EnsureSessionRechargeable(context.Background(), "site-1", "browser-1", "ref-1")
	if !errors.Is(err, gptcontract.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
	// 解凭据失败绝不能再问一次核验，更不能当放行。
	if checker.ensureCalls != 0 {
		t.Fatalf("ensureCalls = %d, want 0", checker.ensureCalls)
	}
}

func TestSessionGateEnsurePassesTokenToChecker(t *testing.T) {
	peeker := &fakePeeker{result: peekResult{cred: gptcontract.Credential{AccessToken: "tok-1"}}}
	checker := &fakeChecker{}
	gate := NewSessionGate(peeker, checker)

	err := gate.EnsureSessionRechargeable(context.Background(), "site-1", "browser-1", "ref-1")
	if !errors.Is(err, gptcontract.ErrAccountActiveSubscription) {
		t.Fatalf("err = %v, want ErrAccountActiveSubscription", err)
	}
	if checker.gotToken != "tok-1" {
		t.Fatalf("checker 收到的 token = %q", checker.gotToken)
	}
}

func TestSessionGateSnapshotDegradesOnPeekFailure(t *testing.T) {
	peeker := &fakePeeker{result: peekResult{err: gptcontract.ErrSessionNotFound}}
	checker := &fakeChecker{}
	gate := NewSessionGate(peeker, checker)

	snap := gate.SnapshotBySession(context.Background(), "site-1", "browser-1", "ref-1")
	if snap.CheckStatus != gptcontract.AccountCheckUnavailable {
		t.Fatalf("CheckStatus = %q", snap.CheckStatus)
	}
	if snap.SubscriptionStatus != gptcontract.SubscriptionUnknown {
		t.Fatalf("SubscriptionStatus = %q", snap.SubscriptionStatus)
	}
	if snap.CheckedAt.IsZero() {
		t.Fatal("CheckedAt 不应为零值")
	}
	if checker.snapCalls != 0 {
		t.Fatalf("snapCalls = %d, want 0", checker.snapCalls)
	}
	if snap.Email != "" || snap.ActiveUntil != nil {
		t.Fatalf("失败视图不得带任何账号事实: %+v", snap)
	}
}

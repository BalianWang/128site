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
	verifyCalls int
	gotToken    string

	verifyProfile gptcontract.AccountProfile
	verifyErr     error
	verifyOK      bool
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

func (c *fakeChecker) VerifyRechargeable(_ context.Context, _, _, accessToken string) (gptcontract.AccountProfile, error) {
	c.verifyCalls++
	c.gotToken = accessToken
	if c.verifyErr != nil {
		return c.verifyProfile, c.verifyErr
	}
	if c.verifyOK {
		return c.verifyProfile, nil
	}
	return c.verifyProfile, gptcontract.ErrAccountActiveSubscription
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

func TestSessionGateVerifyReturnsIdentityAndCachesBySession(t *testing.T) {
	peeker := &fakePeeker{result: peekResult{cred: gptcontract.Credential{AccessToken: "tok-1"}}}
	checker := &fakeChecker{
		verifyOK: true,
		verifyProfile: gptcontract.AccountProfile{
			AccountID: "account-1",
			Email:     "buyer@example.test",
			PlanType:  "free",
		},
	}
	gate := NewSessionGate(peeker, checker)

	identity, err := gate.VerifySessionRechargeable(context.Background(), "site-1", "browser-1", "ref-1")
	if err != nil {
		t.Fatalf("VerifySessionRechargeable returned error: %v", err)
	}
	if identity != (gptcontract.AccountIdentity{AccountID: "account-1", Email: "buyer@example.test"}) {
		t.Fatalf("identity = %+v", identity)
	}

	if _, err := gate.VerifySessionRechargeable(context.Background(), "site-1", "browser-1", "ref-1"); err != nil {
		t.Fatalf("cached verify returned error: %v", err)
	}
	if checker.verifyCalls != 2 || peeker.calls != 2 {
		t.Fatalf("calls: verify=%d peek=%d, want 2/2; profile caching is owned by account service", checker.verifyCalls, peeker.calls)
	}
}

func TestSessionGateVerifyFailsClosedOnPeekAndDecisionErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		peekErr    error
		verifyErr  error
		wantErr    error
		wantVerify bool
	}{
		{name: "credential peek", peekErr: gptcontract.ErrSessionNotFound, wantErr: gptcontract.ErrSessionNotFound},
		{name: "probe unavailable", verifyErr: gptcontract.ErrAccountCheckUnavailable, wantErr: gptcontract.ErrAccountCheckUnavailable, wantVerify: true},
		{name: "unknown status", verifyErr: gptcontract.ErrAccountStatusUnknown, wantErr: gptcontract.ErrAccountStatusUnknown, wantVerify: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peeker := &fakePeeker{result: peekResult{err: tc.peekErr, cred: gptcontract.Credential{AccessToken: "tok"}}}
			checker := &fakeChecker{verifyErr: tc.verifyErr}
			gate := NewSessionGate(peeker, checker)

			identity, err := gate.VerifySessionRechargeable(context.Background(), "site-1", "browser-1", "ref-1")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if identity != (gptcontract.AccountIdentity{}) {
				t.Fatalf("identity = %+v, want zero on failure", identity)
			}
			if checker.verifyCalls != boolToInt(tc.wantVerify) {
				t.Fatalf("verifyCalls = %d, want %d", checker.verifyCalls, boolToInt(tc.wantVerify))
			}
		})
	}
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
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

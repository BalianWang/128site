package accountcheck

import (
	"context"
	"errors"
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// 关掉核验开关等于停售充值单：拒售闸门必须与"探测失败"给出同一个哨兵，
// 这样订单侧与 HTTP 层不需要为"开关关闭"再写一条分支（少一条分支就少一个 fail-open 口）。
func TestDisabledGateAlwaysRejects(t *testing.T) {
	gate := NewDisabledGate()

	err := gate.EnsureSessionRechargeable(context.Background(), "site-1", "browser-1", "ref-1")
	if !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
		t.Fatalf("err = %v, want ErrAccountCheckUnavailable", err)
	}

	identity, verifyErr := gate.VerifySessionRechargeable(context.Background(), "site-1", "browser-1", "ref-1")
	if !errors.Is(verifyErr, gptcontract.ErrAccountCheckUnavailable) {
		t.Fatalf("verifyErr = %v, want ErrAccountCheckUnavailable", verifyErr)
	}
	if identity != (gptcontract.AccountIdentity{}) {
		t.Fatalf("identity = %+v, want zero identity when disabled", identity)
	}

	snap := gate.SnapshotBySession(context.Background(), "site-1", "browser-1", "ref-1")
	if snap.CheckStatus != gptcontract.AccountCheckUnavailable {
		t.Fatalf("CheckStatus = %q", snap.CheckStatus)
	}
	if snap.SubscriptionStatus != gptcontract.SubscriptionUnknown {
		t.Fatalf("SubscriptionStatus = %q", snap.SubscriptionStatus)
	}
	if snap.CheckedAt.IsZero() {
		t.Fatal("CheckedAt 不应为零值：前端要靠它判断快照新鲜度")
	}
	if snap.Email != "" || snap.Name != "" || snap.PlanType != "" || snap.ActiveUntil != nil {
		t.Fatalf("拒售视图不得带任何账号事实: %+v", snap)
	}
}

// 空入参也不能变成"放行"的旁路：拒售闸门不看任何输入。
func TestDisabledGateIgnoresEmptyInputs(t *testing.T) {
	gate := NewDisabledGate()
	if err := gate.EnsureSessionRechargeable(context.Background(), "", "", ""); !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
		t.Fatalf("err = %v, want ErrAccountCheckUnavailable", err)
	}
}

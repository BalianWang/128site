package application

import (
	"context"
	"errors"
	"testing"
	"time"

	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	gptaccountcheck "github.com/dujiao-next/internal/modules/gptrecharge/application/accountcheck"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// fakeAccountChecker 下单闸门替身：记录入参，按脚本返回核验哨兵。
type fakeAccountChecker struct {
	err      error
	calls    int
	seenRef  string
	seenSite string
}

func (f *fakeAccountChecker) EnsureSessionRechargeable(_ context.Context, tenantID, browserDigest, sessionRef string) error {
	f.calls++
	f.seenSite = tenantID
	f.seenRef = sessionRef
	return f.err
}

func (f wbRechargeFixture) countTasks(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.db.Model(&gptdomain.Task{}).Count(&n).Error; err != nil {
		t.Fatalf("count tasks failed: %v", err)
	}
	return n
}

// 闸门在事务外：核验不可充值 / 不可用时拒绝，不建父子单、不占卡、不落任务。
func TestRechargeOrderGateRejectsWithoutSideEffects(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"已有未到期订阅", gptcontract.ErrAccountActiveSubscription},
		{"核验服务不可用", gptcontract.ErrAccountCheckUnavailable},
		{"套餐状态无法确认", gptcontract.ErrAccountStatusUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupWBRechargeFixture(t, "account-gate-"+tc.name)
			f.addCard(t, "PLUS", "fp-gate-"+tc.name)
			const sessionRef = "t-ref-gate"
			f.seedSession(t, sessionRef, "browser-gate-1", time.Now().Add(gptdomain.SessionTTL))

			checker := &fakeAccountChecker{err: tc.err}
			f.svc.SetRechargeAccountChecker(checker)

			_, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-gate-"+tc.name, "buyer@example.com", "browser-gate-1", sessionRef))
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if checker.calls != 1 {
				t.Fatalf("闸门调用次数 = %d, want 1", checker.calls)
			}
			if checker.seenRef != sessionRef {
				t.Fatalf("闸门收到 ref = %q", checker.seenRef)
			}
			if n := f.countOrders(t); n != 0 {
				t.Fatalf("拒绝路径不得建单, orders=%d", n)
			}
			if n := f.countTasks(t); n != 0 {
				t.Fatalf("拒绝路径不得落任务, tasks=%d", n)
			}
			if cards := f.reservedCards(t); len(cards) != 0 {
				t.Fatalf("拒绝路径不得占卡, reserved=%d", len(cards))
			}
		})
	}
}

// 未装配闸门（nil）时保持既有行为：不拦截下单。
// nil 只可能出现在测试夹具里：生产装配由 bootstrap 保证一定注入闸门（核验关闭时注入拒售闸门），
// 见 internal/app/httpserver/integrationtest 的账号闸门装配用例与 bootstrap 的结构守卫。
func TestRechargeOrderGateNilSkipsCheck(t *testing.T) {
	f := setupWBRechargeFixture(t, "account-gate-nil")
	f.addCard(t, "PLUS", "fp-gate-nil")
	const sessionRef = "t-ref-gate-nil"
	f.seedSession(t, sessionRef, "browser-gate-1", time.Now().Add(gptdomain.SessionTTL))

	// 不显式 SetRechargeAccountChecker：字段保持 nil。
	order, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-gate-nil", "buyer@example.com", "browser-gate-1", sessionRef))
	if err != nil {
		t.Fatalf("未装配闸门时应保持既有放行路径: %v", err)
	}
	if n := f.countOrders(t); n != 2 {
		t.Fatalf("orders=%d, want parent+child 2", n)
	}
	_ = order
}

// 核验被运维关闭（account_probe_enabled=false）时装配的是拒售闸门：下单必须被拒，
// 且与"探测失败"完全同一条路径——不建父子单、不占卡、不落任务、不消耗 CDK。
// 用真实 DisabledGate 而不是替身，防止"关开关 = 跳过核验"的语义被静默改回来。
func TestRechargeOrderGateDisabledProbeRejects(t *testing.T) {
	f := setupWBRechargeFixture(t, "account-gate-disabled")
	const fingerprint = "fp-gate-disabled"
	f.addCard(t, "PLUS", fingerprint)
	const sessionRef = "t-ref-gate-disabled"
	f.seedSession(t, sessionRef, "browser-gate-1", time.Now().Add(gptdomain.SessionTTL))

	f.svc.SetRechargeAccountChecker(gptaccountcheck.NewDisabledGate())

	_, err := f.svc.CreateRechargeOrder(f.checkout("PLUS", "req-gate-disabled", "buyer@example.com", "browser-gate-1", sessionRef))
	if !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
		t.Fatalf("err = %v, want ErrAccountCheckUnavailable", err)
	}
	if n := f.countOrders(t); n != 0 {
		t.Fatalf("拒售路径不得建单, orders=%d", n)
	}
	if n := f.countTasks(t); n != 0 {
		t.Fatalf("拒售路径不得落任务, tasks=%d", n)
	}
	if cards := f.reservedCards(t); len(cards) != 0 {
		t.Fatalf("拒售路径不得占卡, reserved=%d", len(cards))
	}
	// 卡必须仍是可售状态（未被消耗、未被预留），否则停售期间会白白烧掉库存。
	var card cardsecretdomain.Secret
	if err := f.db.Where("fingerprint = ?", fingerprint).First(&card).Error; err != nil {
		t.Fatalf("load card failed: %v", err)
	}
	if card.Status != cardsecretdomain.StatusAvailable {
		t.Fatalf("拒售路径不得消耗卡密, status=%s", card.Status)
	}
}

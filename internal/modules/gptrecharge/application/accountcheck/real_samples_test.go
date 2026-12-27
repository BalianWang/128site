package accountcheck_test

// 本文件用**真实上游响应样本**贯通"HTTP → 探测客户端 → 判定 → 快照 / 下单闸门"整条链路，
// 而不是只钉某个函数的返回值或源码字符串。样本全部来自线上取证（2026-12-27/28
// 生产日志 gpt_recharge_account_probe 三条原始行与 Plus 账号实测）。
//
// 背景：Free 账号的 /backend-api/subscriptions 返回 404 {"detail":"Not Found"}，
// 旧实现把这段当传输故障上抛，判定层从未被问到就整体判成"核验不可用"，free 账号永远拒售。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gptaccountcheck "github.com/dujiao-next/internal/modules/gptrecharge/application/accountcheck"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/accountprobe"
)

// upstream 是可控的上游三端点替身：响应体就是线上原样片段。
type upstream struct {
	accountsStatus int
	accountsPlan   string
	subsStatus     int
	subsBody       string
	subsDelay      time.Duration
}

func (u upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/backend-api/me":
		// 线上 /me 的真实形状（顶层键 ads_segment_id…/email/name…），这里保留关键字段。
		w.Write([]byte(`{"object":"user","id":"user-1","email":"balian.wang1997@gmail.com","name":"balian wang"}`))
	case "/backend-api/accounts/check/v4-2023-04-27":
		if u.accountsStatus != 0 && u.accountsStatus != http.StatusOK {
			w.WriteHeader(u.accountsStatus)
			w.Write([]byte(`{"detail":"Not Found"}`))
			return
		}
		plan := u.accountsPlan
		if plan == "" {
			plan = "free"
		}
		// 线上形状：accounts 是以账号 ID 为键的对象（shape=accounts:object:N）。
		w.Write([]byte(`{"accounts":{"acc-1":{"is_default":true,"account":{"account_id":"acc-1","plan_type":"` + plan + `"}}},"account_ordering":["acc-1"]}`))
	case "/backend-api/subscriptions":
		if u.subsDelay > 0 {
			select {
			case <-time.After(u.subsDelay):
			case <-r.Context().Done():
				return
			}
		}
		if u.subsStatus != 0 && u.subsStatus != http.StatusOK {
			w.WriteHeader(u.subsStatus)
			w.Write([]byte(u.subsBody))
			return
		}
		w.Write([]byte(u.subsBody))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// newService 按线上装配方式构造：真实 HTTP 客户端 + 真实核验用例（无替身、无桩函数）。
func newService(t *testing.T, u upstream, timeout time.Duration) *gptaccountcheck.Service {
	t.Helper()
	server := httptest.NewServer(u)
	t.Cleanup(server.Close)
	client, err := accountprobe.NewClient(accountprobe.Config{BaseURL: server.URL, Timeout: timeout})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return gptaccountcheck.NewService(gptaccountcheck.Options{
		Probe: client,
		Now:   func() time.Time { return time.Date(2026, 12, 28, 2, 0, 0, 0, time.UTC) },
	})
}

// TestRechargeDecisionFromRealUpstreamSamples 是本次回归的主用例矩阵：
// 每一行 = 一种真实上游响应，期望 = 买家看到的结论 + 下单闸门的裁决。
func TestRechargeDecisionFromRealUpstreamSamples(t *testing.T) {
	const futureUntil = "2027-01-18T00:00:00Z" // 线上 Plus 账号实测到期日
	const pastUntil = "2020-01-01T00:00:00Z"

	cases := []struct {
		name           string
		upstream       upstream
		timeout        time.Duration
		wantCheck      string
		wantSub        string
		wantErr        error
		wantPlanLabel  string
		wantHasRevenue bool
	}{
		{
			// 线上截图 3 那次：bytes=46 / http_status=404 / top_keys=detail
			name:          "free + 404 detail（线上 Free 账号原样）→ 可充值",
			upstream:      upstream{subsStatus: http.StatusNotFound, subsBody: `{"detail":"Not Found"}`},
			wantCheck:     gptcontract.AccountCheckOK,
			wantSub:       gptcontract.SubscriptionNone,
			wantPlanLabel: "Free",
		},
		{
			name:          "free + subscriptions 空数组 → 可充值",
			upstream:      upstream{subsBody: `{"subscriptions":[]}`},
			wantCheck:     gptcontract.AccountCheckOK,
			wantSub:       gptcontract.SubscriptionNone,
			wantPlanLabel: "Free",
		},
		{
			name:          "free + 空对象 → 可充值",
			upstream:      upstream{subsBody: `{}`},
			wantCheck:     gptcontract.AccountCheckOK,
			wantSub:       gptcontract.SubscriptionNone,
			wantPlanLabel: "Free",
		},
		{
			name:          "free + null → 可充值",
			upstream:      upstream{subsBody: `null`},
			wantCheck:     gptcontract.AccountCheckOK,
			wantSub:       gptcontract.SubscriptionNone,
			wantPlanLabel: "Free",
		},
		{
			name:          "free + {\"data\":null} → 可充值",
			upstream:      upstream{subsBody: `{"data":null}`},
			wantCheck:     gptcontract.AccountCheckOK,
			wantSub:       gptcontract.SubscriptionNone,
			wantPlanLabel: "Free",
		},
		{
			// 有记录但到期时间缺失：既不能确认"没订阅"，也不能确认"还在期"，只能拒。
			name:          "free + 有记录但缺到期时间 → unknown、拒",
			upstream:      upstream{subsBody: `{"subscriptions":[{"plan_type":"plus","is_active":true}]}`},
			wantCheck:     gptcontract.AccountCheckOK,
			wantSub:       gptcontract.SubscriptionUnknown,
			wantErr:       gptcontract.ErrAccountStatusUnknown,
			wantPlanLabel: "Plus",
		},
		{
			name:          "free + 未到期记录（套餐字段滞后）→ 拒",
			upstream:      upstream{subsBody: `{"plan_type":"plus","active_until":"` + futureUntil + `"}`},
			wantCheck:     gptcontract.AccountCheckOK,
			wantSub:       gptcontract.SubscriptionActive,
			wantErr:       gptcontract.ErrAccountActiveSubscription,
			wantPlanLabel: "Plus",
		},
		{
			name:          "free + 已过期记录 → 可充值",
			upstream:      upstream{subsBody: `{"plan_type":"plus","active_until":"` + pastUntil + `"}`},
			wantCheck:     gptcontract.AccountCheckOK,
			wantSub:       gptcontract.SubscriptionExpired,
			wantPlanLabel: "Plus",
		},
		{
			// 2026-12-27T22:31:39Z 那次 Plus 实测：顶层裸订阅对象，bytes=1553
			name: "plus + 顶层裸订阅对象（线上 Plus 账号原样）→ 拒",
			upstream: upstream{accountsPlan: "plus", subsBody: `{"id":"sub_1","plan_type":"plus","active_until":"` +
				futureUntil + `","is_active":true,"is_delinquent":false,"cancel_at_period_end":false}`},
			wantCheck:     gptcontract.AccountCheckOK,
			wantSub:       gptcontract.SubscriptionActive,
			wantErr:       gptcontract.ErrAccountActiveSubscription,
			wantPlanLabel: "Plus",
		},
		{
			name:          "plus + 404（自相矛盾）→ 不可用、拒",
			upstream:      upstream{accountsPlan: "plus", subsStatus: http.StatusNotFound, subsBody: `{"detail":"Not Found"}`},
			wantCheck:     gptcontract.AccountCheckUnavailable,
			wantSub:       gptcontract.SubscriptionUnknown,
			wantErr:       gptcontract.ErrAccountCheckUnavailable,
			wantPlanLabel: "Plus",
		},
		{
			name:      "free + 500 → 不可用、拒",
			upstream:  upstream{subsStatus: http.StatusInternalServerError, subsBody: `{"error":"boom"}`},
			wantCheck: gptcontract.AccountCheckUnavailable,
			wantSub:   gptcontract.SubscriptionUnknown,
			wantErr:   gptcontract.ErrAccountCheckUnavailable,
		},
		{
			name:      "free + 超时 → 不可用、拒",
			upstream:  upstream{subsBody: `{"subscriptions":[]}`, subsDelay: 500 * time.Millisecond},
			timeout:   100 * time.Millisecond,
			wantCheck: gptcontract.AccountCheckUnavailable,
			wantSub:   gptcontract.SubscriptionUnknown,
			wantErr:   gptcontract.ErrAccountCheckUnavailable,
		},
		{
			// 泛化信封：能解析但是认不出的结构，绝不能当成"没有订阅"。
			name:      "free + 未知信封 {\"status\":\"success\"} → 不可用、拒",
			upstream:  upstream{subsBody: `{"status":"success"}`},
			wantCheck: gptcontract.AccountCheckUnavailable,
			wantSub:   gptcontract.SubscriptionUnknown,
			wantErr:   gptcontract.ErrAccountCheckUnavailable,
		},
		{
			// accounts/check 是唯一的事实源，它读不到就一律拒售，订阅段再"正常"也不行。
			name:      "accounts/check 500 + 订阅段空 → 不可用、拒",
			upstream:  upstream{accountsStatus: http.StatusInternalServerError, subsBody: `{"subscriptions":[]}`},
			wantCheck: gptcontract.AccountCheckUnavailable,
			wantSub:   gptcontract.SubscriptionUnknown,
			wantErr:   gptcontract.ErrAccountCheckUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			timeout := tc.timeout
			if timeout == 0 {
				timeout = time.Second
			}
			svc := newService(t, tc.upstream, timeout)

			// 卡片侧：Snapshot 不得报错，只回受控结论。
			snap := svc.Snapshot(context.Background(), "main.example.test", "ref-live", "tok-live")
			if snap.CheckStatus != tc.wantCheck {
				t.Fatalf("check_status = %q, want %q", snap.CheckStatus, tc.wantCheck)
			}
			if snap.SubscriptionStatus != tc.wantSub {
				t.Fatalf("subscription_status = %q, want %q", snap.SubscriptionStatus, tc.wantSub)
			}
			if tc.wantPlanLabel != "" && snap.PlanLabel != tc.wantPlanLabel {
				t.Fatalf("plan_label = %q, want %q", snap.PlanLabel, tc.wantPlanLabel)
			}
			if tc.wantSub == gptcontract.SubscriptionActive && snap.ActiveUntil == nil {
				t.Fatal("active 必须带到期时间")
			}
			if snap.Email == "" && tc.upstream.accountsStatus == 0 {
				t.Fatal("识别出的账号必须回传邮箱（卡片展示用）")
			}

			// 下单闸门：可充值 → nil；其余 → 对应哨兵（订单侧据此 503/400 拒售）。
			err := svc.EnsureRechargeable(context.Background(), "main.example.test", "ref-live", "tok-live")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("gate err = %v, want %v", err, tc.wantErr)
			}
			// 错误串绝不带凭据。
			if err != nil && strings.Contains(err.Error(), "tok-live") {
				t.Fatalf("错误串泄漏 accessToken: %v", err)
			}
		})
	}
}

// TestFreeAccountIsRechargeableEndToEnd 是本次事故的最小复现：Free 账号 + 404。
// 单独立一条，便于在 CI 输出里一眼看到"Free 走通了"。
func TestFreeAccountIsRechargeableEndToEnd(t *testing.T) {
	svc := newService(t, upstream{subsStatus: http.StatusNotFound, subsBody: `{"detail":"Not Found"}`}, time.Second)

	snap := svc.Snapshot(context.Background(), "main.example.test", "ref-free", "tok-free")
	if snap.CheckStatus != gptcontract.AccountCheckOK || snap.SubscriptionStatus != gptcontract.SubscriptionNone {
		t.Fatalf("free 账号应判可充值: check=%q sub=%q", snap.CheckStatus, snap.SubscriptionStatus)
	}
	if snap.PlanLabel != "Free" || snap.Name != "balian wang" || snap.Email != "balian.wang1997@gmail.com" {
		t.Fatalf("卡片字段缺失: %+v", snap)
	}
	if snap.ActiveUntil != nil {
		t.Fatalf("free 账号不该有到期日: %v", *snap.ActiveUntil)
	}
	if err := svc.EnsureRechargeable(context.Background(), "main.example.test", "ref-free", "tok-free"); err != nil {
		t.Fatalf("free 账号下单闸门应放行: %v", err)
	}
}

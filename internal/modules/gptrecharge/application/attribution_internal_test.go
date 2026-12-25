package application

import (
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// TestBuildAttributionRequiresProvableFacts 守住缺陷 15 的受理侧证据门槛：
// 回执必须能证明卡、目标、套餐与代次，任何缺失或不一致都必须返回非空原因（冻结待核）。
func TestBuildAttributionRequiresProvableFacts(t *testing.T) {
	card := gptcontract.ReservedCard{CardID: 1, SKUID: 101, CardKey: "PLUS-CDK-1", PlanCode: "plus"}
	task := &gptdomain.Task{AttemptNo: 2}

	cases := []struct {
		name     string
		accepted gptcontract.Accepted
		email    string
		want     string
	}{
		{
			name:     "order_type_missing",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "", PlanType: "plus", CardKey: "PLUS-CDK-1"},
			email:    "buyer@example.com",
			want:     "accepted_order_type_missing",
		},
		{
			name:     "order_type_mismatch_direct",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "direct", PlanType: "plus", CardKey: "PLUS-CDK-1"},
			email:    "buyer@example.com",
			want:     "accepted_order_type_mismatch:direct",
		},
		{
			name:     "plan_type_missing",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "card_key", CardKey: "PLUS-CDK-1"},
			email:    "buyer@example.com",
			want:     "accepted_plan_type_missing",
		},
		{
			name:     "email_mismatch",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "card_key", PlanType: "plus", Email: "other@example.com", CardKey: "PLUS-CDK-1"},
			email:    "buyer@example.com",
			want:     "accepted_email_mismatch",
		},
		{
			name:     "accepted_card_missing",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "card_key", PlanType: "plus"},
			email:    "buyer@example.com",
			want:     "accepted_card_missing",
		},
		{
			name:     "accepted_card_mismatch",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "card_key", PlanType: "plus", CardKey: "PLUS-CDK-OTHER"},
			email:    "buyer@example.com",
			want:     "accepted_card_mismatch",
		},
		{
			name:     "accepted_plan_type_mismatch",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "card_key", PlanType: "pro5", CardKey: "PLUS-CDK-1"},
			email:    "buyer@example.com",
			want:     "accepted_plan_type_mismatch:pro5",
		},
		{
			name:     "ok_without_reported_email",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "card_key", PlanType: "plus", CardKey: "PLUS-CDK-1"},
			email:    "Buyer@Example.com",
			want:     "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attribution, reason := buildAttribution(task, card, gptcontractEvidenceContact(tc.email), tc.accepted)
			if reason != tc.want {
				t.Fatalf("reason = %q, want %q", reason, tc.want)
			}
			if reason != "" {
				if attribution != (gptcontract.Attribution{}) {
					t.Fatalf("attribution must be zero on failure: %+v", attribution)
				}
				return
			}
			if attribution.OrderType != "card_key" || attribution.PlanType != "plus" {
				t.Fatalf("attribution types = %+v", attribution)
			}
			if attribution.CardDigest != gptcontract.EvidenceFingerprint(card.CardKey) {
				t.Fatalf("card digest mismatch")
			}
			if attribution.EmailDigest != gptcontract.EvidenceFingerprint("buyer@example.com") {
				t.Fatalf("email digest must normalize case")
			}
			if attribution.AttemptNo != task.AttemptNo {
				t.Fatalf("attempt no = %d", attribution.AttemptNo)
			}
		})
	}
}

// gptcontractEvidenceContact 归一化联系方式，保持与提交链路同一口径。
func gptcontractEvidenceContact(email string) string {
	return ContactNormalize(email)
}

// TestSettleAttributionGapRejectsUnprovableResults 守住缺陷 15 的核销侧复核：
// 同 UUID 但错卡 / 错目标 / 错套餐 / 旧代次，或快照缺失，都必须判为不可证明归属。
func TestSettleAttributionGapRejectsUnprovableResults(t *testing.T) {
	card := gptcontract.ReservedCard{CardID: 1, SKUID: 101, CardKey: "PLUS-CDK-1"}
	base := &gptdomain.Task{
		AttemptNo:             3,
		AttributedOrderType:   "card_key",
		AttributedPlanType:    "plus",
		AttributedCardDigest:  gptcontract.EvidenceFingerprint(card.CardKey),
		AttributedEmailDigest: gptcontract.EvidenceFingerprint("buyer@example.com"),
		AttributedAttemptNo:   3,
	}
	okResult := gptcontract.Result{
		UpstreamUUID: "UP-1",
		OrderType:    "card_key",
		PlanType:     "plus",
		CardKey:      card.CardKey,
		Email:        "buyer@example.com",
		Status:       gptcontract.MerchantStatusSuccess,
	}
	if gap := settleAttributionGap(base, card, okResult); gap != "" {
		t.Fatalf("matching evidence must settle, got %q", gap)
	}

	cases := []struct {
		name   string
		mutate func(*gptdomain.Task)
		result gptcontract.Result
		want   string
	}{
		{name: "snapshot_order_type_missing", mutate: func(x *gptdomain.Task) { x.AttributedOrderType = "" }, result: okResult, want: "attribution_order_type_missing"},
		{name: "snapshot_plan_missing", mutate: func(x *gptdomain.Task) { x.AttributedPlanType = "" }, result: okResult, want: "attribution_plan_type_missing"},
		{name: "snapshot_card_missing", mutate: func(x *gptdomain.Task) { x.AttributedCardDigest = "" }, result: okResult, want: "attribution_card_missing"},
		{name: "snapshot_email_missing", mutate: func(x *gptdomain.Task) { x.AttributedEmailDigest = "" }, result: okResult, want: "attribution_email_missing"},
		{name: "stale_attempt", mutate: func(x *gptdomain.Task) { x.AttemptNo = 4 }, result: okResult, want: "attribution_stale_attempt"},
		{
			name:   "result_order_type_mismatch",
			mutate: func(*gptdomain.Task) {},
			result: func() gptcontract.Result { r := okResult; r.OrderType = "direct"; return r }(),
			want:   "result_order_type_mismatch",
		},
		{
			name:   "result_plan_type_mismatch",
			mutate: func(*gptdomain.Task) {},
			result: func() gptcontract.Result { r := okResult; r.PlanType = "pro"; return r }(),
			want:   "result_plan_type_mismatch",
		},
		{
			name:   "reserved_card_changed",
			mutate: func(*gptdomain.Task) {},
			result: okResult,
			want:   "attribution_card_changed",
		},
		{
			name:   "result_card_mismatch",
			mutate: func(*gptdomain.Task) {},
			result: func() gptcontract.Result { r := okResult; r.CardKey = "PLUS-CDK-OTHER"; return r }(),
			want:   "result_card_mismatch",
		},
		{
			name:   "result_email_mismatch",
			mutate: func(*gptdomain.Task) {},
			result: func() gptcontract.Result { r := okResult; r.Email = "attacker@example.com"; return r }(),
			want:   "result_email_mismatch",
		},
		{
			name:   "result_email_missing",
			mutate: func(*gptdomain.Task) {},
			result: func() gptcontract.Result { r := okResult; r.Email = ""; return r }(),
			want:   "result_email_mismatch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := *base
			tc.mutate(&task)
			gotCard := card
			if tc.name == "reserved_card_changed" {
				gotCard = gptcontract.ReservedCard{CardID: 2, SKUID: 101, CardKey: "PLUS-CDK-2"}
			}
			if gap := settleAttributionGap(&task, gotCard, tc.result); gap != tc.want {
				t.Fatalf("gap = %q, want %q", gap, tc.want)
			}
		})
	}
}

// 下面两个用例来自第二轮复核补丁（原文件 review912_test.go）。合并进本文件是因为
// `gptrecharge/application` 的 Go 文件预算 total 20 已满（补丁新增文件会撑到 21），
// 架构守卫 TestGoPackagesStayWithinFileBudgets 不允许放宽。断言与用例名保持原样。
func TestReAuditCardMismatch(t *testing.T) {
	_, gap := buildAttribution(&gptdomain.Task{}, gptcontract.ReservedCard{CardKey: "PLUS-test-A"}, "buyer@example.test", gptcontract.Accepted{CardKey: "PLUS-test-B", OrderType: "card_key", PlanType: "plus", Email: "buyer@example.test"})
	if gap == "" {
		t.Error("different accepted card ignored")
	}
}
func TestReAuditResultOrder(t *testing.T) {
	a := gptcontract.Result{UpstreamUUID: "same", Status: "success", PaymentConfirmed: true}
	b := a
	b.Status = "SUCCESS"
	x, c1 := pickConsistentResult([]gptcontract.Result{a, b})
	y, c2 := pickConsistentResult([]gptcontract.Result{b, a})
	if c1 != c2 || (!c1 && x.IsDeliverable() != y.IsDeliverable()) {
		t.Error("delivery depends on response order")
	}
}

// TestBuildAttributionDerivesPlanFromTrustedCardBody 守住套餐缺失时的可信回落：
// 适配器会按订单快照填 PlanCode；缺失时只允许从"已解密 + 指纹已核 + 前缀已核"的卡体
// 推导，认不出保留前缀就冻结，不把上游 plan_type 当唯一事实（缺陷 N04）。
func TestBuildAttributionDerivesPlanFromTrustedCardBody(t *testing.T) {
	if _, gap := buildAttribution(&gptdomain.Task{}, gptcontract.ReservedCard{CardKey: "PRO5-ABC-1"}, "buyer@example.test",
		gptcontract.Accepted{OrderType: "card_key", PlanType: "pro5", CardKey: "PRO5-ABC-1"}); gap != "" {
		t.Fatalf("derived pro5 plan must pass, gap=%q", gap)
	}
	if _, gap := buildAttribution(&gptdomain.Task{}, gptcontract.ReservedCard{CardKey: "UNPREFIXED-1"}, "buyer@example.test",
		gptcontract.Accepted{OrderType: "card_key", PlanType: "pro5", CardKey: "UNPREFIXED-1"}); gap != "local_plan_missing" {
		t.Fatalf("gap=%q, want local_plan_missing", gap)
	}
	if _, gap := buildAttribution(&gptdomain.Task{}, gptcontract.ReservedCard{CardKey: "PRO5-ABC-1"}, "buyer@example.test",
		gptcontract.Accepted{OrderType: "card_key", PlanType: "plus", CardKey: "PRO5-ABC-1"}); gap != "accepted_plan_type_mismatch:plus" {
		t.Fatalf("gap=%q, want plan mismatch against derived plan", gap)
	}
}

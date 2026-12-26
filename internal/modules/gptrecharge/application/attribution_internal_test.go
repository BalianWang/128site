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
			want:     "accepted_order_type_mismatch:unrecognized",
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
			want:     "accepted_plan_type_mismatch:unrecognized",
		},
		{
			name:     "order_type_mismatch_sensitive_text_not_echoed",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "direct 4111-1111 buyer@example.com", PlanType: "plus", CardKey: "PLUS-CDK-1"},
			email:    "buyer@example.com",
			want:     "accepted_order_type_mismatch:unrecognized",
		},
		{
			name:     "plan_type_mismatch_sensitive_text_not_echoed",
			accepted: gptcontract.Accepted{UpstreamUUID: "UP", OrderType: "card_key", PlanType: "pro5 4111-1111 buyer@example.com", CardKey: "PLUS-CDK-1"},
			email:    "buyer@example.com",
			want:     "accepted_plan_type_mismatch:unrecognized",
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
		gptcontract.Accepted{OrderType: "card_key", PlanType: "plus", CardKey: "PRO5-ABC-1"}); gap != "accepted_plan_type_mismatch:unrecognized" {
		t.Fatalf("gap=%q, want plan mismatch against derived plan", gap)
	}
}

// TestReAuditRetryChainIsAResultFact 缺陷 N16 补强：重试链字段（批次号 / 尝试序号）同样是
// 结果事实。同一 UUID 落在两个重试批次（或两种尝试序号）上，说明上游对同一单给出了互相
// 矛盾的重试记录，必须判冲突待核，不能因为其余字段相同就取首条去交付。
func TestReAuditRetryChainIsAResultFact(t *testing.T) {
	base := gptcontract.Result{
		UpstreamUUID:     "same",
		Status:           gptcontract.MerchantStatusSuccess,
		PaymentConfirmed: true,
		CardKey:          "PRO5-AAA-1",
		Email:            "buyer@example.test",
		RetryBatchNo:     "batch-1",
		RetryAttempt:     1,
	}
	otherBatch := base
	otherBatch.RetryBatchNo = "batch-2"
	otherAttempt := base
	otherAttempt.RetryAttempt = 2

	for name, other := range map[string]gptcontract.Result{
		"batch_no_differs":      otherBatch,
		"retry_attempt_differs": otherAttempt,
	} {
		t.Run(name, func(t *testing.T) {
			x, forward := pickConsistentResult([]gptcontract.Result{base, other})
			y, backward := pickConsistentResult([]gptcontract.Result{other, base})
			if !forward || !backward {
				t.Fatalf("retry chain mismatch must be a conflict (forward=%v backward=%v)", forward, backward)
			}
			if x != (gptcontract.Result{}) || y != (gptcontract.Result{}) {
				t.Fatalf("conflict must not pick a winner: %+v %+v", x, y)
			}
		})
	}

	// 完全相同的重试链仍算同一结论，且两种顺序结论一致。
	same := base
	forward, fConflict := pickConsistentResult([]gptcontract.Result{base, same})
	backward, bConflict := pickConsistentResult([]gptcontract.Result{same, base})
	if fConflict || bConflict {
		t.Fatalf("identical retry chain must not conflict (forward=%v backward=%v)", fConflict, bConflict)
	}
	if forward.IsDeliverable() != backward.IsDeliverable() {
		t.Fatalf("delivery depends on order: %v vs %v", forward.IsDeliverable(), backward.IsDeliverable())
	}
}

// TestReAuditResultOrderIsPermutationInvariant 缺陷 N16 验收：同 UUID 多结果的结论必须与
// 到达顺序无关——三条含关键事实差异的回包在**全部排列**下都要判冲突待核，而完全相同的
// 多条在任一顺序下都必须得到同一结论。
func TestReAuditResultOrderIsPermutationInvariant(t *testing.T) {
	successLower := gptcontract.Result{UpstreamUUID: "same", Status: "success", PaymentConfirmed: true}
	successUpper := successLower
	successUpper.Status = "SUCCESS"
	unconfirmed := successLower
	unconfirmed.PaymentConfirmed = false

	group := []gptcontract.Result{successLower, successUpper, unconfirmed}
	perms := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for _, order := range perms {
		input := []gptcontract.Result{group[order[0]], group[order[1]], group[order[2]]}
		if _, conflict := pickConsistentResult(input); !conflict {
			t.Fatalf("permutation %v must be a conflict", order)
		}
	}

	// 空白差异同样不能靠"判重归一 + 派发严格"混过去：两者只要值域不同，结论就又
	// 取决于顺序（正序取到 "success" 会交付，倒序取到 "success " 会转人工）。
	padded := successLower
	padded.Status = "success "
	for _, order := range [][2]int{{0, 1}, {1, 0}} {
		pair := []gptcontract.Result{successLower, padded}
		if _, conflict := pickConsistentResult([]gptcontract.Result{pair[order[0]], pair[order[1]]}); !conflict {
			t.Fatalf("whitespace-padded status in order %v must be a conflict", order)
		}
	}

	identical := []gptcontract.Result{successLower, successLower, successLower}
	for _, order := range perms {
		input := []gptcontract.Result{identical[order[0]], identical[order[1]], identical[order[2]]}
		got, conflict := pickConsistentResult(input)
		if conflict {
			t.Fatalf("identical results in order %v must not conflict", order)
		}
		if got.Status != "success" || !got.IsDeliverable() {
			t.Fatalf("identical results in order %v lost conclusion: %+v", order, got)
		}
	}
}

// TestReAuditStatusCaseIsNotNormalized 缺陷 N16：判重与派发共用同一套**严格**状态语义。
// 大小写不符或未约定状态一律不交付、转人工待核，绝不因归一化而按成功落账。
func TestReAuditStatusCaseIsNotNormalized(t *testing.T) {
	for _, status := range []string{"SUCCESS", "Success", "succeeded", "", "success "} {
		result := gptcontract.Result{Status: status, PaymentConfirmed: true}
		if result.IsDeliverable() {
			t.Fatalf("status %q must not be deliverable", status)
		}
		if !result.NeedsManualReview() {
			t.Fatalf("status %q must go to manual review", status)
		}
	}
	// 只有逐字一致的 "success" + 支付确认才可交付。
	if !(gptcontract.Result{Status: gptcontract.MerchantStatusSuccess, PaymentConfirmed: true}).IsDeliverable() {
		t.Fatal("exact success with confirmed payment must stay deliverable")
	}
}

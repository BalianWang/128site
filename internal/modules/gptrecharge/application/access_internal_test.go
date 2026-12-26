package application

import (
	"reflect"
	"testing"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

func TestAllowedActionsByStatus(t *testing.T) {
	cases := []struct {
		status  gptdomain.Status
		reason  string
		payment string
		want    []string
	}{
		// 待付款单也允许保存找回码（付款前可存码、付款后才可换绑浏览器）。
		{gptdomain.StatusPendingPayment, "", "unpaid", []string{"pay", "issue_recovery_code", "recheck"}},
		// 已付款但任务未推进：不得再给"去支付"，按钮与真实能力一致。
		{gptdomain.StatusPendingPayment, "", "paid", []string{"issue_recovery_code", "recheck"}},
		{gptdomain.StatusAwaitingAuth, "", "", []string{"issue_recovery_code", "preview_grant", "confirm_grant", "change_account", "recheck", "attach_session", "destroy_session"}},
		{gptdomain.StatusQueued, "", "", []string{"recheck"}},
		{gptdomain.StatusSubmitting, "", "", []string{"recheck"}},
		{gptdomain.StatusProcessing, "", "", []string{"recheck"}},
		{gptdomain.StatusVerification, "", "", []string{"recheck"}},
		{gptdomain.StatusManualReview, "", "", []string{"recheck"}},
		{gptdomain.StatusRefundPending, "", "", []string{"recheck"}},
		{gptdomain.StatusSucceeded, "", "", []string{}},
		{gptdomain.StatusClosed, "", "", []string{}},
		// 会话过期类人工复核单：仅可补交恢复。
		{gptdomain.StatusManualReview, gptdomain.FrozenReasonSessionExpired, "", []string{"attach_session"}},
		// 冻结单：除会话过期类外任何状态都不提供动作。
		{gptdomain.StatusAwaitingAuth, "failure_business_rejected", "", []string{}},
		{gptdomain.StatusManualReview, "upstream_unknown", "", []string{}},
		{gptdomain.StatusPendingPayment, "failure_card_unusable", "", []string{}},
	}
	for _, tc := range cases {
		if got := allowedActions(tc.status, tc.reason, tc.payment); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("allowedActions(%s, reason=%q, payment=%q) = %v, want %v", tc.status, tc.reason, tc.payment, got, tc.want)
		}
	}
}

func TestConstructorsRejectNilCoreDependencies(t *testing.T) {
	t.Run("NewService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewService(Options{})
	})
	t.Run("NewAuthorizeService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewAuthorizeService(AuthorizeOptions{Merchant: nil})
	})
	t.Run("NewAuthorizeService nil merchant", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewAuthorizeService(AuthorizeOptions{Store: nil, Merchant: nil})
	})
	t.Run("NewSubmitService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewSubmitService(SubmitOptions{})
	})
	t.Run("NewPollService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewPollService(PollOptions{})
	})
	t.Run("NewReconcileService nil store", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewReconcileService(ReconcileOptions{Coordinator: nil})
	})
	t.Run("NewReconcileService nil coordinator", func(t *testing.T) {
		defer expectPanic(t)
		_ = NewReconcileService(ReconcileOptions{Coordinator: nil})
	})
}

func expectPanic(t *testing.T) {
	t.Helper()
	if r := recover(); r == nil {
		t.Fatal("expected panic on nil core dependency")
	}
}

// TestBuyerPaymentStatusMapping 锁定父单状态 → 买家支付态归一：未知取值一律 unknown，
// 绝不按"非待付款即已付"猜测（缺陷 25）。
func TestBuyerPaymentStatusMapping(t *testing.T) {
	cases := map[string]string{
		"pending_payment":     "unpaid",
		"paid":                "paid",
		"fulfilling":          "paid",
		"partially_delivered": "paid",
		"partially_refunded":  "paid",
		"delivered":           "paid",
		"completed":           "paid",
		"refunded":            "refunded",
		"canceled":            "canceled",
		"":                    "unknown",
		"weird_status":        "unknown",
	}
	for orderStatus, want := range cases {
		if got := buyerPaymentStatus(orderStatus); got != want {
			t.Fatalf("buyerPaymentStatus(%q)=%q, want %q", orderStatus, got, want)
		}
	}
}

// TestBuyerStageMapping 逐个任务态锁定买家阶段：付款后未推进仍算待授权、冻结即人工核查、
// 退款优先于关闭、未知态绝不落到 success。
func TestBuyerStageMapping(t *testing.T) {
	cases := []struct {
		name          string
		status        gptdomain.Status
		frozen        bool
		paymentStatus string
		want          string
	}{
		{"unpaid_pending", gptdomain.StatusPendingPayment, false, "unpaid", "pending_payment"},
		{"paid_pending_shows_awaiting_auth", gptdomain.StatusPendingPayment, false, "paid", "awaiting_auth"},
		{"awaiting_auth", gptdomain.StatusAwaitingAuth, false, "paid", "awaiting_auth"},
		{"queued", gptdomain.StatusQueued, false, "paid", "queued"},
		{"submitting", gptdomain.StatusSubmitting, false, "paid", "submitting"},
		{"processing", gptdomain.StatusProcessing, false, "paid", "processing"},
		{"verification_folds_into_processing", gptdomain.StatusVerification, false, "paid", "processing"},
		{"manual_review", gptdomain.StatusManualReview, false, "paid", "manual_review"},
		{"frozen_queued_is_manual_review", gptdomain.StatusQueued, true, "paid", "manual_review"},
		{"refund_pending", gptdomain.StatusRefundPending, false, "paid", "refund_pending"},
		{"succeeded", gptdomain.StatusSucceeded, false, "paid", "success"},
		{"closed", gptdomain.StatusClosed, false, "unpaid", "closed"},
		{"refunded_beats_closed", gptdomain.StatusClosed, false, "refunded", "refunded"},
		{"unknown_status", gptdomain.Status("weird_status"), false, "paid", "unknown"},
		{"unknown_payment_unknown_status", gptdomain.Status("weird_status"), false, "unknown", "unknown"},
	}
	for _, tc := range cases {
		if got := buyerStage(tc.status, tc.frozen, tc.paymentStatus); got != tc.want {
			t.Fatalf("%s: buyerStage(%q,%v,%q)=%q, want %q", tc.name, tc.status, tc.frozen, tc.paymentStatus, got, tc.want)
		}
	}
}

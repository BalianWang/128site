package domain

import "testing"

// TestTerminalReviewStatusesSingleSource 终态集合只在 domain 单点定义；应用层与仓储层
// 共用 IsTerminalReview，断言口径固定为 succeeded / closed，防止两处各自复制漂移。
func TestTerminalReviewStatusesSingleSource(t *testing.T) {
	want := map[Status]bool{StatusSucceeded: true, StatusClosed: true}
	if len(TerminalReviewStatuses) != len(want) {
		t.Fatalf("terminal set size %d, want %d", len(TerminalReviewStatuses), len(want))
	}
	for _, s := range TerminalReviewStatuses {
		if !want[s] {
			t.Errorf("unexpected terminal status %s", s)
		}
		if !IsTerminalReview(s) {
			t.Errorf("IsTerminalReview(%s)=false, want true", s)
		}
	}
	for _, s := range []Status{
		StatusPendingPayment, StatusAwaitingAuth, StatusQueued, StatusSubmitting,
		StatusProcessing, StatusVerification, StatusManualReview, StatusRefundPending,
	} {
		if IsTerminalReview(s) {
			t.Errorf("IsTerminalReview(%s)=true, want false", s)
		}
	}
}

// TestRefundEligibleDerivedFromTransitionTable 可退款状态集合唯一由迁移表派生：
// 存在指向 refund_pending 的出边才算可退款；防止应用层另维护一份状态串造成双写漂移。
func TestRefundEligibleDerivedFromTransitionTable(t *testing.T) {
	eligible := map[Status]bool{}
	for _, s := range RefundEligibleStatuses() {
		eligible[s] = true
	}

	for from, next := range transitions {
		_, hasEdge := next[StatusRefundPending]
		if hasEdge != eligible[from] {
			t.Errorf("transition-derived eligibility mismatch for %s: edge=%v list=%v", from, hasEdge, eligible[from])
		}
		if hasEdge != CanRequestRefund(from) {
			t.Errorf("CanRequestRefund(%s)=%v, want %v", from, CanRequestRefund(from), hasEdge)
		}
	}

	// 固定口径断言：可退款集合不随实现漂移。
	for _, s := range []Status{StatusAwaitingAuth, StatusQueued, StatusManualReview} {
		if !eligible[s] || !CanRequestRefund(s) {
			t.Errorf("status %s must be refund eligible", s)
		}
	}
	for _, s := range []Status{
		StatusPendingPayment, StatusSubmitting, StatusProcessing, StatusVerification,
		StatusRefundPending, StatusSucceeded, StatusClosed,
	} {
		if eligible[s] || CanRequestRefund(s) {
			t.Errorf("status %s must not be refund eligible", s)
		}
	}
}

// TestPendingPaymentQueuedEdgeIsSoleNewTransition 付款确认后只新增
// pending_payment → queued 一条边；processing / refund_pending / succeeded 等
// 旁路一律不允许，且 pending_payment 的退款资格派生不因这条新边变化。
func TestPendingPaymentQueuedEdgeIsSoleNewTransition(t *testing.T) {
	if !CanTransition(StatusPendingPayment, StatusQueued) {
		t.Error("pending_payment -> queued must be allowed")
	}
	for _, blocked := range []Status{
		StatusProcessing, StatusRefundPending, StatusSucceeded,
		StatusManualReview, StatusSubmitting, StatusVerification,
	} {
		if CanTransition(StatusPendingPayment, blocked) {
			t.Errorf("pending_payment -> %s must be rejected", blocked)
		}
	}
	// 新边目标不是 refund_pending：pending_payment 仍不可发起退款。
	if CanRequestRefund(StatusPendingPayment) {
		t.Error("pending_payment must stay not refund eligible")
	}
}

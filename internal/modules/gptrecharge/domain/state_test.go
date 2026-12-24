package domain

import "testing"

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

package application

import (
	c "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	g "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"testing"
)

func TestReAuditCardMismatch(t *testing.T) {
	_, gap := buildAttribution(&g.Task{}, c.ReservedCard{CardKey: "PLUS-test-A"}, "buyer@example.test", c.Accepted{CardKey: "PLUS-test-B", OrderType: "card_key", PlanType: "plus", Email: "buyer@example.test"})
	if gap == "" {
		t.Error("different accepted card ignored")
	}
}
func TestReAuditResultOrder(t *testing.T) {
	a := c.Result{UpstreamUUID: "same", Status: "success", PaymentConfirmed: true}
	b := a
	b.Status = "SUCCESS"
	x, c1 := pickConsistentResult([]c.Result{a, b})
	y, c2 := pickConsistentResult([]c.Result{b, a})
	if c1 != c2 || (!c1 && x.IsDeliverable() != y.IsDeliverable()) {
		t.Error("delivery depends on response order")
	}
}

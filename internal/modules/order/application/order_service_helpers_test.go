package application

import (
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	coupondomain "github.com/dujiao-next/internal/modules/coupon/domain"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/jsonmap"

	"github.com/shopspring/decimal"
)

func TestResolveAdminOrderSKUFilter(t *testing.T) {
	tests := []struct {
		name        string
		skuCode     string
		planType    string
		wantSKUCode string
		wantOK      bool
	}{
		{name: "both empty means no SKU filter", wantSKUCode: "", wantOK: true},
		{name: "explicit sku is trimmed and wins", skuCode: " MOCK001 ", planType: "plus", wantSKUCode: gptcontract.TestSKUCode, wantOK: true},
		{name: "explicit lowercase sku is normalized", skuCode: " plus ", planType: "", wantSKUCode: "PLUS", wantOK: true},
		{name: "plan mock001 maps to test sku", planType: " mock001 ", wantSKUCode: gptcontract.TestSKUCode, wantOK: true},
		{name: "real plan maps to real sku", planType: "pro5", wantSKUCode: "PRO5", wantOK: true},
		{name: "unknown plan yields no match", planType: "not-a-plan", wantSKUCode: "", wantOK: false},
		{name: "explicit sku bypasses invalid plan", skuCode: "PLUS", planType: "unknown", wantSKUCode: "PLUS", wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotSKU, gotOK := resolveAdminOrderSKUFilter(tc.skuCode, tc.planType)
			if gotOK != tc.wantOK || gotSKU != tc.wantSKUCode {
				t.Fatalf("resolve = (%q, %v), want (%q, %v)", gotSKU, gotOK, tc.wantSKUCode, tc.wantOK)
			}
		})
	}
}

func TestMergeCreateOrderItems(t *testing.T) {
	items := []CreateOrderItem{
		{ProductID: 1, SKUID: 10, Quantity: 1, FulfillmentType: "auto"},
		{ProductID: 1, SKUID: 10, Quantity: 2, FulfillmentType: "auto"},
		{ProductID: 1, SKUID: 11, Quantity: 1, FulfillmentType: "auto"},
		{ProductID: 2, SKUID: 20, Quantity: 1, FulfillmentType: ""},
	}
	merged, err := mergeCreateOrderItems(items)
	if err != nil {
		t.Fatalf("mergeCreateOrderItems error: %v", err)
	}
	if len(merged) != 3 {
		t.Fatalf("expected 3 items, got %d", len(merged))
	}
	if merged[0].ProductID != 1 || merged[0].SKUID != 10 || merged[0].Quantity != 3 {
		t.Fatalf("unexpected merged item: %+v", merged[0])
	}
	if merged[0].FulfillmentType != "" {
		t.Fatalf("expected empty fulfillment type, got: %s", merged[0].FulfillmentType)
	}
}

func TestMergeCreateOrderItemsConflict(t *testing.T) {
	items := []CreateOrderItem{
		{ProductID: 1, SKUID: 10, Quantity: 1, FulfillmentType: "auto"},
		{ProductID: 1, SKUID: 11, Quantity: 1, FulfillmentType: "manual"},
	}
	merged, err := mergeCreateOrderItems(items)
	if err != nil {
		t.Fatalf("expected no error for conflicting fulfillment type input, got: %v", err)
	}
	if len(merged) != 2 {
		t.Fatalf("unexpected merged result: %+v", merged)
	}
}

func TestApplyCouponDiscountToItems(t *testing.T) {
	plans := []childOrderPlan{
		{Item: orderdomain.OrderItem{ProductID: 1}, TotalAmount: decimal.NewFromInt(100)},
		{Item: orderdomain.OrderItem{ProductID: 2}, TotalAmount: decimal.NewFromInt(50)},
		{Item: orderdomain.OrderItem{ProductID: 3}, TotalAmount: decimal.NewFromInt(50)},
	}
	coupon := &coupondomain.Coupon{
		ScopeType:   constants.ScopeTypeProduct,
		ScopeRefIDs: "[1,2]",
	}
	if err := applyCouponDiscountToItems(plans, coupon, decimal.NewFromInt(30)); err != nil {
		t.Fatalf("applyCouponDiscountToItems error: %v", err)
	}
	if !plans[0].CouponDiscount.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("expected 20, got %s", plans[0].CouponDiscount.String())
	}
	if !plans[1].CouponDiscount.Equal(decimal.NewFromInt(10)) {
		t.Fatalf("expected 10, got %s", plans[1].CouponDiscount.String())
	}
	if !plans[2].CouponDiscount.Equal(decimal.Zero) {
		t.Fatalf("expected 0, got %s", plans[2].CouponDiscount.String())
	}

	// 限定了规格时，分摊必须和优惠总额算的是同一批订单项：
	// 未勾选规格的订单项不能分到任何优惠。
	skuPlans := []childOrderPlan{
		{Item: orderdomain.OrderItem{ProductID: 1, SKUID: 1}, TotalAmount: decimal.NewFromInt(80)},
		{Item: orderdomain.OrderItem{ProductID: 1, SKUID: 2}, TotalAmount: decimal.NewFromInt(40)},
	}
	skuCoupon := &coupondomain.Coupon{
		ScopeType:   constants.ScopeTypeProduct,
		ScopeRefIDs: "[1]",
		ScopeSKUIDs: "[2]",
	}
	if err := applyCouponDiscountToItems(skuPlans, skuCoupon, decimal.NewFromInt(20)); err != nil {
		t.Fatalf("applyCouponDiscountToItems with sku scope error: %v", err)
	}
	if !skuPlans[0].CouponDiscount.Equal(decimal.Zero) {
		t.Fatalf("expected sku 1 discount 0, got %s", skuPlans[0].CouponDiscount.String())
	}
	if !skuPlans[1].CouponDiscount.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("expected sku 2 discount 20, got %s", skuPlans[1].CouponDiscount.String())
	}
}

func TestResolveManualFormSubmissionPreferOrderItemKey(t *testing.T) {
	data := map[string]jsonmap.JSON{
		"1":    {"legacy": "legacy"},
		"1:10": {"current": "current"},
	}
	got := resolveManualFormSubmission(data, 1, 10)
	if got["current"] != "current" {
		t.Fatalf("expected order item key value, got: %+v", got)
	}
}

func TestResolveManualFormSubmissionFallbackLegacyProductKey(t *testing.T) {
	data := map[string]jsonmap.JSON{
		"1": {"legacy": "legacy"},
	}
	got := resolveManualFormSubmission(data, 1, 99)
	if got["legacy"] != "legacy" {
		t.Fatalf("expected legacy product key value, got: %+v", got)
	}
}

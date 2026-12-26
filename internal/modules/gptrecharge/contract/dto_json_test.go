package contract

import (
	"encoding/json"
	"testing"
	"time"
)

func TestSafeSummaryJSONTags(t *testing.T) {
	expires := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	s := SafeSummary{
		OrderNo:        "DJ20261225120000000001",
		SKUCode:        "PLUS-1",
		Amount:         "9.90",
		Currency:       "CNY",
		Stage:          "awaiting_auth",
		PaymentStatus:  "paid",
		ExpiresAt:      &expires,
		AllowedActions: []string{"recheck"},
		ContactMasked:  "b***@example.com",
		TargetMasked:   "a***",
	}
	out, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"order_no", "sku_code", "amount", "currency", "stage", "payment_status", "expires_at", "allowed_actions", "contact_masked", "target_masked"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("missing snake_case key %s in %s", key, out)
		}
	}
	for _, pascal := range []string{"OrderNo", "SKUCode", "AllowedActions", "ContactMasked", "TargetMasked"} {
		if _, ok := m[pascal]; ok {
			t.Fatalf("PascalCase key %s leaked in %s", pascal, out)
		}
	}
	if m["order_no"] != "DJ20261225120000000001" || m["amount"] != "9.90" {
		t.Fatalf("values wrong: %s", out)
	}
	// 阶段与支付态必须分开表达：父单原始状态不得再以 status 字段出现（缺陷 25）。
	if m["stage"] != "awaiting_auth" || m["payment_status"] != "paid" {
		t.Fatalf("stage/payment_status wrong: %s", out)
	}
	if _, ok := m["status"]; ok {
		t.Fatalf("legacy status key must be gone: %s", out)
	}
}

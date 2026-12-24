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
		Status:         "awaiting_auth",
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
	for _, key := range []string{"order_no", "sku_code", "amount", "currency", "status", "expires_at", "allowed_actions", "contact_masked", "target_masked"} {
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
}

func TestChallengeJSONTags(t *testing.T) {
	expires := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	c := Challenge{ID: "ch-1", OrderID: 1002, AccessVersion: 1, AttemptNo: 2, ExpiresAt: expires}
	out, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"challenge_id", "order_id", "access_version", "attempt_no", "expires_at"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("missing key %s in %s", key, out)
		}
	}
	if m["challenge_id"] != "ch-1" || m["access_version"].(float64) != 1 {
		t.Fatalf("values wrong: %s", out)
	}
}

func TestMaskedTargetJSONOmitsDigest(t *testing.T) {
	masked := MaskedTarget{Email: "b***@example.com", AccountID: "acct-1", Digest: "sealed-target-digest"}
	out, err := json.Marshal(masked)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := m["email_masked"]; !ok {
		t.Fatalf("missing email_masked in %s", out)
	}
	if _, ok := m["account_masked"]; !ok {
		t.Fatalf("missing account_masked in %s", out)
	}
	if _, ok := m["digest"]; ok {
		t.Fatalf("digest must never be serialized: %s", out)
	}
	if m["email_masked"] != "b***@example.com" {
		t.Fatalf("email masked value wrong: %s", out)
	}
}

package money

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/shopspring/decimal"
)

func TestFromDecimalRoundsToTwoPlaces(t *testing.T) {
	amount := FromDecimal(decimal.RequireFromString("12.345"))
	if got := amount.String(); got != "12.35" {
		t.Fatalf("String() = %q, want 12.35", got)
	}
}

func TestAmountJSONContract(t *testing.T) {
	amount := FromDecimal(decimal.RequireFromString("7.1"))
	encoded, err := json.Marshal(amount)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(encoded) != `"7.10"` {
		t.Fatalf("marshal = %s, want quoted fixed precision", encoded)
	}

	for _, input := range []string{`"9.876"`, `9.876`} {
		var decoded Amount
		if err := json.Unmarshal([]byte(input), &decoded); err != nil {
			t.Fatalf("unmarshal %s: %v", input, err)
		}
		if got := decoded.String(); got != "9.88" {
			t.Fatalf("unmarshal %s = %q, want 9.88", input, got)
		}
	}
}

func TestAmountDatabaseValueAndScanRoundTrip(t *testing.T) {
	amount := FromDecimal(decimal.RequireFromString("123.456"))
	value, err := amount.Value()
	if err != nil {
		t.Fatalf("value: %v", err)
	}
	var decoded Amount
	if err := decoded.Scan(value); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if decoded.String() != "123.46" {
		t.Fatalf("round trip = %q, want 123.46", decoded.String())
	}
}

// TestParseFixed2 锁定全站金额入参口径：只接受非负定点文本、最多两位小数；
// 指数写法、千分位、负数、三位小数一律拒绝，不做静默四舍五入或截断。
func TestParseFixed2(t *testing.T) {
	cases := []struct {
		raw       string
		want      string
		wantValid bool
	}{
		{"100", "100.00", true},
		{"100.5", "100.50", true},
		{"100.50", "100.50", true},
		{" 100.50 ", "100.50", true},
		{"0.01", "0.01", true},
		{"0", "0.00", true},
		{"", "", false},
		{"   ", "", false},
		{"1e2", "", false},
		{"1E2", "", false},
		{"100.001", "", false},
		{"-100.00", "", false},
		{"+100.00", "", false},
		{"1,000.00", "", false},
		{"100.", "", false},
		{".5", "", false},
		{"abc", "", false},
		{"0x10", "", false},
		{"NaN", "", false},
	}
	for _, tc := range cases {
		got, err := ParseFixed2(tc.raw)
		if tc.wantValid {
			if err != nil {
				t.Fatalf("ParseFixed2(%q) unexpected error: %v", tc.raw, err)
			}
			if got.StringFixed(2) != tc.want {
				t.Fatalf("ParseFixed2(%q)=%s, want %s", tc.raw, got.StringFixed(2), tc.want)
			}
		} else {
			if !errors.Is(err, ErrAmountFormat) {
				t.Fatalf("ParseFixed2(%q) err=%v, want ErrAmountFormat", tc.raw, err)
			}
		}
		if IsValidFixed2(tc.raw) != tc.wantValid {
			t.Fatalf("IsValidFixed2(%q)=%v, want %v", tc.raw, !tc.wantValid, tc.wantValid)
		}
	}
}

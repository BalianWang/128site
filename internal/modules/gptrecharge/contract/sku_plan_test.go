package contract

import "testing"

// TestMatchSKUPlan 锁定套餐编码 ↔ 卡密前缀的固定映射（§16.1 唯一口径）：
// plus↔PLUS-、pro5↔PRO5-、pro20↔PRO20-、pro50↔PRO50-。归一化复用既有
// NormalizeSKUCode / PlanCodeFromCardKey 口径，不在契约层自造第二套归一化。
func TestMatchSKUPlan(t *testing.T) {
	cases := []struct {
		name     string
		skuCode  string
		cardKey  string
		wantPlan string
		wantOK   bool
	}{
		{"plus", "PLUS", "PLUS-ABC-123", "plus", true},
		{"pro5", "PRO5", "PRO5-DEF-456", "pro5", true},
		{"pro20", "PRO20", "PRO20-GHI-789", "pro20", true},
		{"pro50", "PRO50", "PRO50-JKL-012", "pro50", true},
		// 编码侧大小写与前后空白归一化（NormalizeSKUCode 口径）。
		{"sku_code_lowercase_trim", "  pro20 ", "PRO20-GHI-789", "pro20", true},
		// 卡密侧前后空白归一化（PlanCodeFromCardKey 口径）。
		{"card_key_trimmed", "PLUS", "  PLUS-ABC-123 ", "plus", true},
		// 交叉组合必须 false。
		{"cross_pro20_plus_card", "PRO20", "PLUS-ABC-123", "", false},
		{"cross_plus_pro5_card", "PLUS", "PRO5-DEF-456", "", false},
		{"cross_pro50_pro20_card", "PRO50", "PRO20-GHI-789", "", false},
		// 卡密无前缀 / 前缀不可识别。
		{"unknown_card_prefix", "PLUS", "OTHER-123", "", false},
		{"empty_card_key", "PLUS", "", "", false},
		// 编码不在首发集合。
		{"unknown_sku_code", "FOO", "PLUS-ABC-123", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, ok := MatchSKUPlan(tc.skuCode, tc.cardKey)
			if ok != tc.wantOK {
				t.Fatalf("MatchSKUPlan(%q, %q) ok=%v, want %v", tc.skuCode, tc.cardKey, ok, tc.wantOK)
			}
			if plan != tc.wantPlan {
				t.Fatalf("MatchSKUPlan(%q, %q) plan=%q, want %q", tc.skuCode, tc.cardKey, plan, tc.wantPlan)
			}
		})
	}
}

// TestPlanCodeFromSKU 锁定套餐编码到上游 planType 的元数据映射：不读卡密，
// 只按归一化后的套餐编码解析归属套餐码。
func TestPlanCodeFromSKU(t *testing.T) {
	want := map[string]string{
		"PLUS":  "plus",
		"PRO5":  "pro5",
		"PRO20": "pro20",
		"PRO50": "pro50",
	}
	for code, plan := range want {
		t.Run(code, func(t *testing.T) {
			got, ok := PlanCodeFromSKU(code)
			if !ok || got != plan {
				t.Fatalf("PlanCodeFromSKU(%q) = (%q, %v), want (%q, true)", code, got, ok, plan)
			}
		})
	}

	t.Run("normalizes_case_and_space", func(t *testing.T) {
		got, ok := PlanCodeFromSKU("  pro20 ")
		if !ok || got != "pro20" {
			t.Fatalf("PlanCodeFromSKU(\"  pro20 \") = (%q, %v), want (pro20, true)", got, ok)
		}
	})

	for _, raw := range []string{"", "FOO"} {
		if plan, ok := PlanCodeFromSKU(raw); ok {
			t.Fatalf("PlanCodeFromSKU(%q) = (%q, true), want false", raw, plan)
		}
	}
}

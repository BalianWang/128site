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

// TestMock001InternalTestSKUContract 锁定内部测试 SKU MOCK001 的元数据口径：
// 归一化、plan 映射、卡前缀反查、plan→SKU 反向映射与公开可见性谓词。
// 真实四档（PLUS/PRO5/PRO20/PRO50）的既有映射由上面的用例继续锁定，本用例只做追加。
func TestMock001InternalTestSKUContract(t *testing.T) {
	t.Run("normalize_and_plan", func(t *testing.T) {
		code, ok := NormalizeSKUCode("  mock001 ")
		if !ok || code != TestSKUCode {
			t.Fatalf("NormalizeSKUCode(\"  mock001 \") = (%q, %v), want (%q, true)", code, ok, TestSKUCode)
		}
		plan, ok := PlanCodeFromSKU("MOCK001")
		if !ok || plan != TestPlanCode {
			t.Fatalf("PlanCodeFromSKU(MOCK001) = (%q, %v), want (%q, true)", plan, ok, TestPlanCode)
		}
	})

	t.Run("card_prefix", func(t *testing.T) {
		plan := PlanCodeFromCardKey("  MOCK001-TEST-CARD ")
		if plan != TestPlanCode {
			t.Fatalf("PlanCodeFromCardKey(MOCK001-*) = %q, want %q", plan, TestPlanCode)
		}
		// 非保留前缀仍返回空串，测试卡不能误判为真实套餐。
		if got := PlanCodeFromCardKey("OTHER-123"); got != "" {
			t.Fatalf("PlanCodeFromCardKey(OTHER-123) = %q, want empty", got)
		}
	})

	t.Run("reverse_plan_code", func(t *testing.T) {
		for plan, wantSKU := range map[string]string{
			"mock001": "MOCK001",
			"MOCK001": "MOCK001", // 输入大小写不敏感
			"plus":    "PLUS",
			"pro5":    "PRO5",
			"pro20":   "PRO20",
			"pro50":   "PRO50",
			"  pro20": "PRO20",
		} {
			sku, ok := SKUCodeForPlan(plan)
			if !ok || sku != wantSKU {
				t.Fatalf("SKUCodeForPlan(%q) = (%q, %v), want (%q, true)", plan, sku, ok, wantSKU)
			}
		}
		for _, plan := range []string{"", "unknown", "mock"} {
			if sku, ok := SKUCodeForPlan(plan); ok || sku != "" {
				t.Fatalf("SKUCodeForPlan(%q) = (%q, %v), want (\"\", false)", plan, sku, ok)
			}
		}
	})

	t.Run("internal_and_public_visibility", func(t *testing.T) {
		internal := []string{"MOCK001", " mock001 "}
		for _, raw := range internal {
			if !IsInternalTestSKU(raw) {
				t.Fatalf("IsInternalTestSKU(%q) = false, want true", raw)
			}
			if IsPublicVisibleSKU(raw) {
				t.Fatalf("IsPublicVisibleSKU(%q) = true, want false (内部测试 SKU 不得公开)", raw)
			}
		}

		public := []string{"PLUS", "pro5", "PRO20", " PRO50 "}
		for _, raw := range public {
			if IsInternalTestSKU(raw) {
				t.Fatalf("IsInternalTestSKU(%q) = true, want false", raw)
			}
			if !IsPublicVisibleSKU(raw) {
				t.Fatalf("IsPublicVisibleSKU(%q) = false, want true (真实四档保持公开)", raw)
			}
		}

		// Task 8：IsPublicVisibleSKU 是跨模块（含通用商品）的“内部测试编码”排除谓词，
		// 只识别 MOCK001；未知/空编码不是测试 SKU，不得由该谓词隐藏。充值套餐合法性
		// 仍由 NormalizeSKUCode 白名单在充值目录/写入侧单独保证。
		for _, raw := range []string{"", "FOO", " MOCK "} {
			if IsInternalTestSKU(raw) {
				t.Fatalf("IsInternalTestSKU(%q) = true, want false", raw)
			}
			if !IsPublicVisibleSKU(raw) {
				t.Fatalf("IsPublicVisibleSKU(%q) = false, want true (非测试编码不由测试谓词隐藏)", raw)
			}
			if _, ok := NormalizeSKUCode(raw); ok {
				t.Fatalf("NormalizeSKUCode(%q) unexpectedly ok; 充值白名单应拒绝未知套餐", raw)
			}
		}
	})
}

package recharge

import (
	"testing"

	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
)

// TestMock001Prefixes 锁定内部测试 SKU 的卡密前缀口径：
// 前缀映射与保留前缀列表都必须包含 MOCK001-，真实四档前缀保持不变。
func TestMock001Prefixes(t *testing.T) {
	cases := []struct {
		code   string
		prefix string
	}{
		{"MOCK001", "MOCK001-"},
		{" mock001 ", "MOCK001-"}, // 编码侧大小写与空白归一化
		{"PLUS", "PLUS-"},
		{"PRO5", "PRO5-"},
		{"PRO20", "PRO20-"},
		{"PRO50", "PRO50-"},
	}
	for _, tc := range cases {
		prefix, ok := PrefixForCode(tc.code)
		if !ok || prefix != tc.prefix {
			t.Fatalf("PrefixForCode(%q) = (%q, %v), want (%q, true)", tc.code, prefix, ok, tc.prefix)
		}
	}

	if prefix, ok := PrefixForCode("UNKNOWN"); ok || prefix != "" {
		t.Fatalf("PrefixForCode(UNKNOWN) = (%q, true), want (\"\", false)", prefix)
	}

	reserved := []string{
		"MOCK001-TEST-CARD-0001",
		"PLUS-ABC-123",
		"PRO5-DEF-456",
		"PRO20-GHI-789",
		"PRO50-JKL-012",
	}
	for _, plain := range reserved {
		got, ok := ReservedPrefix(plain)
		if !ok {
			t.Fatalf("ReservedPrefix(%q) = false, want true", plain)
		}
		if got == "" {
			t.Fatalf("ReservedPrefix(%q) returned empty prefix", plain)
		}
	}

	if prefix, ok := ReservedPrefix("OTHER-123"); ok || prefix != "" {
		t.Fatalf("ReservedPrefix(OTHER-123) = (%q, true), want (\"\", false)", prefix)
	}
}

// TestValidateMock001Card 验证 MOCK001 码体在启用的测试商品 SKU 下可通过前缀与归属校验，
// 前缀不匹配时仍被拒绝；真实四档的校验行为不因此改变（由既有集成测试覆盖）。
func TestValidateMock001Card(t *testing.T) {
	policy := NewPolicy(
		"validate-encrypt-key-0123456789",
		"validate-fingerprint-key-0123456789",
		"v1",
	)
	sku := productdomain.ProductSKU{
		ID:        101,
		ProductID: 10,
		IsActive:  true,
		SKUCode:   "MOCK001",
	}

	normalized, err := policy.Validate(10, sku, "  MOCK001-TEST-CARD-0001  ")
	if err != nil {
		t.Fatalf("Validate(MOCK001 valid prefix) unexpected error: %v", err)
	}
	if normalized != "MOCK001-TEST-CARD-0001" {
		t.Fatalf("Validate normalized = %q, want trimmed code", normalized)
	}

	if _, err := policy.Validate(10, sku, "PLUS-REAL-PREFIX"); err != ErrPrefixMismatch {
		t.Fatalf("Validate(wrong prefix) error = %v, want ErrPrefixMismatch", err)
	}

	inactive := sku
	inactive.IsActive = false
	if _, err := policy.Validate(10, inactive, "MOCK001-TEST-CARD-0002"); err != ErrSKUInactive {
		t.Fatalf("Validate(inactive) error = %v, want ErrSKUInactive", err)
	}

	// 归属商品不匹配或 SKU 主键缺失都必须拒绝（既有跨商品隔离语义）。
	if _, err := policy.Validate(11, sku, "MOCK001-TEST-CARD-0003"); err != ErrSKUProductMismatch {
		t.Fatalf("Validate(product mismatch) error = %v, want ErrSKUProductMismatch", err)
	}
	zeroID := sku
	zeroID.ID = 0
	if _, err := policy.Validate(10, zeroID, "MOCK001-TEST-CARD-0004"); err != ErrSKUProductMismatch {
		t.Fatalf("Validate(zero sku id) error = %v, want ErrSKUProductMismatch", err)
	}

	if _, err := policy.Validate(10, sku, "   "); err != ErrInvalidSecret {
		t.Fatalf("Validate(blank card) error = %v, want ErrInvalidSecret", err)
	}

	unknownSKU := sku
	unknownSKU.SKUCode = "UNKNOWN"
	if _, err := policy.Validate(10, unknownSKU, "MOCK001-TEST-CARD-0005"); err != ErrSKUCodeUnsupported {
		t.Fatalf("Validate(unknown sku code) error = %v, want ErrSKUCodeUnsupported", err)
	}
}

// TestPolicyCryptoRoundTripAndFingerprint 覆盖同文件的加解密与指纹口径：
// 密文可由同一策略解开，指纹确定性且随密钥轮换变化；缺省版本标签为 v1。
func TestPolicyCryptoRoundTripAndFingerprint(t *testing.T) {
	policy := NewPolicy(
		"encrypt-secret-0123456789abcdef",
		"fingerprint-secret-0123456789abc",
		"",
	)
	if got := policy.KeyVersion(); got != "v1" {
		t.Fatalf("KeyVersion() = %q, want default v1", got)
	}

	plain := "MOCK001-TEST-CARD-0006"
	sealed, err := policy.Seal(plain)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	if sealed == plain || sealed == "" {
		t.Fatalf("Seal produced invalid ciphertext: %q", sealed)
	}
	opened, err := policy.Open(sealed)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if opened != plain {
		t.Fatalf("Open round trip = %q, want %q", opened, plain)
	}

	fp1 := policy.Fingerprint(plain)
	fp2 := policy.Fingerprint(plain)
	if fp1 == "" || fp1 != fp2 {
		t.Fatalf("Fingerprint not deterministic: %q vs %q", fp1, fp2)
	}
	other := NewPolicy(
		"encrypt-secret-0123456789abcdef",
		"different-fingerprint-key-0000000",
		"v2",
	)
	if other.KeyVersion() != "v2" {
		t.Fatalf("KeyVersion() = %q, want v2", other.KeyVersion())
	}
	if other.Fingerprint(plain) == fp1 {
		t.Fatal("fingerprint must change when fingerprint key rotates")
	}
}

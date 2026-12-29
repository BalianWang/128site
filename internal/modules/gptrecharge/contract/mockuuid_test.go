package contract

import "testing"

func TestIsMockOrderUUID(t *testing.T) {
	valid := MockOrderUUIDPrefix + "0123456789ab"
	if !IsMockOrderUUID(valid) {
		t.Fatalf("expected valid retained mock UUID: %q", valid)
	}
	if !IsMockOrderUUID("  " + valid + "  ") {
		t.Fatal("whitespace-padded UUID should be trimmed before recognition")
	}

	invalid := []string{
		"",
		"   ",
		"not-a-uuid",
		"11111111-1111-4111-8111-000000000001",
		MockOrderUUIDPrefix + "ABCDEF012345",   // 大写 hex：保留生成格式为小写
		MockOrderUUIDPrefix + "xyz123456789",   // 含非 hex 字符
		MockOrderUUIDPrefix + "0123456789a",    // 仅 11 位
		MockOrderUUIDPrefix + "0123456789abc",  // 13 位
		"00000000-0000-4000-8001-0123456789ab", // 变体位不同
	}
	for _, id := range invalid {
		if IsMockOrderUUID(id) {
			t.Fatalf("unexpected recognition of invalid mock UUID %q", id)
		}
	}
}

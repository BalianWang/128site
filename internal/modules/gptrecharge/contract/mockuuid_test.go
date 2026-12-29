package contract

import "testing"

func TestIsMockOrderUUID(t *testing.T) {
	trueCases := []string{
		MockOrderUUIDPrefix + "0123456789ab",          // 标准生成格式（12 位小写 hex）
		MockOrderUUIDPrefix + "ABCDEF012345",          // 大写 hex 仍按前缀归属 mock
		MockOrderUUIDPrefix + "0123456789a",           // 长度不足：前缀路由不依赖后缀长度
		MockOrderUUIDPrefix + "0123456789abc",         // 长度超出
		MockOrderUUIDPrefix + "xyz123456789",          // 含非 hex 字符
		MockOrderUUIDPrefix,                           // 仅保留前缀、后缀为空的极端值
		"  " + MockOrderUUIDPrefix + "0123456789ab  ", // 首尾空白先裁剪
	}
	for _, id := range trueCases {
		if !IsMockOrderUUID(id) {
			t.Errorf("expected prefix-based mock recognition for %q", id)
		}
	}

	falseCases := []string{
		"",
		"   ",
		"not-a-uuid",
		"11111111-1111-4111-8111-000000000001", // 真实 v4 UUID
		"00000000-0000-4000-8001-0123456789ab", // 变体位不同（8001），不匹配保留前缀
	}
	for _, id := range falseCases {
		if IsMockOrderUUID(id) {
			t.Errorf("expected non-mock for %q", id)
		}
	}
}

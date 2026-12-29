package contract

import "strings"

// MockOrderUUIDPrefix 是内部测试 SKU（MOCK001）模拟商户订单号的固定保留前缀。
// 模拟订单号完整形态为：
//
//	00000000-0000-4000-8000-<12 位小写 hex>
//
// 路由只把该前缀作为纵深防御的分流依据；管理筛选与清理仍以订单项 SKU 快照 /
// plan 为准，UUID 前缀不是唯一识别口径（见设计文档 §4.4）。
const MockOrderUUIDPrefix = "00000000-0000-4000-8000-"

// mockOrderUUIDHexSuffixLen 是前缀之后的固定小写 hex 位数（12 位）。
const mockOrderUUIDHexSuffixLen = 12

// IsMockOrderUUID 判断订单号是否为合法的保留模拟 UUID 文本：
// 去首尾空白后长度恰为前缀 + 12 位，前缀逐字匹配，且后缀全部为小写十六进制。
// 大写 hex、缺/多位、其它变体位均不识别（fail-closed 路由到真实通道或按未知跳过，
// 绝不把异常输入当成 Mock 单）。
func IsMockOrderUUID(id string) bool {
	id = strings.TrimSpace(id)
	if len(id) != len(MockOrderUUIDPrefix)+mockOrderUUIDHexSuffixLen ||
		!strings.HasPrefix(id, MockOrderUUIDPrefix) {
		return false
	}
	suffix := id[len(MockOrderUUIDPrefix):]
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

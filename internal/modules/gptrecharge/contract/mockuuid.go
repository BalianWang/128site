package contract

import "strings"

// MockOrderUUIDPrefix 是内部测试 SKU（MOCK001）模拟商户订单号的固定保留前缀。
// 模拟订单号的生成格式为：
//
//	00000000-0000-4000-8000-<12 位小写 hex>
//
// 其中 MockOrderUUIDHexSuffixLen 是生成格式要求的后缀长度；它描述“新生成的合法文本”，
// 但不是路由识别条件。路由只按保留前缀分区（设计文档 §4.4：Query 按保留 UUID 前缀分批），
// 任何去空白后带该前缀的 ID（包括大写 hex、长度不符或含非 hex 字符的非规范值）都归入 mock
// 通道——mock 未配置时必须整体报错，绝不把带前缀的异常 ID 误发真实上游。
//
// 路由前缀只是纵深防御；管理筛选与清理仍以订单项 SKU 快照 / plan 为准，UUID 前缀不是
// 唯一识别口径（见设计文档 §4.4）。
const (
	MockOrderUUIDPrefix = "00000000-0000-4000-8000-"
	// MockOrderUUIDHexSuffixLen 是 Mock 订单号生成格式中后缀的固定长度（12 位小写 hex）。
	MockOrderUUIDHexSuffixLen = 12
)

// IsMockOrderUUID 按保留前缀识别 Mock 订单号：仅去除首尾空白后做前缀匹配，
// 不校验后缀长度、hex 大小写或字符集。空串、纯空白以及不含该前缀的真实 UUID 返回 false。
func IsMockOrderUUID(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), MockOrderUUIDPrefix)
}

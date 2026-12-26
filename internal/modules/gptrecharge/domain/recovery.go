package domain

import "strings"

// ConsumedRecoveryDigestPrefix 标记"这串找回码已被消费"。
//
// 转移成功时不能把摘要直接清空：那样买家在"响应丢失后重试"时，服务端只剩
// "这台设备 + 这个联系方式"这一条线索，同联系方式名下有多笔单就只能猜，猜错就是
// 把买家带到别人的单上（第三轮复核 R04 / 缺陷 N17 残留）。把原摘要改写为
// 前缀 + 原摘要，既让这串码永久失效（不会再次转移），又留下"这串码把这单交给了
// 这台设备"的确切事实，重试时据此精确回执原单。
const ConsumedRecoveryDigestPrefix = "consumed:"

// ConsumedRecoveryDigest 返回已消费摘要的落库形态。
func ConsumedRecoveryDigest(digest string) string {
	digest = strings.TrimSpace(digest)
	if digest == "" {
		return ""
	}
	return ConsumedRecoveryDigestPrefix + digest
}

// MatchesConsumedRecoveryDigest 判断落库摘要是否正是"这串码已被消费"的记录。
func MatchesConsumedRecoveryDigest(stored, digest string) bool {
	digest = strings.TrimSpace(digest)
	if digest == "" {
		return false
	}
	return strings.TrimSpace(stored) == ConsumedRecoveryDigestPrefix+digest
}

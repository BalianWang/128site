package gormstore

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// 数据库列宽（与 domain/model.go 的 varchar 定义逐字对齐）。
const (
	columnWidthDedupKey    = 128
	columnWidthAuditReason = 64
)

// dedupKeyFor 把事件去重键收敛到 DedupKey varchar(128) 列宽内。
// 超长时不能简单截断前缀：不同后缀的事件会被裁成同一前缀而碰撞。保留前缀便于人读，
// 末尾附加完整原值的 SHA-256 摘要（hex 64 位）承担唯一性，碰撞概率可忽略。
func dedupKeyFor(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) <= columnWidthDedupKey {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	hash := hex.EncodeToString(sum[:])
	prefixWidth := columnWidthDedupKey - len(hash) - 1
	if prefixWidth < 1 {
		prefixWidth = 1
	}
	return raw[:prefixWidth] + "~" + hash
}

// auditReasonFor 把收款行审计原因收敛到 AuditReason varchar(64) 列宽内。
// 该字段仅为展示 / 审计备注，不参与唯一约束或去重，前缀截断即可。
func auditReasonFor(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) <= columnWidthAuditReason {
		return raw
	}
	return raw[:columnWidthAuditReason]
}

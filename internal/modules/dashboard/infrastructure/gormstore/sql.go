package gormstore

import (
	"fmt"
	"github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/persistence/gormutil"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"

	"gorm.io/gorm"
)

// internalTestOrderExistsSQL 返回“指定订单（含充值父子单关联的子单）包含内部
// 测试 SKU 快照”的 EXISTS 谓词。orderIDExpr 为外层订单 ID 表达式（如
// orders.id、payments.order_id、order_refund_records.order_id）。SKU 编码为
// 占位符参数，SQLite/Postgres 均兼容；调用方用返回的 args 绑定常量。
func internalTestOrderExistsSQL(dialect, orderIDExpr string) string {
	extracted := "json_extract(oi.sku_snapshot_json, '$.sku_code')"
	switch dialect {
	case "postgres", "postgresql":
		extracted = "oi.sku_snapshot_json::jsonb->>'sku_code'"
	case "mysql":
		extracted = "JSON_UNQUOTE(JSON_EXTRACT(oi.sku_snapshot_json, '$.sku_code'))"
	}
	// JSON 内编码按 UPPER(TRIM()) 归一，与领域 IsInternalTestSKU 一致，
	// 避免历史小写/带空格快照漏排除。
	skuMatch := gormutil.NormalizedTextExpr(extracted) + " = ?"
	return fmt.Sprintf(
		"EXISTS ("+
			"SELECT 1 FROM order_items oi "+
			"WHERE oi.deleted_at IS NULL AND ("+
			"oi.order_id = %[1]s OR "+
			"oi.order_id IN (SELECT child.id FROM orders child WHERE child.deleted_at IS NULL AND child.parent_id = %[1]s)"+
			") AND %[2]s"+
			")",
		orderIDExpr, skuMatch,
	)
}

// excludeInternalTestOrders 返回 NOT EXISTS 过滤条件与参数；includeTestOrders
// 为 true 时调用方不应追加该条件（显式排查包含测试单）。
func excludeInternalTestOrders(db *gorm.DB, orderIDExpr string) (string, []interface{}) {
	return "NOT " + internalTestOrderExistsSQL(gormutil.DialectName(db), orderIDExpr),
		[]interface{}{gormutil.NormalizedTextValue(contract.TestSKUCode)}
}

func localizedJSONCoalesceExpr(db *gorm.DB, column string) string {
	parts := make([]string, 0, len(constants.SupportedLocales)+1)
	for _, key := range constants.SupportedLocales {
		switch gormutil.DialectName(db) {
		case "postgres", "postgresql":
			parts = append(parts, fmt.Sprintf("(%s::jsonb ->> '%s')", column, key))
		default:
			parts = append(parts, fmt.Sprintf("json_extract(%s, '$.\"%s\"')", column, key))
		}
	}
	parts = append(parts, "''")
	return fmt.Sprintf("COALESCE(%s)", strings.Join(parts, ", "))
}

func dateGroupExpr(db *gorm.DB, column string, loc *time.Location, refTime time.Time) string {
	if loc == nil {
		loc = time.UTC
	}
	switch gormutil.DialectName(db) {
	case "postgres", "postgresql":
		zoneName := loc.String()
		if zoneName == "" || zoneName == "Local" {
			zoneName = "UTC"
		}
		return fmt.Sprintf("TO_CHAR(%s AT TIME ZONE '%s', 'YYYY-MM-DD')", column, zoneName)
	default:
		_, offset := refTime.In(loc).Zone()
		sign := "+"
		if offset < 0 {
			sign = "-"
			offset = -offset
		}
		hours := offset / 3600
		minutes := (offset % 3600) / 60
		if minutes != 0 {
			return fmt.Sprintf("strftime('%%Y-%%m-%%d', %s, '%s%d hours', '%s%d minutes')", column, sign, hours, sign, minutes)
		}
		return fmt.Sprintf("strftime('%%Y-%%m-%%d', %s, '%s%d hours')", column, sign, hours)
	}
}

// quotedStatusList only accepts internal status constants, never user input.
func quotedStatusList(statuses []string) string {
	parts := make([]string, len(statuses))
	for index, status := range statuses {
		parts[index] = "'" + status + "'"
	}
	return strings.Join(parts, ",")
}

// timeRangeQuery 返回时间范围查询的 WHERE 条件和参数
// 在 SQLite 下使用 datetime() 函数确保格式一致，避免字符串比较错误
func timeRangeQuery(db *gorm.DB, column string, startAt, endAt time.Time) (string, []interface{}) {
	switch gormutil.DialectName(db) {
	case "postgres", "postgresql":
		return fmt.Sprintf("%s >= ? AND %s < ?", column, column), []interface{}{startAt, endAt}
	default:
		// SQLite: 使用 datetime() 函数确保时间比较正确
		return fmt.Sprintf("datetime(%s) >= datetime(?) AND datetime(%s) < datetime(?)", column, column), []interface{}{startAt.Format(time.RFC3339Nano), endAt.Format(time.RFC3339Nano)}
	}
}

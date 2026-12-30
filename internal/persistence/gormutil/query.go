package gormutil

import (
	"fmt"
	"strings"

	"github.com/dujiao-next/internal/constants"

	"gorm.io/gorm"
)

var localizedJSONSearchKeys = append([]string(nil), constants.SupportedLocales...)

func DialectName(db *gorm.DB) string {
	if db == nil || db.Dialector == nil {
		return "sqlite"
	}
	name := strings.ToLower(strings.TrimSpace(db.Dialector.Name()))
	if name == "" {
		return "sqlite"
	}
	return name
}

func JSONTextExpr(db *gorm.DB, column, key string) string {
	return JSONTextExprByDialect(DialectName(db), column, key)
}

func JSONTextExprByDialect(dialect, column, key string) string {
	switch strings.ToLower(strings.TrimSpace(dialect)) {
	case "postgres", "postgresql":
		return fmt.Sprintf("(%s::jsonb ->> '%s')", column, key)
	default:
		return fmt.Sprintf("json_extract(%s, '$.\"%s\"')", column, key)
	}
}

func JSONArrayLengthExpr(db *gorm.DB, column string) string {
	return JSONArrayLengthExprByDialect(DialectName(db), column)
}

func JSONArrayLengthExprByDialect(dialect, column string) string {
	switch strings.ToLower(strings.TrimSpace(dialect)) {
	case "postgres", "postgresql":
		return fmt.Sprintf("jsonb_array_length(COALESCE(%s::jsonb, '[]'::jsonb))", column)
	default:
		return fmt.Sprintf("json_array_length(COALESCE(%s, '[]'))", column)
	}
}

// BuildLocalizedLikeCondition 构建普通列和多语言 JSON 列的模糊查询条件。
func BuildLocalizedLikeCondition(db *gorm.DB, plainColumns, jsonColumns []string) (string, int) {
	return BuildLocalizedLikeConditionByDialect(DialectName(db), plainColumns, jsonColumns)
}

func BuildLocalizedLikeConditionByDialect(dialect string, plainColumns, jsonColumns []string) (string, int) {
	parts := make([]string, 0, len(plainColumns)+len(jsonColumns)*len(localizedJSONSearchKeys))
	argCount := 0
	operator := "LIKE"
	if normalized := strings.ToLower(strings.TrimSpace(dialect)); normalized == "postgres" || normalized == "postgresql" {
		operator = "ILIKE"
	}

	for _, column := range plainColumns {
		trimmed := strings.TrimSpace(column)
		if trimmed == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %s ?", trimmed, operator))
		argCount++
	}

	for _, column := range jsonColumns {
		trimmed := strings.TrimSpace(column)
		if trimmed == "" {
			continue
		}
		for _, key := range localizedJSONSearchKeys {
			parts = append(parts, fmt.Sprintf("%s %s ?", JSONTextExprByDialect(dialect, trimmed, key), operator))
			argCount++
		}
	}

	return strings.Join(parts, " OR "), argCount
}

func RepeatLikeArgs(like string, count int) []interface{} {
	args := make([]interface{}, 0, count)
	for i := 0; i < count; i++ {
		args = append(args, like)
	}
	return args
}

// NormalizedTextExpr 返回对文本列/JSON 提取表达式做大小写与首尾空白归一的 SQL
// 表达式（UPPER(TRIM(...))）。SQLite、MySQL、PostgreSQL 均支持 UPPER/TRIM，
// 用于让 SQL 过滤与领域层 NormalizeSKUCode（TrimSpace+ToUpper）保持同一口径，
// 避免历史或直写的小写/带空格编码（如 mock001、" MOCK001 "）绕过精确匹配。
// 入参为列名或不含占位符的 JSON 提取表达式；调用方仍需通过参数绑定传入比较值。
func NormalizedTextExpr(textExpr string) string {
	return "UPPER(TRIM(" + textExpr + "))"
}

// NormalizedTextValue 返回与 NormalizedTextExpr 配套的归一绑定值（大写、去首尾空白）。
func NormalizedTextValue(value string) string {
	return strings.ToUpper(strings.TrimSpace(value))
}

// PublicSellableSKUClause 构建“公开商品是否存在可售 SKU”的 SQL 谓词。
//
// 规则（与设计 §4.6 一致）：
//   - 没有任何未删除 SKU 行的 legacy 单规格商品仍可公开，价格/库存回落到商品级字段；
//   - 只要存在未删除 SKU 行，就必须至少有一个启用且非内部测试编码（如 MOCK001）的 SKU，
//     否则该商品在公开列表、详情、搜索、内容关联卡等公开读路径上整体不可见。
//
// SKU 编码按 UPPER(TRIM(...)) 归一比较，与领域 NormalizeSKUCode 一致；内部测试编码
// 通过参数绑定，不拼接字符串。
func PublicSellableSKUClause(internalSKUCode string) (string, []any) {
	clause := `(
		NOT EXISTS (
			SELECT 1 FROM product_skus ps
			WHERE ps.product_id = products.id AND ps.deleted_at IS NULL
		)
		OR EXISTS (
			SELECT 1 FROM product_skus ps
			WHERE ps.product_id = products.id
			  AND ps.deleted_at IS NULL
			  AND ps.is_active = ?
			  AND UPPER(TRIM(ps.sku_code)) <> ?
		)
	)`
	return clause, []any{true, NormalizedTextValue(internalSKUCode)}
}

func ApplyPagination(query *gorm.DB, page, pageSize int) *gorm.DB {
	if query == nil || pageSize <= 0 {
		return query
	}
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * pageSize
	if offset < 0 {
		offset = 0
	}
	return query.Limit(pageSize).Offset(offset)
}

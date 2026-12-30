package contract

import "time"

// ListFilter 查询订单列表的过滤条件。
type ListFilter struct {
	Page           int
	PageSize       int
	UserID         uint
	UserKeyword    string
	Status         string
	OrderNo        string
	GuestEmail     string
	ProductKeyword string
	// SKUCode 按订单项 SKU 快照精确筛选（含充值父/子单关联的子单）。
	SKUCode string
	// PlanType 按套餐归属码筛选（如 mock001）；应用层转换为 SKUCode，
	// 未知 plan 不做模糊放行。
	PlanType    string
	CreatedFrom *time.Time
	CreatedTo   *time.Time
	SortBy      string
	SortOrder   string
}

// TenantScope 表示前台订单查询的分销租户范围。
//
// ResellerID == nil 明确表示主站范围: orders.reseller_id IS NULL。
// 后台列表不要使用该结构，后台 nil 语义是“不按分销商过滤”。
type TenantScope struct {
	ResellerID *uint
}

// RefundRecordListFilter 查询订单退款记录的过滤条件。
type RefundRecordListFilter struct {
	Page           int
	PageSize       int
	UserID         uint
	UserKeyword    string
	OrderNo        string
	GuestEmail     string
	ProductKeyword string
	CreatedFrom    *time.Time
	CreatedTo      *time.Time
}

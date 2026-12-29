package domain

import "time"

// Query 描述运营报表共享的时间范围输入。
type Query struct {
	Range        string
	From         *time.Time
	To           *time.Time
	Timezone     string
	ForceRefresh bool
	// IncludeTestOrders 为 true 时，报表显式包含内部测试订单（SKU 快照
	// MOCK001）；默认 false，经营 KPI 统一排除测试单。仅用于专项排查。
	IncludeTestOrders bool
}

// Window 是归一化后的左闭右开时间区间 [StartAt, EndAt)。
type Window struct {
	Range    string
	StartAt  time.Time
	EndAt    time.Time
	Timezone string
}

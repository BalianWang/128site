package contract

import "time"

// Actor 是本次请求的访问主体，由服务端从安全 Cookie / 访问凭据解析。
// 订单号、联系方式、支付跳转参数与浏览器自报值都不构成访问权依据。
type Actor struct {
	TenantID      string
	BrowserDigest string
	AccessVersion uint64
}

// SafeSummary 是充值单对外只暴露的安全摘要；未验证访问权时不返回详情。
//
// Stage 与 PaymentStatus 分开表达：Stage 是服务端聚合后的买家可读履约阶段键
// （pending_payment / awaiting_auth / queued / submitting / processing / manual_review /
// refund_pending / success / closed / refunded / unknown），PaymentStatus 独立表达支付结果
// （unpaid / paid / refunded / canceled / unknown）。二者都不直接暴露父单原始状态，
// 避免父单的 paid/fulfilled 这类取值落进任务态词表后在前端被映射成"状态未知"（缺陷 25）。
type SafeSummary struct {
	OrderNo        string     `json:"order_no"`
	SKUCode        string     `json:"sku_code"`
	Amount         string     `json:"amount"`
	Currency       string     `json:"currency"`
	Stage          string     `json:"stage"`
	PaymentStatus  string     `json:"payment_status"`
	ExpiresAt      *time.Time `json:"expires_at"`
	AllowedActions []string   `json:"allowed_actions"`
	ContactMasked  string     `json:"contact_masked,omitempty"`
	TargetMasked   string     `json:"target_masked,omitempty"`
}

// RecoveryResult 是找回成功后的会话结果：父订单 ID 与提升后的访问版本，
// 传输层据此刷新目标设备访问 Cookie。
type RecoveryResult struct {
	OrderID       uint   `json:"order_id"`
	AccessVersion uint64 `json:"access_version"`
}

// OrderSnapshot 是订单侧只读端口返回的订单快照，只含安全展示字段。
type OrderSnapshot struct {
	OrderNo   string
	SKUCode   string
	Amount    string
	Currency  string
	Status    string
	ExpiresAt *time.Time
	BizType   string
}

// OrderSnapshotReader 读取订单安全快照的窄端口；实现位于订单侧适配器，
// 充值应用层不感知订单仓储。
type OrderSnapshotReader interface {
	GetRechargeOrderSnapshot(orderID uint) (OrderSnapshot, error)
}

package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// 匿名浏览器访问凭据的共享定义。传输层（读写 Cookie）与 CSRF 中间件（按凭据
// 派生令牌）必须用同一套规则解析 Cookie，否则两边对"这个请求是谁"的判断会分叉
// （缺陷 35 顺带收口：此前中间件自己按 `摘要|版本` 拆分，与传输层各写一套）。
const (
	// AccessCookieName 是匿名浏览器访问凭据 Cookie 名。
	AccessCookieName = "gpt_recharge_access"
	// BrowserCookiePrefix 标识 Cookie 里放的是浏览器随机原值而不是落库摘要：
	// 两者都是 64 位十六进制，靠前缀区分，避免把摘要当原值二次派生后静默失权。
	BrowserCookiePrefix = "b1."
	// DefaultTenantID 是单站点部署下的站点标识。Cookie 摘要与订单归属都按它绑定，
	// 因此传输层与 CSRF 中间件必须取同一个值。
	DefaultTenantID = "1"
)

// DeriveBrowserDigest 由站点与浏览器随机原值派生落库摘要。请求侧只持有原值：
// 服务端每次按本站点重新派生，库中的摘要因此不能直接当凭据使用（缺陷 35）。
func DeriveBrowserDigest(tenantID, raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(tenantID) + "|" + strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

// ParseBrowserCookieValue 解析访问凭据 Cookie 值，返回浏览器随机原值。
// 只接受 `b1.` + 64 位小写十六进制；旧格式（摘要|版本）、无前缀原值与任意自造值
// 一律拒绝：无法区分原值与摘要时 fail-closed。
func ParseBrowserCookieValue(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, BrowserCookiePrefix) {
		return "", false
	}
	raw := strings.TrimSpace(strings.TrimPrefix(value, BrowserCookiePrefix))
	if len(raw) != 64 {
		return "", false
	}
	for _, r := range raw {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			return "", false
		}
	}
	return raw, true
}

// Actor 是本次请求的访问主体，由服务端从安全 Cookie 解析。
// 订单号、联系方式、支付跳转参数与浏览器自报值都不构成访问权依据。
//
// 身份 = 站点 + 浏览器摘要。访问版本不在这里：版本是单笔任务内部的状态
// （权限转移 / 挑战重签的 CAS 条件），一个站点级 Cookie 装不下多笔订单各自的
// 版本，把它当请求侧身份会让"找回一单就把别的单挡在门外"（缺陷 35）。
type Actor struct {
	TenantID      string
	BrowserDigest string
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

// RecoveryResult 是找回成功后的回执：父订单 ID 与提升后的访问版本。
// 版本只用于回执与审计——身份已由目标浏览器自带的 Cookie 摘要接管，
// 传输层不再改写 Cookie，也不按版本放行或拒绝（缺陷 35）。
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

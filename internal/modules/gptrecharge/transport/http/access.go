package gpthttp

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"

	"github.com/gin-gonic/gin"
)

// AccessCookieName 是充值匿名访问凭据 Cookie；仅当前主机、HttpOnly、
// Secure、SameSite=Lax，不写 Domain，不进 URL 与浏览器持久脚本存储。
// 名字与解析规则统一由契约层定义，CSRF 中间件读同一份定义（缺陷 35）。
const AccessCookieName = gptcontract.AccessCookieName

// AccessService 是充值访问与找回用例的窄端口。
type AccessService interface {
	IssueRecoveryCode(orderID uint, actor gptcontract.Actor) (string, error)
	RecoverBound(contact, code string, target gptcontract.Actor) (gptcontract.RecoveryResult, error)
	ReadOrder(orderID uint, actor gptcontract.Actor) (gptcontract.SafeSummary, error)
}

// Handler 处理充值匿名访问、订单安全摘要读取与找回转移 HTTP。
type Handler struct {
	svc            AccessService
	resolver       OrderResolver
	trustedOrigins []string
}

// NewHandler 构造充值访问 HTTP 处理器；resolver 把路径订单号解析为父单，
// 与 StorefrontHandler 共用同一解析口径。
func NewHandler(svc AccessService, resolver OrderResolver, trustedOrigins []string) *Handler {
	if svc == nil {
		panic("gpt recharge handler: service is nil")
	}
	return &Handler{svc: svc, resolver: resolver, trustedOrigins: trustedOrigins}
}

// resolve 按订单号解析父单；缺解析器、订单号为空或订单不存在按 404 处理，
// 不把路径参数当数字 ID 解析。
func (h *Handler) resolve(c *gin.Context, orderNo string) (*orderdomain.Order, bool) {
	orderNo = strings.TrimSpace(orderNo)
	if h.resolver == nil || orderNo == "" {
		ginutil.RespondError(c, response.CodeNotFound, "error.order_not_found", nil)
		return nil, false
	}
	order, err := h.resolver.GetAnyByOrderNo(orderNo)
	if err != nil || order == nil {
		ginutil.RespondError(c, response.CodeNotFound, "error.order_not_found", nil)
		return nil, false
	}
	return order, true
}

// SetAccessCookie 写入访问凭据 Cookie：主机限定、HttpOnly、Secure、SameSite=Lax。
//
// Cookie 里只放浏览器随机原值（缺陷 35）：服务端每次按站点重新派生落库摘要，
// 因此库里的摘要不能直接当凭据使用；Cookie 也不再携带访问版本——版本是单笔任务
// 的状态，一个站点级 Cookie 装不下多笔订单各自的版本。
func SetAccessCookie(c *gin.Context, browserRaw string, secure bool) {
	raw := strings.TrimSpace(browserRaw)
	if raw == "" {
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     AccessCookieName,
		Value:    gptcontract.BrowserCookiePrefix + raw,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// ActorFromCookie 从访问凭据 Cookie 解析访问主体；缺 Cookie 或格式非法时返回零值。
// tenantID 由服务端按站点上下文解析，不接受浏览器自报；摘要在服务端派生，
// 浏览器与数据库里都没有可当凭据直接复用的摘要（缺陷 35）。
func ActorFromCookie(c *gin.Context, tenantID string) gptcontract.Actor {
	value, err := c.Cookie(gptcontract.AccessCookieName)
	if err != nil {
		return gptcontract.Actor{}
	}
	raw, ok := gptcontract.ParseBrowserCookieValue(value)
	if !ok {
		return gptcontract.Actor{}
	}
	return gptcontract.Actor{TenantID: tenantID, BrowserDigest: gptcontract.DeriveBrowserDigest(tenantID, raw)}
}

// requireActor 解析访问主体；缺少合法浏览器凭据时按未授权直接拒绝。
// 传输层在此 fail-closed：零值摘要不得被送进应用层参与归属比对，否则任何
// "库里摘要恰好为空" 的脏数据都会被匿名请求读到（缺陷 35 的兜底约束）。
func requireActor(c *gin.Context, tenantID string) (gptcontract.Actor, bool) {
	actor := ActorFromCookie(c, tenantID)
	if actor.BrowserDigest == "" {
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", nil)
		return gptcontract.Actor{}, false
	}
	return actor, true
}

// TrustedOrigin 校验写操作是否同源。
//
// 注意：本层只做 Origin / Sec-Fetch-Site / Referer 同源加固；全局 CSRF 令牌
// 校验必须由 T13 挂载全局中间件落地——在 CSRF 令牌中间件上线之前，不得对外
// 开放浏览器写入口（签发找回码、找回转移等）。
func TrustedOrigin(c *gin.Context, trusted []string) bool {
	origin := strings.TrimSpace(c.GetHeader("Origin"))
	if origin != "" {
		return hostTrusted(origin, c, trusted)
	}
	// 缺 Origin 时，浏览器跨站 Fetch 会带 Sec-Fetch-Site: cross-site，必须拒绝。
	if site := strings.ToLower(strings.TrimSpace(c.GetHeader("Sec-Fetch-Site"))); site == "cross-site" {
		return false
	}
	// Referer 兜底：存在则必须可信；缺失视为非浏览器客户端放行。
	if referer := strings.TrimSpace(c.GetHeader("Referer")); referer != "" {
		return hostTrusted(referer, c, trusted)
	}
	return true
}

func hostTrusted(source string, c *gin.Context, trusted []string) bool {
	parsed, err := url.Parse(source)
	if err != nil || parsed.Host == "" {
		return false
	}
	if strings.EqualFold(parsed.Host, c.Request.Host) {
		return true
	}
	for _, item := range trusted {
		if strings.EqualFold(parsed.Host, strings.TrimSpace(item)) {
			return true
		}
	}
	return false
}

// secureCookie 按请求链路判断是否写 Secure 标志（TLS 或可信代理转发的 HTTPS）。
func secureCookie(c *gin.Context) bool {
	return c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https")
}

// GetRechargeOrder 校验访问权后返回订单安全摘要；未验证访问权不返回详情。
// 路径参数为订单号（DJ+时间戳+随机），先解析父单再按父单 ID 读取，不按数字 ID 解析。
func (h *Handler) GetRechargeOrder(c *gin.Context, tenantID string) {
	order, ok := h.resolve(c, c.Param("order_id"))
	if !ok {
		return
	}
	actor, ok := requireActor(c, tenantID)
	if !ok {
		return
	}
	summary, err := h.svc.ReadOrder(order.ID, actor)
	if err != nil {
		if errors.Is(err, application.ErrAccessDenied) {
			ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", nil)
			return
		}
		ginutil.RespondError(c, response.CodeInternal, "error.order_fetch_failed", err)
		return
	}
	response.Success(c, summary)
}

// IssueRecovery 为持有有效访问权的设备签发一次性找回码（仅显示一次）。
// 订单号取自路径参数，不要求请求体；空体请求同样放行到访问权校验。
func (h *Handler) IssueRecovery(c *gin.Context, tenantID string) {
	if !TrustedOrigin(c, h.trustedOrigins) {
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_csrf_origin", nil)
		return
	}
	order, ok := h.resolve(c, c.Param("order_id"))
	if !ok {
		return
	}
	actor, ok := requireActor(c, tenantID)
	if !ok {
		return
	}
	code, err := h.svc.IssueRecoveryCode(order.ID, actor)
	if err != nil {
		if errors.Is(err, application.ErrAccessDenied) {
			ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", nil)
			return
		}
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_issue_failed", err)
		return
	}
	response.Success(c, gin.H{"recovery_code": code})
}

// recoverRequest 凭联系方式与找回码恢复单笔订单访问权。
type recoverRequest struct {
	Contact string `json:"contact"`
	Code    string `json:"code"`
}

// Recover 把订单访问权转移到目标浏览器；目标浏览器须已保存不同的 Cookie。
// 成功后身份不变：目标设备已持有自己的 Cookie，访问权已按新摘要转移，
// 因此不再改写 Cookie（缺陷 35：站点级 Cookie 装不下多笔订单各自的版本）。
func (h *Handler) Recover(c *gin.Context, tenantID string) {
	if !TrustedOrigin(c, h.trustedOrigins) {
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_csrf_origin", nil)
		return
	}
	var req recoverRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	actor := ActorFromCookie(c, tenantID)
	result, err := h.svc.RecoverBound(strings.TrimSpace(req.Contact), strings.TrimSpace(req.Code), actor)
	if err != nil {
		if errors.Is(err, application.ErrRecoveryInvalid) {
			// 统一失败响应，不泄露订单是否存在。
			ginutil.RespondError(c, response.CodeForbidden, "error.recharge_recovery_invalid", nil)
			return
		}
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_recover_failed", err)
		return
	}
	// 访问权已转移：目标设备本来就持有自己的 Cookie（找回前置条件），身份未变，
	// 因此不需要再写 Cookie；转移结果中的版本只用于回执与审计（缺陷 35）。
	orderNo, err := h.orderNoByID(result.OrderID)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_recover_failed", err)
		return
	}
	// 只回公开订单号：内部父单 ID 不是前端可用的查单标识（缺陷 24）。
	response.Success(c, gin.H{"order_no": orderNo})
}

// orderNoByID 把内部父单 ID 解析为公开订单号；缺失解析器或订单行按服务端错误处理，
// 绝不把内部 ID 回给前端（否则一次性找回码已被消费，页面却打不开订单）。
func (h *Handler) orderNoByID(id uint) (string, error) {
	if h.resolver == nil {
		return "", errors.New("recharge order resolver missing")
	}
	if id == 0 {
		return "", errors.New("recharge recovery returned empty order id")
	}
	order, err := h.resolver.GetAnyByID(id)
	if err != nil {
		return "", err
	}
	if order == nil || strings.TrimSpace(order.OrderNo) == "" {
		return "", errors.New("recharge recovery parent order missing")
	}
	return strings.TrimSpace(order.OrderNo), nil
}

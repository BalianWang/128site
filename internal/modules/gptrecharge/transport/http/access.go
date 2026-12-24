package gpthttp

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"

	"github.com/gin-gonic/gin"
)

// AccessCookieName 是充值匿名访问凭据 Cookie；仅当前主机、HttpOnly、
// Secure、SameSite=Lax，不写 Domain，不进 URL 与浏览器持久脚本存储。
const AccessCookieName = "gpt_recharge_access"

// AccessService 是充值访问与找回用例的窄端口。
type AccessService interface {
	IssueRecoveryCode(orderID uint, actor gptcontract.Actor) (string, error)
	Recover(contact, code string, target gptcontract.Actor) (uint, error)
	ReadOrder(orderID uint, actor gptcontract.Actor) (gptcontract.SafeSummary, error)
}

// Handler 处理充值匿名访问、订单安全摘要读取与找回转移 HTTP。
type Handler struct {
	svc            AccessService
	trustedOrigins []string
}

// NewHandler 构造充值访问 HTTP 处理器。
func NewHandler(svc AccessService, trustedOrigins []string) *Handler {
	if svc == nil {
		panic("gpt recharge handler: service is nil")
	}
	return &Handler{svc: svc, trustedOrigins: trustedOrigins}
}

// SetAccessCookie 写入访问凭据 Cookie：主机限定、HttpOnly、Secure、SameSite=Lax。
func SetAccessCookie(c *gin.Context, digest string, version uint64, secure bool) {
	value := digest + "|" + strconv.FormatUint(version, 10)
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     AccessCookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// ActorFromCookie 从访问凭据 Cookie 解析访问主体；缺 Cookie 或格式非法时返回零值。
// tenantID 由服务端按站点上下文解析，不接受浏览器自报。
func ActorFromCookie(c *gin.Context, tenantID string) gptcontract.Actor {
	raw, err := c.Cookie(AccessCookieName)
	if err != nil {
		return gptcontract.Actor{}
	}
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
		return gptcontract.Actor{}
	}
	version, err := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil {
		return gptcontract.Actor{}
	}
	return gptcontract.Actor{TenantID: tenantID, BrowserDigest: strings.TrimSpace(parts[0]), AccessVersion: version}
}

// TrustedOrigin 校验写操作的 Origin 是否可信。非浏览器客户端不带 Origin 时放行；
// 带 Origin 时必须与当前主机或显式可信来源同源。
func TrustedOrigin(c *gin.Context, trusted []string) bool {
	origin := strings.TrimSpace(c.GetHeader("Origin"))
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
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

// readOrderRequest 订单详情读取请求。
type readOrderRequest struct {
	OrderID uint `json:"order_id"`
}

// GetRechargeOrder 校验访问权后返回订单安全摘要；未验证访问权不返回详情。
func (h *Handler) GetRechargeOrder(c *gin.Context, tenantID string) {
	orderID, _ := strconv.ParseUint(strings.TrimSpace(c.Param("order_id")), 10, 64)
	if orderID == 0 {
		ginutil.RespondError(c, response.CodeBadRequest, "error.order_not_found", nil)
		return
	}
	summary, err := h.svc.ReadOrder(uint(orderID), ActorFromCookie(c, tenantID))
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

// issueRecoveryRequest 签发找回码请求。
type issueRecoveryRequest struct {
	OrderID uint `json:"order_id"`
}

// IssueRecovery 为持有有效访问权的设备签发一次性找回码（仅显示一次）。
func (h *Handler) IssueRecovery(c *gin.Context, tenantID string) {
	if !TrustedOrigin(c, h.trustedOrigins) {
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_csrf_origin", nil)
		return
	}
	var req issueRecoveryRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.OrderID == 0 {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	code, err := h.svc.IssueRecoveryCode(req.OrderID, ActorFromCookie(c, tenantID))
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
	orderID, err := h.svc.Recover(strings.TrimSpace(req.Contact), strings.TrimSpace(req.Code), ActorFromCookie(c, tenantID))
	if err != nil {
		if errors.Is(err, application.ErrRecoveryInvalid) {
			// 统一失败响应，不泄露订单是否存在。
			ginutil.RespondError(c, response.CodeForbidden, "error.recharge_recovery_invalid", nil)
			return
		}
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_recover_failed", err)
		return
	}
	response.Success(c, gin.H{"order_id": orderID})
}

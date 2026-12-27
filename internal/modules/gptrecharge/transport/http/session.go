package gpthttp

import (
	"context"
	"errors"
	"net/http"
	"strings"

	gptcredential "github.com/dujiao-next/internal/modules/gptrecharge/application/credential"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"

	"github.com/gin-gonic/gin"
)

// SessionService 会话提交 / 销毁 / 补交用例窄端口。
type SessionService interface {
	Submit(ctx context.Context, tenantID, browserDigest, raw string) (gptcredential.Result, error)
	Destroy(ctx context.Context, tenantID, ref, browserDigest string) error
	AttachToOrder(ctx context.Context, tenantID string, orderID uint, ref, browserDigest string) error
}

// SessionHandler 处理买家会话的提交、销毁与补交（换号）HTTP 入口。
// 响应只回掩码与引用；凭据原文、原始 JSON 与 token 一律不回显。
type SessionHandler struct {
	svc      SessionService
	resolver OrderResolver
	accounts gptcontract.SessionAccountSnapshotter
}

// NewSessionHandler 构造会话处理器；svc 缺失时 fail-closed panic。
func NewSessionHandler(svc SessionService, resolver OrderResolver) *SessionHandler {
	if svc == nil {
		panic("gpt recharge session handler: service is nil")
	}
	return &SessionHandler{svc: svc, resolver: resolver}
}

// SetAccountSnapshotter 注入账号核验快照端口；未装配时提交回执不带 account 对象，
// 保持旧后端响应契约（前端按有无对象决定是否渲染账号卡）。
func (h *SessionHandler) SetAccountSnapshotter(snap gptcontract.SessionAccountSnapshotter) {
	if h == nil {
		return
	}
	h.accounts = snap
}

// sessionSubmitRequest 提交会话请求体；session 为买家复制的整段会话 JSON。
type sessionSubmitRequest struct {
	Session string `json:"session"`
}

// sessionAttachRequest 补交会话请求体；session_ref 为既有会话引用。
type sessionAttachRequest struct {
	SessionRef string `json:"session_ref"`
}

// Submit 提交会话：解析、本地预校验、加密落库，回执只回掩码。
func (h *SessionHandler) Submit(c *gin.Context) {
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}
	var req sessionSubmitRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}
	raw := strings.TrimSpace(req.Session)
	if raw == "" {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_session_invalid", nil)
		return
	}
	res, err := h.svc.Submit(c.Request.Context(), actor.TenantID, actor.BrowserDigest, raw)
	if err != nil {
		h.mapSessionError(c, err)
		return
	}
	// 旧的掩码账号串改名 account_id 继续回；account 为受控账号快照对象。
	payload := gin.H{
		"session_ref": res.SessionRef,
		"expires_at":  res.ExpiresAt,
		"email":       res.EmailMasked,
		"account_id":  res.AccountIDMasked,
	}
	if h.accounts != nil {
		payload["account"] = h.accounts.SnapshotBySession(
			c.Request.Context(), actor.TenantID, actor.BrowserDigest, res.SessionRef)
	}
	response.Success(c, payload)
}

// Destroy 销毁当前浏览器持有的会话；成功返回 204，不回显任何凭据。
func (h *SessionHandler) Destroy(c *gin.Context) {
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}
	ref := strings.TrimSpace(c.Param("session_ref"))
	if ref == "" {
		ginutil.RespondError(c, response.CodeNotFound, "error.recharge_session_not_found", nil)
		return
	}
	if err := h.svc.Destroy(c.Request.Context(), actor.TenantID, ref, actor.BrowserDigest); err != nil {
		h.mapSessionError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// Attach 向既有订单补交（或换绑）会话；订单号经解析器定位为内部订单 ID。
func (h *SessionHandler) Attach(c *gin.Context) {
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}
	order, ok := h.resolveOrder(c)
	if !ok {
		return
	}
	var req sessionAttachRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}
	ref := strings.TrimSpace(req.SessionRef)
	if ref == "" {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_session_invalid", nil)
		return
	}
	if err := h.svc.AttachToOrder(c.Request.Context(), actor.TenantID, order.ID, ref, actor.BrowserDigest); err != nil {
		h.mapSessionError(c, err)
		return
	}
	response.Success(c, gin.H{"attached": true})
}

// resolveOrder 按订单号解析父单；缺解析器或订单不存在按 404 处理。
func (h *SessionHandler) resolveOrder(c *gin.Context) (*orderdomain.Order, bool) {
	orderNo := strings.TrimSpace(c.Param("order_id"))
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

// mapSessionError 把会话用例错误映射为稳定业务码：不存在 / 跨浏览器归 404，
// 冲突 / 状态不允许归 409，输入类归 400，其余按服务端故障 5xx 且不带 err 细节。
func (h *SessionHandler) mapSessionError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, gptcontract.ErrSessionNotFound):
		ginutil.RespondError(c, response.CodeNotFound, "error.recharge_session_not_found", nil)
	case errors.Is(err, gptcontract.ErrSessionOrderConflict):
		ginutil.RespondError(c, response.CodeConflict, "error.recharge_session_conflict", nil)
	case errors.Is(err, gptcontract.ErrSessionNotAttachable):
		// 目标单当前不可补交（在途 / 终态 / 非过期类冻结 / CAS 竞争 / 会话已擦除）：
		// 与"会话令牌本身已过期"区分开，避免误导买家重新粘贴同一份仍被拒绝。
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_session_not_attachable", nil)
	case errors.Is(err, gptcontract.ErrSessionAccessTokenExpired):
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_session_expired", nil)
	case errors.Is(err, gptcontract.ErrSessionMalformed),
		errors.Is(err, gptcontract.ErrSessionMissingField),
		errors.Is(err, gptcontract.ErrSessionEmailInvalid),
		errors.Is(err, gptcontract.ErrSessionTokenMissing):
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_session_invalid", nil)
	default:
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_session_failed", err)
	}
}

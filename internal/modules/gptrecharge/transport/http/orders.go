package gpthttp

import (
	"context"
	"errors"
	"strings"

	"github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"
	"github.com/dujiao-next/internal/shared/csrf"

	"github.com/gin-gonic/gin"
)

// 默认站点标识；主站部署使用稳定非空租户，不接受浏览器自报。
const defaultSiteID = "1"

// CheckoutOrderService 下单用例窄端口。
type CheckoutOrderService interface {
	CreateRechargeOrder(input gptcontract.CheckoutInput) (*orderdomain.Order, error)
}

// RechargePaymentService 发起支付 / 主动查单用例窄端口。
type RechargePaymentService interface {
	StartRechargePayment(ctx context.Context, orderID uint, browserDigest []byte, accessVersion uint64) (paymentcontract.PaymentStart, error)
	RecheckRechargePayment(ctx context.Context, paymentID uint) error
	RecheckRechargePaymentByOrder(ctx context.Context, orderID uint) error
}

// AuthorizeService 授权编排用例窄端口。
type AuthorizeService interface {
	StartAuthorization(ctx context.Context, orderID uint, actor gptcontract.Actor) (gptcontract.Challenge, error)
	PreviewGrant(ctx context.Context, orderID uint, actor gptcontract.Actor, ref string) (gptcontract.MaskedTarget, error)
	ConfirmGrant(ctx context.Context, orderID uint, actor gptcontract.Actor, challengeID string) error
}

// ChangeAccountService 安全换号用例窄端口。
type ChangeAccountService interface {
	RequestAccountChange(ctx context.Context, taskID uint, proof gptcontract.AttemptProof) error
}

// SaleGate 开售闸门；下单 / 发起支付前必须通过。
type SaleGate interface {
	ReadyForSale(ctx context.Context) error
}

// OrderResolver 按订单号解析订单（应用层已完成访问权校验的窄场景）。
type OrderResolver interface {
	GetAnyByOrderNo(orderNo string) (*orderdomain.Order, error)
}

// StorefrontHandler 订阅充值前台入口。
type StorefrontHandler struct {
	access    *Handler
	orders    CheckoutOrderService
	payments  RechargePaymentService
	authorize AuthorizeService
	changes   ChangeAccountService
	gate      SaleGate
	resolver  OrderResolver
	secret    string
}

// NewStorefrontHandler 构造前台处理器；各服务缺省时对应入口按停卖拒绝。
func NewStorefrontHandler(
	access *Handler,
	orders CheckoutOrderService,
	payments RechargePaymentService,
	authorize AuthorizeService,
	changes ChangeAccountService,
	gate SaleGate,
	resolver OrderResolver,
	secret string,
) *StorefrontHandler {
	return &StorefrontHandler{
		access:    access,
		orders:    orders,
		payments:  payments,
		authorize: authorize,
		changes:   changes,
		gate:      gate,
		resolver:  resolver,
		secret:    secret,
	}
}

// browserRequest 建立匿名浏览器会话请求。
type browserRequest struct {
	Contact string `json:"contact"`
}

// Browser 建立访问凭据并回传 CSRF 令牌；Cookie 仅主机限定、HttpOnly。
func (h *StorefrontHandler) Browser(c *gin.Context) {
	raw, digest, err := application.NewBrowserCredential(defaultSiteID)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_browser_failed", err)
		return
	}
	SetAccessCookie(c, digest, 0, secureCookie(c))
	response.Success(c, gin.H{
		"csrf_token": csrf.Issue(h.secret, digest),
		"browser":    raw,
	})
}

// plansRequest 套餐目录读取。
type plansRequest struct {
	SKU string `json:"sku"`
}

// Plans 返回可售套餐目录；停卖时返回空目录。
func (h *StorefrontHandler) Plans(c *gin.Context) {
	if h.orders == nil {
		response.Success(c, gin.H{"plans": []string{}})
		return
	}
	plans := make([]string, 0, len(gptcontract.SupportedSKUCodes))
	for code := range gptcontract.SupportedSKUCodes {
		plans = append(plans, code)
	}
	response.Success(c, gin.H{"plans": plans})
}

// checkoutRequest 下单请求。
type checkoutRequest struct {
	SKU            string `json:"sku"`
	Contact        string `json:"contact"`
	RequestKey     string `json:"request_key"`
	IdempotencyKey string `json:"idempotency_key"`
}

// CreateOrder 专用充值下单；开售闸门未通过时拒绝新收款。
func (h *StorefrontHandler) CreateOrder(c *gin.Context) {
	if h.orders == nil || h.gate == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	if err := h.gate.ReadyForSale(c.Request.Context()); err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_not_ready", err)
		return
	}
	var req checkoutRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}
	actor := ActorFromCookie(c, defaultSiteID)
	if actor.BrowserDigest == "" {
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", nil)
		return
	}
	order, err := h.orders.CreateRechargeOrder(gptcontract.CheckoutInput{
		SiteID:        defaultSiteID,
		SKU:           req.SKU,
		Contact:       strings.TrimSpace(req.Contact),
		BrowserDigest: actor.BrowserDigest,
		RequestKey:    strings.TrimSpace(req.RequestKey),
	})
	if err != nil {
		h.mapOrderError(c, err)
		return
	}
	response.Success(c, gin.H{
		"order_id": order.ID,
		"order_no": order.OrderNo,
	})
}

// Pay 为充值父单发起（或复用）支付尝试。停售时停止一切新收款，
// 包括为既有未付订单发起支付；回调 / 查单 / 退款不过此闸。
func (h *StorefrontHandler) Pay(c *gin.Context) {
	if h.payments == nil || h.gate == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	if err := h.gate.ReadyForSale(c.Request.Context()); err != nil {
		ginutil.RespondError(c, 409, "error.recharge_not_ready", err)
		return
	}
	order, ok := h.resolveOrder(c)
	if !ok {
		return
	}
	actor := ActorFromCookie(c, defaultSiteID)
	start, err := h.payments.StartRechargePayment(c.Request.Context(), order.ID, []byte(actor.BrowserDigest), actor.AccessVersion)
	if err != nil {
		h.mapPaymentError(c, err)
		return
	}
	response.Success(c, start)
}

// Recheck 按父订单号定位既有支付尝试主动查单；不生成第二条链接。
// 入参为 order_no（字符串），不再按支付 ID 解析。
func (h *StorefrontHandler) Recheck(c *gin.Context) {
	if h.payments == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	order, ok := h.resolveOrder(c)
	if !ok {
		return
	}
	if err := h.payments.RecheckRechargePaymentByOrder(c.Request.Context(), order.ID); err != nil {
		h.mapPaymentError(c, err)
		return
	}
	response.Success(c, gin.H{"rechecked": true})
}

// Challenge 签发一次性授权挑战。
func (h *StorefrontHandler) Challenge(c *gin.Context) {
	if h.authorize == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	order, ok := h.resolveOrder(c)
	if !ok {
		return
	}
	actor := ActorFromCookie(c, defaultSiteID)
	challenge, err := h.authorize.StartAuthorization(c.Request.Context(), order.ID, actor)
	if err != nil {
		h.mapAuthorizeError(c, err)
		return
	}
	response.Success(c, challenge)
}

// PreviewGrant 预览授权目标。
func (h *StorefrontHandler) PreviewGrant(c *gin.Context) {
	if h.authorize == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	order, ok := h.resolveOrder(c)
	if !ok {
		return
	}
	var req struct {
		Ref string `json:"ref"`
	}
	_ = c.ShouldBindJSON(&req)
	actor := ActorFromCookie(c, defaultSiteID)
	target, err := h.authorize.PreviewGrant(c.Request.Context(), order.ID, actor, strings.TrimSpace(req.Ref))
	if err != nil {
		h.mapAuthorizeError(c, err)
		return
	}
	response.Success(c, target)
}

// ConfirmGrant 确认授权并入队。
func (h *StorefrontHandler) ConfirmGrant(c *gin.Context) {
	if h.authorize == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	order, ok := h.resolveOrder(c)
	if !ok {
		return
	}
	var req struct {
		ChallengeID string `json:"challenge_id"`
	}
	_ = c.ShouldBindJSON(&req)
	actor := ActorFromCookie(c, defaultSiteID)
	if err := h.authorize.ConfirmGrant(c.Request.Context(), order.ID, actor, strings.TrimSpace(req.ChallengeID)); err != nil {
		h.mapAuthorizeError(c, err)
		return
	}
	response.Success(c, gin.H{"confirmed": true})
}

// ChangeAccount 提交安全换号请求。
func (h *StorefrontHandler) ChangeAccount(c *gin.Context) {
	if h.changes == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	order, ok := h.resolveOrder(c)
	if !ok {
		return
	}
	var req struct {
		TaskID    uint   `json:"task_id"`
		AttemptNo int    `json:"attempt_no"`
		Proof     string `json:"proof"`
	}
	_ = c.ShouldBindJSON(&req)
	proof := gptcontract.AttemptProof{TaskID: order.ID, AttemptNo: req.AttemptNo, EvidenceSource: strings.TrimSpace(req.Proof)}
	if err := h.changes.RequestAccountChange(c.Request.Context(), order.ID, proof); err != nil {
		h.mapAuthorizeError(c, err)
		return
	}
	response.Success(c, gin.H{"submitted": true})
}

// resolveOrder 按订单号解析父单；缺解析器或订单不存在按未授权处理。
func (h *StorefrontHandler) resolveOrder(c *gin.Context) (*orderdomain.Order, bool) {
	orderNo := strings.TrimSpace(c.Param("order_id"))
	if h.resolver == nil || orderNo == "" {
		ginutil.RespondError(c, response.CodeBadRequest, "error.order_not_found", nil)
		return nil, false
	}
	order, err := h.resolver.GetAnyByOrderNo(orderNo)
	if err != nil || order == nil {
		ginutil.RespondError(c, response.CodeNotFound, "error.order_not_found", nil)
		return nil, false
	}
	return order, true
}

func (h *StorefrontHandler) mapOrderError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, application.ErrAccessDenied):
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", err)
	case strings.Contains(err.Error(), "slot"), strings.Contains(err.Error(), "conflict"):
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_slot_conflict", err)
	default:
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_checkout_invalid", err)
	}
}

func (h *StorefrontHandler) mapPaymentError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, application.ErrAccessDenied):
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", err)
	default:
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_payment_failed", err)
	}
}

func (h *StorefrontHandler) mapAuthorizeError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, application.ErrAccessDenied):
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", err)
	default:
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_authorize_failed", err)
	}
}

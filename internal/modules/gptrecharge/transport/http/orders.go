package gpthttp

import (
	"context"
	"errors"
	"strings"

	"github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderapplication "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentrechargeapp "github.com/dujiao-next/internal/modules/payment/application/gptrecharge"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"
	"github.com/dujiao-next/internal/shared/csrf"

	"github.com/gin-gonic/gin"
)

// 默认站点标识；主站部署使用稳定非空租户，不接受浏览器自报。
const defaultSiteID = gptcontract.DefaultTenantID

// CheckoutOrderService 下单用例窄端口。
type CheckoutOrderService interface {
	CreateRechargeOrder(input gptcontract.CheckoutInput) (*orderdomain.Order, error)
}

// RechargePaymentService 发起支付 / 主动查单用例窄端口。
type RechargePaymentService interface {
	StartRechargePayment(ctx context.Context, orderID uint, browserDigest []byte) (paymentcontract.PaymentStart, error)
	RecheckRechargePayment(ctx context.Context, paymentID uint) error
	RecheckRechargePaymentByOrder(ctx context.Context, orderID uint, browserDigest []byte) error
}

// AuthorizeService 授权编排用例窄端口。
type AuthorizeService interface {
	StartAuthorization(ctx context.Context, orderID uint, actor gptcontract.Actor) (gptcontract.Challenge, error)
	PreviewGrant(ctx context.Context, orderID uint, actor gptcontract.Actor, challengeID, ref string) (gptcontract.MaskedTarget, error)
	ConfirmGrant(ctx context.Context, orderID uint, actor gptcontract.Actor, challengeID string) error
}

// ChangeAccountService 安全换号用例窄端口。parentOrderID 为充值父订单 ID，
// 任务由应用层按父订单定位；actor 为访问主体，归属双校验在服务层完成；
// 证据布尔由服务端复核本地事实生成。
type ChangeAccountService interface {
	RequestAccountChange(ctx context.Context, parentOrderID uint, actor gptcontract.Actor) error
}

// SaleGate 开售闸门；下单 / 发起支付前必须通过。
type SaleGate interface {
	ReadyForSale(ctx context.Context) error
}

// PlanItem 套餐目录条目（与前端 RechargePlanItem 契约对齐）。
//
// sku_id 在线上统一用 JSON 字符串：目录把 ID 发给页面，页面原样回传下单，
// 若目录给数字、下单要字符串，前端直传就会被 Go 的绑定拒绝（缺陷 11/R3）。
type PlanItem struct {
	SKUID    uint   `json:"sku_id,string"`
	SKUCode  string `json:"sku_code"`
	Name     string `json:"name"`
	Price    string `json:"price"`
	Currency string `json:"currency"`
	Saleable bool   `json:"saleable"`
}

// PlanCatalog 套餐目录读取窄端口；按商品与 SKU 快照返回可售条目。
type PlanCatalog interface {
	Plans(ctx context.Context) ([]PlanItem, error)
}

// OrderResolver 按订单号解析订单（应用层已完成访问权校验的窄场景）。
type OrderResolver interface {
	GetAnyByOrderNo(orderNo string) (*orderdomain.Order, error)
	// GetAnyByID 把内部父单 ID 解析为订单，仅供"找回响应回公开订单号"使用：
	// 响应里绝不能把内部 ID 当订单号交给前端（缺陷 24）。
	GetAnyByID(id uint) (*orderdomain.Order, error)
}

// StorefrontHandler 订阅充值前台入口。
type StorefrontHandler struct {
	access    *Handler
	orders    CheckoutOrderService
	payments  RechargePaymentService
	authorize AuthorizeService
	changes   ChangeAccountService
	gate      SaleGate
	plans     PlanCatalog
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
	plans PlanCatalog,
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
		plans:     plans,
		resolver:  resolver,
		secret:    secret,
	}
}

// browserRequest 建立匿名浏览器会话请求。
type browserRequest struct {
	Contact string `json:"contact"`
}

// Browser 建立访问凭据并回传 CSRF 令牌；Cookie 仅主机限定、HttpOnly。
//
// 已有合法访问凭据时不再轮换：重复进入页面（刷新、多标签、回跳）必须复用同一浏览器
// 身份，否则旧 Cookie 失效会让已下单的订单失去访问权（缺陷 10）。此时只补发与该摘要
// 绑定的 CSRF 令牌，浏览器凭据明文不再返回（客户端无需持有）。
func (h *StorefrontHandler) Browser(c *gin.Context) {
	if digest := ActorFromCookie(c, defaultSiteID).BrowserDigest; digest != "" {
		response.Success(c, gin.H{
			"csrf_token": csrf.Issue(h.secret, digest),
			"reused":     true,
		})
		return
	}
	raw, digest, err := application.NewBrowserCredential(defaultSiteID)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_browser_failed", err)
		return
	}
	// 原值只进安全 Cookie，不进响应体：客户端无需持有浏览器凭据明文（缺陷 35）。
	SetAccessCookie(c, raw, secureCookie(c))
	response.Success(c, gin.H{
		"csrf_token": csrf.Issue(h.secret, digest),
	})
}

// Plans 返回可售套餐目录（对象数组，含价格 / 币种 / 可售标记）；停卖或目录不可用时返回空目录。
func (h *StorefrontHandler) Plans(c *gin.Context) {
	// 门禁未注入同样 fail-closed：缺闸门等于无法确认就绪，目录回空且不触达目录服务，
	// 不得让装配遗漏被"目录可读"掩盖成开售。
	if h.gate == nil {
		response.Success(c, gin.H{"plans": []PlanItem{}})
		return
	}
	if err := h.gate.ReadyForSale(c.Request.Context()); err != nil {
		response.Success(c, gin.H{"plans": []PlanItem{}})
		return
	}
	if h.plans == nil {
		response.Success(c, gin.H{"plans": []PlanItem{}})
		return
	}
	items, err := h.plans.Plans(c.Request.Context())
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_fetch_failed", err)
		return
	}
	if items == nil {
		items = []PlanItem{}
	}
	response.Success(c, gin.H{"plans": items})
}

// checkoutRequest 下单请求。契约兼容 body `sku` 与 `sku_id`；请求键优先读
// `Idempotency-Key` 头，body `request_key` 兜底。
type checkoutRequest struct {
	SKU        string `json:"sku"`
	SKUID      string `json:"sku_id"`
	Contact    string `json:"contact"`
	RequestKey string `json:"request_key"`
	SessionRef string `json:"session_ref"`
}

// CreateOrder 专用充值下单；开售闸门未通过时拒绝新收款。
func (h *StorefrontHandler) CreateOrder(c *gin.Context) {
	if h.orders == nil || h.gate == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	if err := h.gate.ReadyForSale(c.Request.Context()); err != nil {
		h.mapSaleGateError(c, response.CodeInternal, err)
		return
	}
	var req checkoutRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}

	code := strings.TrimSpace(req.SKU)
	skuID := strings.TrimSpace(req.SKUID)
	requestKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if requestKey == "" {
		requestKey = strings.TrimSpace(req.RequestKey)
	}
	if (code == "" && skuID == "") || requestKey == "" {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_checkout_invalid", nil)
		return
	}

	order, err := h.orders.CreateRechargeOrder(gptcontract.CheckoutInput{
		SiteID:        defaultSiteID,
		SKU:           code,
		SKUID:         skuID,
		Contact:       strings.TrimSpace(req.Contact),
		BrowserDigest: actor.BrowserDigest,
		RequestKey:    requestKey,
		SessionRef:    strings.TrimSpace(req.SessionRef),
		ClientIP:      c.ClientIP(),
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
		h.mapSaleGateError(c, 409, err)
		return
	}
	order, ok := h.resolveOrder(c)
	if !ok {
		return
	}
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}
	start, err := h.payments.StartRechargePayment(c.Request.Context(), order.ID, []byte(actor.BrowserDigest))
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
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}
	// 未授权与不存在对外统一：都按"查无此单"应答，不确认该单存在、也不触达网关（缺陷 36）。
	if err := h.payments.RecheckRechargePaymentByOrder(c.Request.Context(), order.ID, []byte(actor.BrowserDigest)); err != nil {
		switch {
		case errors.Is(err, paymentrechargeapp.ErrRechargeAccessVersion), errors.Is(err, paymentrechargeapp.ErrRechargeInvalid):
			ginutil.RespondError(c, response.CodeNotFound, "error.order_not_found", nil)
			return
		case errors.Is(err, paymentrechargeapp.ErrRechargeAttemptNotFound):
			// 归属已通过、只是本单没有待核对的在途尝试：明确告知"无需重新查询"。
			// 落成 500「支付失败」会让持单人以为渠道出问题而重复下单（复审 N5）。
			ginutil.RespondError(c, response.CodeConflict, "error.recharge_no_pending_attempt", nil)
			return
		}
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
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}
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
	// 预览必须携带最近一次 challenge 签发的 challenge_id：预览与确认绑定同一个挑战，
	// 重签后旧挑战的迟到预览不得写进新挑战上下文（缺陷 20）。
	var req struct {
		Ref         string `json:"ref"`
		ChallengeID string `json:"challenge_id"`
	}
	_ = c.ShouldBindJSON(&req)
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}
	target, err := h.authorize.PreviewGrant(c.Request.Context(), order.ID, actor,
		strings.TrimSpace(req.ChallengeID), strings.TrimSpace(req.Ref))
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
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}
	if err := h.authorize.ConfirmGrant(c.Request.Context(), order.ID, actor, strings.TrimSpace(req.ChallengeID)); err != nil {
		h.mapAuthorizeError(c, err)
		return
	}
	response.Success(c, gin.H{"confirmed": true})
}

// ChangeAccount 提交安全换号请求。任务按父订单定位，证据布尔由服务端复核本地事实生成，
// 不接受前端传入的自证标记。
func (h *StorefrontHandler) ChangeAccount(c *gin.Context) {
	if h.changes == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	order, ok := h.resolveOrder(c)
	if !ok {
		return
	}
	actor, ok := requireActor(c, defaultSiteID)
	if !ok {
		return
	}
	if err := h.changes.RequestAccountChange(c.Request.Context(), order.ID, actor); err != nil {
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

// rechargeCheckoutRejection 判断是否为买家可自行纠正的下单拒绝：只认白名单哨兵，
// 其余（数据库 / 事务 / 装配故障）一律按服务端错误处理，避免"服务端炸了却回 400 且
// 不留日志"。
func rechargeCheckoutRejection(err error) (key string, ok bool) {
	switch {
	case errors.Is(err, orderapplication.ErrRechargeSlotConflict):
		return "error.recharge_slot_conflict", true
	case errors.Is(err, application.ErrCheckoutInvalid),
		errors.Is(err, application.ErrCheckoutSKUUnsupported),
		errors.Is(err, orderapplication.ErrRechargeCheckoutInvalid),
		errors.Is(err, orderapplication.ErrRechargeSKUUnsupported),
		errors.Is(err, orderapplication.ErrRechargePlanMismatch),
		// 跨商品 / 未知 SKU 与商品不可售都是买家换个套餐或稍后再试就能纠正的输入问题，
		// 归 4xx；只有真正的持久化/装配故障才算服务端错误。
		errors.Is(err, orderapplication.ErrProductSKUInvalid),
		errors.Is(err, orderapplication.ErrProductNotAvailable),
		// 收款资格不满足（站点币种非 CNY、渠道停用/配置不全）：买家换个时间再来即可，
		// 与"商品不可售"同类归 4xx（缺陷 N20）。
		errors.Is(err, orderapplication.ErrRechargeUnavailable),
		errors.Is(err, orderapplication.ErrCardSecretInsufficient):
		return "error.recharge_checkout_invalid", true
	case errors.Is(err, orderapplication.ErrRechargeSessionUnusable):
		// 会话不存在 / 已过期 / 已消费 / 已绑他单 / 浏览器或站点不一致，对外同一提示，
		// 引导买家重新复制会话；不区分"存在但不可用"与"不存在"。
		return "error.recharge_session_not_found", true
	case errors.Is(err, orderapplication.ErrRechargeSessionRequired):
		return "error.recharge_session_invalid", true
	}
	return "", false
}

// mapOrderError 把下单用例错误映射为稳定业务码：买家可纠正类回 4xx 且不带 err（不把
// 预期拒绝记成 handler_error 噪音）；其余按服务端故障回 5xx 并保留 err 供定位。
func (h *StorefrontHandler) mapOrderError(c *gin.Context, err error) {
	if errors.Is(err, application.ErrAccessDenied) {
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", nil)
		return
	}
	if key, ok := rechargeCheckoutRejection(err); ok {
		ginutil.RespondError(c, response.CodeBadRequest, key, nil)
		return
	}
	ginutil.RespondError(c, response.CodeInternal, "error.recharge_checkout_failed", err)
}

// mapSaleGateError 把开售闸门拒绝映射为稳定业务码。"上游未提供受托授权契约"与
// "总开关关闭 / 计划性暂停 / Worker 未就绪"语义不同：前者是能力缺失，买家不可能自行
// 纠正，必须与暂不可用分开返回，便于前端展示与排障（缺陷 02）。
func (h *StorefrontHandler) mapSaleGateError(c *gin.Context, status int, err error) {
	if errors.Is(err, application.ErrSaleAuthorizationUnavailable) {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_authorization_unavailable", err)
		return
	}
	ginutil.RespondError(c, status, "error.recharge_not_ready", err)
}

// mapPaymentError 把支付发起错误映射为稳定业务码：预期 4xx 不带 err，服务端失败保留。
func (h *StorefrontHandler) mapPaymentError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, application.ErrAccessDenied):
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", nil)
	default:
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_payment_failed", err)
	}
}

// mapAuthorizeError 把授权 / 换号用例错误按四类映射为稳定业务码：归属或状态不允许、
// 客户端可自行纠正的挑战失效、授权目标不符、上游暂不可用。客户端可纠正类按 4xx 返回且
// 不带 err（避免把预期拒绝记成 handler_error 噪音），服务端类保留 err 便于定位。
func (h *StorefrontHandler) mapAuthorizeError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, application.ErrAccessDenied), errors.Is(err, application.ErrChangeAccountDenied):
		// 归属、冻结、代次与在途证据不满足统一按无权处理，不区分具体原因以免探测。
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_access_denied", nil)
	case errors.Is(err, application.ErrChallengeInvalid):
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_challenge_invalid", nil)
	case errors.Is(err, gptcontract.ErrGrantInvalid), errors.Is(err, gptcontract.ErrGrantExpired):
		// 授权引用本身不合法或过期：买家可换一条引用重试，属客户端可纠正类。
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_grant_invalid", nil)
	case errors.Is(err, gptcontract.ErrGrantTargetMismatch), errors.Is(err, gptcontract.ErrGrantUncomparable):
		ginutil.RespondError(c, response.CodeForbidden, "error.recharge_grant_target_mismatch", nil)
	case errors.Is(err, application.ErrAuthorizationUnavailable),
		errors.Is(err, gptcontract.ErrMerchantGrantNotConfigured),
		errors.Is(err, gptcontract.ErrMerchantNotConfigured):
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_authorization_unavailable", err)
	default:
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_authorize_failed", err)
	}
}

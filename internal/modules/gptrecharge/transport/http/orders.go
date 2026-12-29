package gpthttp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/dujiao-next/internal/constants"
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

// RechargePaymentModeService 支持按设备交互模式发起支付 / 刷新二维码的扩展端口。
// 独立于 RechargePaymentService，避免破坏既有桩实现与旧调用方。
type RechargePaymentModeService interface {
	StartRechargePaymentWithMode(ctx context.Context, orderID uint, browserDigest []byte, interactionMode string, forceNew bool) (paymentcontract.PaymentStart, error)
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
	// Available 为该 SKU 当前可外发的内部卡张数（available 且未隔离）；售罄条目照常返回，
	// 只把 Saleable 置 false，前端据此置灰而不是把套餐从目录里丢掉。
	Available int64 `json:"available"`
}

// PlanCatalog 套餐目录读取窄端口；按商品与 SKU 快照返回可售条目。
type PlanCatalog interface {
	// Plans 返回可购买套餐。planQuery 为前台可选的套餐查询（如内部测试档 mock001）；
	// 空串/非法查询走默认公开目录，始终不包含内部测试 SKU。
	Plans(ctx context.Context, planQuery string) ([]PlanItem, error)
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
	access   *Handler
	orders   CheckoutOrderService
	payments RechargePaymentService
	gate     SaleGate
	plans    PlanCatalog
	resolver OrderResolver
	secret   string
}

// NewStorefrontHandler 构造前台处理器；各服务缺省时对应入口按停卖拒绝。
func NewStorefrontHandler(
	access *Handler,
	orders CheckoutOrderService,
	payments RechargePaymentService,
	gate SaleGate,
	plans PlanCatalog,
	resolver OrderResolver,
	secret string,
) *StorefrontHandler {
	return &StorefrontHandler{
		access:   access,
		orders:   orders,
		payments: payments,
		gate:     gate,
		plans:    plans,
		resolver: resolver,
		secret:   secret,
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
	planQuery := strings.TrimSpace(c.Query("plan"))
	items, err := h.plans.Plans(c.Request.Context(), planQuery)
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

type rechargePayRequest struct {
	InteractionMode string `json:"interaction_mode"`
	ForceNew        bool   `json:"force_new"`
}

// Pay 为充值父单发起（或复用）支付尝试。停售时停止一切新收款，
// 包括为既有未付订单发起支付；回调 / 查单 / 退款不过此闸。
// 可选 body 指定 interaction_mode（qr/redirect）和 force_new（刷新二维码）：
// 渠道仍由服务端按充值收款规则筛选，客户端不能指定渠道/金额/支付状态。
func (h *StorefrontHandler) Pay(c *gin.Context) {
	if h.payments == nil || h.gate == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	if err := h.gate.ReadyForSale(c.Request.Context()); err != nil {
		h.mapSaleGateError(c, 409, err)
		return
	}
	var req rechargePayRequest
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
			return
		}
	}
	mode := strings.ToLower(strings.TrimSpace(req.InteractionMode))
	if mode != "" && mode != constants.PaymentInteractionQR && mode != constants.PaymentInteractionRedirect {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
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
	var start paymentcontract.PaymentStart
	var err error
	if mode != "" || req.ForceNew {
		if modeService, ok := h.payments.(RechargePaymentModeService); ok {
			start, err = modeService.StartRechargePaymentWithMode(c.Request.Context(), order.ID, []byte(actor.BrowserDigest), mode, req.ForceNew)
		} else {
			start, err = h.payments.StartRechargePayment(c.Request.Context(), order.ID, []byte(actor.BrowserDigest))
		}
	} else {
		start, err = h.payments.StartRechargePayment(c.Request.Context(), order.ID, []byte(actor.BrowserDigest))
	}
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
	case errors.Is(err, orderapplication.ErrCardSecretInsufficient):
		// 库存不足与参数无效分开报：前端按"暂时无库存"就地提示并禁用按钮，而不是当成
		// 填错表单。事务已整体回滚，不建单不占卡。
		return "error.recharge_stock_unavailable", true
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
		errors.Is(err, orderapplication.ErrRechargeUnavailable):
		return "error.recharge_checkout_invalid", true
	case errors.Is(err, orderapplication.ErrRechargeSessionUnusable),
		errors.Is(err, gptcontract.ErrSessionNotFound):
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
	switch {
	case errors.Is(err, gptcontract.ErrAccountCheckUnavailable):
		// 核验不可用（含核验被运维关闭）：fail-closed 拒售，且回真实 HTTP 503 —— 这是全站
		// "HTTP 200 + body status_code" 约定的唯一破例，让调用方与网关都能看出是依赖不可用。
		// 属预期拒绝，不带 err 记 handler_error 噪音。
		ginutil.RespondStatusError(c, http.StatusServiceUnavailable,
			response.CodeServiceUnavailable, "error.recharge_account_check_unavailable", nil)
		return
	case errors.Is(err, orderapplication.ErrRechargeOrderAlreadyPaid):
		ginutil.RespondError(c, response.CodeConflict, "error.recharge_order_already_paid", nil)
		return
	case errors.Is(err, orderapplication.ErrRechargeRecheckUnavailable):
		ginutil.RespondError(c, response.CodeConflict, "error.recharge_recheck_unavailable", nil)
		return
	case errors.Is(err, gptcontract.ErrAccountActiveSubscription):
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_account_active_subscription", nil)
		return
	case errors.Is(err, gptcontract.ErrAccountStatusUnknown):
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_account_status_unknown", nil)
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
	case errors.Is(err, paymentrechargeapp.ErrRechargeReservedMissing):
		// 预留卡已失效：订单还在，买家返回订单页重新发起支付即可，不属服务端故障。
		ginutil.RespondError(c, response.CodeConflict, "error.recharge_reserved_missing", nil)
	default:
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_payment_failed", err)
	}
}

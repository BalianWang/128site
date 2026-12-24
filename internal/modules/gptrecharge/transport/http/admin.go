package gpthttp

import (
	"context"
	"strconv"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"

	"github.com/gin-gonic/gin"
)

// AdminReadStore 后台复核只读端口。
type AdminReadStore interface {
	GetTaskByID(id uint) (*gptdomain.Task, error)
	ListTasks(afterID uint, limit int) ([]*gptdomain.Task, error)
	ListReceipts(afterID uint, limit int) ([]*gptdomain.Receipt, error)
	ListReceiptsByOrderID(orderID uint) ([]*gptdomain.Receipt, error)
}

// RechargeRefundService 充值退款编排窄端口。
type RechargeRefundService interface {
	BeginRefund(receiptID, adminID uint) (string, error)
	ConfirmRefund(receiptID, adminID uint, proof gptcontract.RefundProof) error
	RecordReversal(receiptID, adminID uint, proof gptcontract.RefundProof) error
	ResolveUnpaidRefund(receiptID, adminID uint, proof gptcontract.RefundProof) error
}

// RechargeQueryService 后台主动补查窄端口；按任务 ID 触发单次上游查询。
type RechargeQueryService interface {
	Poll(ctx context.Context, taskID uint, attempt uint64) error
}

// AdminHandler 订阅充值后台入口（订单 / 收款行 / 退款）。
type AdminHandler struct {
	store   AdminReadStore
	refunds RechargeRefundService
	query   RechargeQueryService
}

// NewAdminHandler 构造后台处理器；缺服务时对应入口按停卖拒绝。
func NewAdminHandler(store AdminReadStore, refunds RechargeRefundService, query RechargeQueryService) *AdminHandler {
	return &AdminHandler{store: store, refunds: refunds, query: query}
}

// ListTasks 分页列出充值任务（support / integration / finance 只读）。
func (h *AdminHandler) ListTasks(c *gin.Context) {
	if h.store == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	afterID, _ := strconv.ParseUint(strings.TrimSpace(c.Query("after_id")), 10, 64)
	tasks, err := h.store.ListTasks(uint(afterID), 50)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_fetch_failed", err)
		return
	}
	response.Success(c, taskViews(tasks))
}

// GetTask 按主键读取任务详情；联系方式默认掩码。
func (h *AdminHandler) GetTask(c *gin.Context) {
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	response.Success(c, taskView(task, false))
}

// RevealContact 留痕读取联系方式；当前版本仅返回掩码，完整解密归后续授权审计。
func (h *AdminHandler) RevealContact(c *gin.Context) {
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	adminID := c.GetUint("admin_id")
	_ = adminID // 审计留痕由应用层事件记录；传输层仅解析经办人
	response.Success(c, taskView(task, true))
}

// Query 主动向上游补查单笔任务（integration）。
func (h *AdminHandler) Query(c *gin.Context) {
	if h.query == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	if err := h.query.Poll(c.Request.Context(), task.ID, uint64(task.AttemptNo)); err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_query_failed", err)
		return
	}
	response.Success(c, gin.H{"queried": true})
}

// Review 登记人工复核结论（integration）。当前版本仅回写复核留证占位。
func (h *AdminHandler) Review(c *gin.Context) {
	if _, ok := h.loadTask(c); !ok {
		return
	}
	var req struct {
		Reason      string `json:"reason"`
		EvidenceRef string `json:"evidence_ref"`
	}
	_ = c.ShouldBindJSON(&req)
	response.Success(c, gin.H{"reviewed": true})
}

// ListReceipts 分页列出收款行（finance）。
func (h *AdminHandler) ListReceipts(c *gin.Context) {
	if h.store == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	afterID, _ := strconv.ParseUint(strings.TrimSpace(c.Query("after_id")), 10, 64)
	receipts, err := h.store.ListReceipts(uint(afterID), 50)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_fetch_failed", err)
		return
	}
	response.Success(c, receiptViews(receipts))
}

// BeginRefund 认领收款行退款（finance）。
func (h *AdminHandler) BeginRefund(c *gin.Context) {
	h.withRefund(c, func(receiptID, adminID uint) (string, error) {
		return h.refunds.BeginRefund(receiptID, adminID)
	})
}

// ConfirmRefund 渠道退款到账落账（finance）。
func (h *AdminHandler) ConfirmRefund(c *gin.Context) {
	h.withRefundProof(c, func(receiptID, adminID uint, proof gptcontract.RefundProof) error {
		return h.refunds.ConfirmRefund(receiptID, adminID, proof)
	})
}

// RecordReversal 登记渠道外部冲正（finance）。
func (h *AdminHandler) RecordReversal(c *gin.Context) {
	h.withRefundProof(c, func(receiptID, adminID uint, proof gptcontract.RefundProof) error {
		return h.refunds.RecordReversal(receiptID, adminID, proof)
	})
}

// ResolveUnpaidRefund 未决退款确证未退后解冻（finance）。
func (h *AdminHandler) ResolveUnpaidRefund(c *gin.Context) {
	h.withRefundProof(c, func(receiptID, adminID uint, proof gptcontract.RefundProof) error {
		return h.refunds.ResolveUnpaidRefund(receiptID, adminID, proof)
	})
}

func (h *AdminHandler) withRefund(c *gin.Context, fn func(receiptID, adminID uint) (string, error)) {
	if h.refunds == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	receiptID, ok := h.loadReceiptID(c)
	if !ok {
		return
	}
	requestNo, err := fn(receiptID, c.GetUint("admin_id"))
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_refund_failed", err)
		return
	}
	response.Success(c, gin.H{"refund_request_no": requestNo})
}

func (h *AdminHandler) withRefundProof(c *gin.Context, fn func(receiptID, adminID uint, proof gptcontract.RefundProof) error) {
	if h.refunds == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	receiptID, ok := h.loadReceiptID(c)
	if !ok {
		return
	}
	var req struct {
		RefundRequestNo   string  `json:"refund_request_no"`
		OriginalTradeNo   string  `json:"original_trade_no"`
		Amount            string  `json:"amount"`
		Currency          string  `json:"currency"`
		ChannelRefundNo   *string `json:"channel_refund_no"`
		EvidenceRef       string  `json:"evidence_ref"`
		ChannelTerminated bool    `json:"channel_terminated"`
		TerminationRef    string  `json:"termination_ref"`
	}
	_ = c.ShouldBindJSON(&req)
	proof := gptcontract.RefundProof{
		RefundRequestNo:   strings.TrimSpace(req.RefundRequestNo),
		OperatorID:        c.GetUint("admin_id"),
		OriginalTradeNo:   strings.TrimSpace(req.OriginalTradeNo),
		Currency:          strings.ToUpper(strings.TrimSpace(req.Currency)),
		VerifiedAt:        time.Now().UTC(),
		ChannelRefundNo:   req.ChannelRefundNo,
		EvidenceRef:       strings.TrimSpace(req.EvidenceRef),
		ChannelTerminated: req.ChannelTerminated,
		TerminationRef:    strings.TrimSpace(req.TerminationRef),
	}
	if err := fn(receiptID, c.GetUint("admin_id"), proof); err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_refund_failed", err)
		return
	}
	response.Success(c, gin.H{"processed": true})
}

func (h *AdminHandler) loadTask(c *gin.Context) (*gptdomain.Task, bool) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id == 0 {
		ginutil.RespondError(c, response.CodeBadRequest, "error.order_not_found", nil)
		return nil, false
	}
	task, err := h.store.GetTaskByID(uint(id))
	if err != nil || task == nil {
		ginutil.RespondError(c, response.CodeNotFound, "error.order_not_found", nil)
		return nil, false
	}
	return task, true
}

func (h *AdminHandler) loadReceiptID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id == 0 {
		ginutil.RespondError(c, response.CodeBadRequest, "error.order_not_found", nil)
		return 0, false
	}
	return uint(id), true
}

func taskViews(tasks []*gptdomain.Task) []gin.H {
	views := make([]gin.H, 0, len(tasks))
	for _, task := range tasks {
		views = append(views, taskView(task, false))
	}
	return views
}

func taskView(task *gptdomain.Task, revealContact bool) gin.H {
	if task == nil {
		return gin.H{}
	}
	contact := "••••"
	if revealContact && strings.TrimSpace(task.Contact) != "" {
		contact = maskContact(task.Contact)
	}
	return gin.H{
		"id":              task.ID,
		"parent_order_id": task.ParentOrderID,
		"child_order_id":  task.ChildOrderID,
		"status":          task.Status,
		"reason":          task.Reason,
		"attempt_no":      task.AttemptNo,
		"merchant_id":     task.MerchantID,
		"upstream_uuid":   task.UpstreamUUID,
		"contact":         contact,
		"frozen_reason":   task.FrozenReason,
		"created_at":      task.CreatedAt,
	}
}

func receiptViews(receipts []*gptdomain.Receipt) []gin.H {
	views := make([]gin.H, 0, len(receipts))
	for _, receipt := range receipts {
		if receipt == nil {
			continue
		}
		views = append(views, gin.H{
			"id":                receipt.ID,
			"provider":          receipt.Provider,
			"merchant_account":  receipt.MerchantAccount,
			"channel_trade_no":  receipt.ChannelTradeNo,
			"gateway_order_no":  receipt.GatewayOrderNo,
			"payment_id":        receipt.PaymentID,
			"order_id":          receipt.OrderID,
			"amount":            receipt.Amount,
			"currency":          receipt.Currency,
			"disposition":       receipt.Disposition,
			"evidence_source":   receipt.EvidenceSource,
			"proof_kind":        receipt.ProofKind,
			"refund_request_no": receipt.RefundRequestNo,
			"channel_refund_no": receipt.ChannelRefundNo,
			"created_at":        receipt.CreatedAt,
		})
	}
	return views
}

func maskContact(contact string) string {
	contact = strings.TrimSpace(contact)
	if len(contact) <= 3 {
		return "•••"
	}
	return contact[:2] + "••••" + contact[len(contact)-2:]
}

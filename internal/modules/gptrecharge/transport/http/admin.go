package gpthttp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

// AdminReadStore 后台复核只读端口。
type AdminReadStore interface {
	GetTaskByID(id uint) (*gptdomain.Task, error)
	ListTasks(afterID uint, limit int) ([]*gptdomain.Task, error)
	ListReceipts(afterID uint, limit int) ([]*gptdomain.Receipt, error)
	ListReceiptsByOrderID(orderID uint) ([]*gptdomain.Receipt, error)
}

// ContactRevealer 联系方式解密窄端口；仅后台授权审计场景调用。
type ContactRevealer interface {
	DecryptContactCiphertext(ciphertext string) (string, error)
}

// AuditRecord 明文查看审计条目（传输层窄结构）。
type AuditRecord struct {
	OperatorAdminID uint
	TargetID        uint
	Action          string
	Object          string
	Method          string
	SourceIP        string
	Detail          jsonmap.JSON
}

// AuditRecorder 审计留痕窄端口；写入失败必须向上返回错误由调用方 fail-closed。
type AuditRecorder interface {
	RecordContactReveal(entry AuditRecord) error
}

// ReviewService 后台人工复核结论落账窄端口。
type ReviewService interface {
	RecordReview(taskID uint, reason, evidenceRef, operator string) error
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

// OrderPaidAtReader 按父订单 ID 读取支付时间（只读）；供后台待跟进标记实时计算，不落库状态。
type OrderPaidAtReader interface {
	GetOrderPaidAt(orderID uint) (*time.Time, error)
}

// followUpThreshold 付款后超过该时长仍等待授权即标为待跟进；按 paid_at 实时计算。
const followUpThreshold = 3 * time.Hour

// AdminHandler 订阅充值后台入口（订单 / 收款行 / 退款）。
type AdminHandler struct {
	store    AdminReadStore
	paidAt   OrderPaidAtReader
	revealer ContactRevealer
	auditor  AuditRecorder
	refunds  RechargeRefundService
	query    RechargeQueryService
	reviews  ReviewService
}

// NewAdminHandler 构造后台处理器；缺服务时对应入口按停卖拒绝。
func NewAdminHandler(store AdminReadStore, paidAt OrderPaidAtReader, revealer ContactRevealer, auditor AuditRecorder,
	refunds RechargeRefundService, query RechargeQueryService, reviews ReviewService) *AdminHandler {
	return &AdminHandler{store: store, paidAt: paidAt, revealer: revealer, auditor: auditor,
		refunds: refunds, query: query, reviews: reviews}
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
	now := time.Now().UTC()
	views := make([]gin.H, 0, len(tasks))
	for _, task := range tasks {
		views = append(views, taskView(task, h.paidAtOf(task), now))
	}
	response.Success(c, views)
}

// GetTask 按主键读取任务详情；联系方式默认掩码。
func (h *AdminHandler) GetTask(c *gin.Context) {
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	response.Success(c, taskView(task, h.paidAtOf(task), time.Now().UTC()))
}

// paidAtOf 按父订单 ID 读取支付时间；缺读取端口 / 无父单 / 查询失败一律返回 nil（不抛错）。
func (h *AdminHandler) paidAtOf(task *gptdomain.Task) *time.Time {
	if task == nil || task.ParentOrderID == nil || h.paidAt == nil {
		return nil
	}
	paidAt, err := h.paidAt.GetOrderPaidAt(*task.ParentOrderID)
	if err != nil {
		return nil
	}
	return paidAt
}

// RevealContact 留痕读取联系方式明文：先落审计，审计失败 / 解密失败一律
// fail-closed 返回错误，响应绝不携带明文。默认接口仍走掩码。
func (h *AdminHandler) RevealContact(c *gin.Context) {
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	adminID := c.GetUint("admin_id")
	if adminID == 0 || h.auditor == nil || h.revealer == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_reveal_failed", nil)
		return
	}
	entry := AuditRecord{
		OperatorAdminID: adminID,
		TargetID:        task.ID,
		Action:          "gpt_recharge.contact_reveal",
		Object:          fmt.Sprintf("gpt_recharge/task/%d", task.ID),
		Method:          c.Request.Method,
		SourceIP:        c.ClientIP(),
		Detail:          jsonmap.JSON{"parent_order_id": task.ParentOrderID},
	}
	if err := h.auditor.RecordContactReveal(entry); err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_reveal_failed", err)
		return
	}
	plaintext, err := h.revealer.DecryptContactCiphertext(task.ContactCiphertext)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_reveal_failed", err)
		return
	}
	response.Success(c, gin.H{"contact": plaintext})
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

// Review 登记人工复核结论并落账（integration）；非法状态 / 空结论拒绝。
func (h *AdminHandler) Review(c *gin.Context) {
	if h.reviews == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	var req struct {
		Reason      string `json:"reason"`
		EvidenceRef string `json:"evidence_ref"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Reason) == "" {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	operator := fmt.Sprintf("admin:%d", c.GetUint("admin_id"))
	if err := h.reviews.RecordReview(task.ID, req.Reason, req.EvidenceRef, operator); err != nil {
		if errors.Is(err, gptcontract.ErrReviewInvalid) {
			ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_status_invalid", err)
			return
		}
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_review_failed", err)
		return
	}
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

	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	amountDec, err := decimal.NewFromString(strings.TrimSpace(req.Amount))
	if strings.TrimSpace(req.Amount) == "" || err != nil ||
		amountDec.IsZero() || amountDec.IsNegative() || currency == "" {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	proof := gptcontract.RefundProof{
		RefundRequestNo:   strings.TrimSpace(req.RefundRequestNo),
		OperatorID:        c.GetUint("admin_id"),
		OriginalTradeNo:   strings.TrimSpace(req.OriginalTradeNo),
		Amount:            money.FromDecimal(amountDec),
		Currency:          currency,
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

func taskView(task *gptdomain.Task, paidAt *time.Time, now time.Time) gin.H {
	if task == nil {
		return gin.H{}
	}
	contact := "••••"
	var paidAtJSON any
	if paidAt != nil {
		paidAtJSON = paidAt.UTC()
	}
	// 满 3 小时仍等待授权 → 待跟进；按 paid_at 实时计算，不落库状态。
	needsFollowUp := paidAt != nil &&
		task.Status == gptdomain.StatusAwaitingAuth &&
		now.Sub(paidAt.UTC()) >= followUpThreshold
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
		"paid_at":         paidAtJSON,
		"needs_follow_up": needsFollowUp,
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

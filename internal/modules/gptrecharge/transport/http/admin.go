package gpthttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/i18n"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/gin-gonic/gin"
)

// AdminReadStore 后台复核只读端口。
type AdminReadStore interface {
	GetTaskByID(id uint) (*gptdomain.Task, error)
	ListTasksFiltered(filter gptcontract.TaskListFilter) ([]*gptdomain.Task, int64, error)
	ListReceiptsFiltered(filter gptcontract.ReceiptListFilter) ([]*gptdomain.Receipt, int64, error)
	ListReceiptsByOrderID(orderID uint) ([]*gptdomain.Receipt, error)
	ListTasksByParentOrderIDs(orderIDs []uint) ([]*gptdomain.Task, error)
}

// OrderSummary 订单展示快照，供后台任务 / 收款行列表补挂只读字段。
type OrderSummary struct {
	OrderNo  string
	SKUCode  string
	Amount   string
	Currency string
	PaidAt   *time.Time
}

// OrderSummaryReader 按父订单 ID 批量读取订单展示快照；一次 IN 查询，避免列表内 N+1 回查。
type OrderSummaryReader interface {
	GetOrderSummariesByIDs(orderIDs []uint) (map[uint]OrderSummary, error)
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

// SessionAdminSource 后台会话只读事实端口：列表批量脱敏事实 + 二次确认后单笔查看。
// 实现侧只吐出掩码 / 受控 PII，令牌与密文原文绝不带出传输层。
type SessionAdminSource interface {
	ListSessionFacts(ctx context.Context, orderIDs []uint) ([]gptcontract.SessionFact, error)
	RevealForAdmin(ctx context.Context, orderID uint) (gptcontract.SessionReveal, error)
}

// ReviewService 后台人工复核结论落账窄端口。
type ReviewService interface {
	RecordReview(taskID uint, reason, evidenceRef, operator string) error
}

// RefundDecisionService 退款裁决登记窄端口：明确失败冻结经裁决后才允许认领退款。
type RefundDecisionService interface {
	RecordRefundDecision(taskID, receiptID uint, evidenceRef, operator string) error
}

// RechargeRefundService 充值退款编排窄端口。
type RechargeRefundService interface {
	BeginRefund(receiptID, adminID uint) (string, error)
	ConfirmRefund(receiptID, adminID uint, proof gptcontract.RefundProof) error
	RecordReversal(receiptID, adminID uint, proof gptcontract.RefundProof) error
	ResolveUnpaidRefund(receiptID, adminID uint, proof gptcontract.RefundProof) error
}

// RechargeQueryService 后台主动补查窄端口；按任务 ID 触发单次上游查询。
// 在途任务走 Poll（可推进状态）；转人工 / 冻结任务只能走 Requery（只查原请求、只留证据）。
type RechargeQueryService interface {
	Poll(ctx context.Context, taskID uint, attempt uint64) error
	Requery(ctx context.Context, taskID uint, attempt uint64) (gptcontract.RequeryConclusion, error)
	// LatestRequery 回读最近一次只读补查的脱敏结论（详情页回读用）；没有留痕时 ok=false。
	LatestRequery(taskID uint) (gptcontract.RequeryConclusion, bool, error)
}

// BreakerAdminService 熔断后台只读与受权人工恢复窄端口。返回视图不含凭据 / 邮箱 /
// 卡密 / 上游自由文本。
type BreakerAdminService interface {
	Status() (gptcontract.BreakerView, error)
	Recover(adminID uint, reason string) (gptcontract.BreakerView, error)
}

// SaleSwitchAdminService 开售开关后台只读与受权变更窄端口。返回视图不含凭据 /
// 邮箱 / 卡密 / 上游自由文本。
type SaleSwitchAdminService interface {
	State() (gptcontract.SaleSwitchView, error)
	Set(adminID uint, enabled bool, reason string) (gptcontract.SaleSwitchView, error)
}

// followUpThreshold 付款后超过该时长仍等待授权即标为待跟进；按 paid_at 实时计算。
const followUpThreshold = 3 * time.Hour

// AdminHandler 订阅充值后台入口（订单 / 收款行 / 退款）。
type AdminHandler struct {
	store      AdminReadStore
	orders     OrderSummaryReader
	revealer   ContactRevealer
	auditor    AuditRecorder
	refunds    RechargeRefundService
	query      RechargeQueryService
	reviews    ReviewService
	decisions  RefundDecisionService
	sessions   SessionAdminSource
	breaker    BreakerAdminService
	saleSwitch SaleSwitchAdminService
}

// NewAdminHandler 构造后台处理器；缺服务时对应入口按停卖拒绝。
func NewAdminHandler(store AdminReadStore, orders OrderSummaryReader, revealer ContactRevealer, auditor AuditRecorder,
	refunds RechargeRefundService, query RechargeQueryService, reviews ReviewService, decisions RefundDecisionService,
	sessions SessionAdminSource, breaker BreakerAdminService, saleSwitch SaleSwitchAdminService) *AdminHandler {
	return &AdminHandler{store: store, orders: orders, revealer: revealer, auditor: auditor,
		refunds: refunds, query: query, reviews: reviews, decisions: decisions, sessions: sessions, breaker: breaker,
		saleSwitch: saleSwitch}
}

// overdueBeforeFilter 解析 `overdue=1`：返回按父单不可变 paid_at 计算的 3 小时截止时点；
// 不带该参数或值非 1 时返回 nil，列表行为与既有口径一致。
func overdueBeforeFilter(c *gin.Context) *time.Time {
	if strings.TrimSpace(c.Query("overdue")) != "1" {
		return nil
	}
	cutoff := time.Now().UTC().Add(-followUpThreshold)
	return &cutoff
}

// ListTasks 分页列出充值任务（support / integration / finance 只读）。
// 筛选：status / contact（按联系方式检索索引精确匹配）/ created_from / created_to（闭区间，RFC3339）。
func (h *AdminHandler) ListTasks(c *gin.Context) {
	if h.store == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	page, pageSize := parsePaging(c)
	createdFrom, createdTo, ok := parseTimeRange(c)
	if !ok {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	filter := gptcontract.TaskListFilter{
		TenantID:      defaultSiteID,
		Status:        strings.TrimSpace(c.Query("status")),
		Contact:       strings.TrimSpace(c.Query("contact")),
		CreatedFrom:   createdFrom,
		CreatedTo:     createdTo,
		OverdueBefore: overdueBeforeFilter(c),
		Page:          page,
		PageSize:      pageSize,
	}
	tasks, total, err := h.store.ListTasksFiltered(filter)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_fetch_failed", err)
		return
	}
	summaries := h.batchOrderSummaries(parentOrderIDs(tasks))
	facts := h.batchSessionFacts(c.Request.Context(), parentOrderIDs(tasks))
	now := time.Now().UTC()
	views := make([]gin.H, 0, len(tasks))
	for _, task := range tasks {
		views = append(views, taskView(task, summaries[parentOrderID(task)], facts[parentOrderID(task)], now))
	}
	response.SuccessWithPage(c, views, response.BuildPagination(page, pageSize, total))
}

// GetTask 按主键读取任务详情；联系方式默认掩码。
func (h *AdminHandler) GetTask(c *gin.Context) {
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	summaries := h.batchOrderSummaries([]uint{parentOrderID(task)})
	facts := h.batchSessionFacts(c.Request.Context(), []uint{parentOrderID(task)})
	view := taskView(task, summaries[parentOrderID(task)], facts[parentOrderID(task)], time.Now().UTC())
	// 详情页回读最近一次只读补查结论：刷新后仍能看到"上次查到了什么"，而不是只剩
	// 一次性的弹窗。取不到就留空，不猜结论（缺陷 5 / S04）。
	if h.query != nil {
		if conclusion, ok, err := h.query.LatestRequery(task.ID); err == nil && ok {
			view["last_requery"] = conclusion
		}
	}
	response.Success(c, view)
}

// parsePaging 解析 page / page_size；页码 ≥1，页大小默认 20、上限 100，越界收敛。
func parsePaging(c *gin.Context) (int, int) {
	page, _ := strconv.ParseInt(strings.TrimSpace(c.Query("page")), 10, 64)
	pageSize, _ := strconv.ParseInt(strings.TrimSpace(c.Query("page_size")), 10, 64)
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return int(page), int(pageSize)
}

// parseTimeRange 解析 created_from / created_to（RFC3339，闭区间）；任一非法返回 false。
func parseTimeRange(c *gin.Context) (*time.Time, *time.Time, bool) {
	var from, to *time.Time
	if raw := strings.TrimSpace(c.Query("created_from")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, nil, false
		}
		from = &t
	}
	if raw := strings.TrimSpace(c.Query("created_to")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, nil, false
		}
		to = &t
	}
	return from, to, true
}

func parentOrderID(task *gptdomain.Task) uint {
	if task == nil || task.ParentOrderID == nil {
		return 0
	}
	return *task.ParentOrderID
}

func parentOrderIDs(tasks []*gptdomain.Task) []uint {
	ids := make([]uint, 0, len(tasks))
	for _, task := range tasks {
		if id := parentOrderID(task); id != 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

// batchOrderSummaries 一次批量读取订单展示快照；端口缺失 / 批量查询失败返回空表，
// 列表不因此整体失败。
func (h *AdminHandler) batchOrderSummaries(ids []uint) map[uint]OrderSummary {
	if h.orders == nil || len(ids) == 0 {
		return map[uint]OrderSummary{}
	}
	summaries, err := h.orders.GetOrderSummariesByIDs(ids)
	if err != nil {
		return map[uint]OrderSummary{}
	}
	if summaries == nil {
		return map[uint]OrderSummary{}
	}
	return summaries
}

// batchSessionFacts 按父订单 ID 批量回读会话脱敏事实；端口缺失 / 查询失败返回空表，
// 列表不因此整体失败（事实字段回落到 null）。
func (h *AdminHandler) batchSessionFacts(ctx context.Context, orderIDs []uint) map[uint]gptcontract.SessionFact {
	if h.sessions == nil || len(orderIDs) == 0 {
		return map[uint]gptcontract.SessionFact{}
	}
	facts, err := h.sessions.ListSessionFacts(ctx, orderIDs)
	if err != nil {
		return map[uint]gptcontract.SessionFact{}
	}
	byOrder := make(map[uint]gptcontract.SessionFact, len(facts))
	for _, fact := range facts {
		byOrder[fact.OrderID] = fact
	}
	return byOrder
}

// batchTasksByParent 按父订单 ID 批量反查任务，供收款行补挂嵌套任务视图。
func (h *AdminHandler) batchTasksByParent(orderIDs []uint) map[uint]*gptdomain.Task {
	if h.store == nil || len(orderIDs) == 0 {
		return map[uint]*gptdomain.Task{}
	}
	tasks, err := h.store.ListTasksByParentOrderIDs(orderIDs)
	if err != nil {
		return map[uint]*gptdomain.Task{}
	}
	by := make(map[uint]*gptdomain.Task, len(tasks))
	for _, task := range tasks {
		if id := parentOrderID(task); id != 0 {
			by[id] = task
		}
	}
	return by
}

// RevealContact 留痕读取联系方式明文：二次确认后先落审计，审计失败 / 解密失败一律
// fail-closed 返回错误，响应绝不携带明文。默认接口仍走掩码。缺 X-Confirm-Reveal: 1
// → 428，语义与 RevealSession 对齐。
func (h *AdminHandler) RevealContact(c *gin.Context) {
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	if strings.TrimSpace(c.GetHeader("X-Confirm-Reveal")) != "1" {
		response.ErrorWithHTTPStatus(c, http.StatusPreconditionRequired, response.CodeBadRequest,
			i18n.T(i18n.ResolveLocale(c), "error.recharge_contact_confirm_required"))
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

// RevealSession 后台二次确认后只读会话脱敏事实：仅邮箱为受控 PII，令牌与密文绝不回传。
// 缺 X-Confirm-Reveal: 1 → 428；密文已擦除 / 无绑定会话 → 410（仍记一条被拒查看审计）。
// 审计只记指纹，不记邮箱 / 账号 / 令牌原文。
func (h *AdminHandler) RevealSession(c *gin.Context) {
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	if strings.TrimSpace(c.GetHeader("X-Confirm-Reveal")) != "1" {
		response.ErrorWithHTTPStatus(c, http.StatusPreconditionRequired, response.CodeBadRequest,
			i18n.T(i18n.ResolveLocale(c), "error.recharge_session_confirm_required"))
		return
	}
	adminID := c.GetUint("admin_id")
	if adminID == 0 || h.auditor == nil || h.sessions == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_session_failed", nil)
		return
	}
	orderID := parentOrderID(task)
	info, err := h.sessions.RevealForAdmin(c.Request.Context(), orderID)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_session_failed", err)
		return
	}
	entry := AuditRecord{
		OperatorAdminID: adminID,
		TargetID:        task.ID,
		Action:          "recharge_session_reveal",
		Object:          fmt.Sprintf("gpt_recharge/session/%d", task.ID),
		Method:          c.Request.Method,
		SourceIP:        c.ClientIP(),
		Detail:          jsonmap.JSON{"parent_order_id": orderID},
	}
	if !info.Revealable {
		entry.Detail["rejected"] = true
		if err := h.auditor.RecordContactReveal(entry); err != nil {
			ginutil.RespondError(c, response.CodeInternal, "error.recharge_session_failed", err)
			return
		}
		response.ErrorWithHTTPStatus(c, http.StatusGone, response.CodeNotFound,
			i18n.T(i18n.ResolveLocale(c), "error.recharge_session_already_erased"))
		return
	}
	entry.Detail["fingerprint"] = info.Fingerprint
	if err := h.auditor.RecordContactReveal(entry); err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_session_failed", err)
		return
	}
	c.Header("Cache-Control", "no-store")
	response.Success(c, gin.H{
		"session_state":        info.State,
		"email":                info.Email,
		"account":              info.AccountID,
		"erased_at":            info.ErasedAt,
		"evidence_fingerprint": info.Fingerprint,
		"revealable":           true,
	})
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
	// 已冻结 / 转人工的任务没有可推进的状态，只能补查原请求取证（缺陷 22）：
	// 补查不落账、不换卡、不退款、不放卡，证据交人工复核裁决。
	var conclusion *gptcontract.RequeryConclusion
	if task.FrozenReason != "" || task.Status == gptdomain.StatusManualReview {
		got, err := h.query.Requery(c.Request.Context(), task.ID, uint64(task.AttemptNo))
		if err != nil {
			ginutil.RespondError(c, response.CodeInternal, "error.recharge_query_failed", err)
			return
		}
		// 只读补查的结论直接回给后台：查到了什么（未查到 / 结果冲突 / 上游称成功）
		// 是人工裁决的依据，不能只留在日志与告警里（缺陷 5 / S04）。
		conclusion = &got
	} else {
		if err := h.query.Poll(c.Request.Context(), task.ID, uint64(task.AttemptNo)); err != nil {
			ginutil.RespondError(c, response.CodeInternal, "error.recharge_query_failed", err)
			return
		}
	}
	response.Success(c, gin.H{"queried": true, "conclusion": conclusion})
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

// RefundDecision 登记可退款裁决（finance）；证据不全、非失败冻结或收款行不匹配返回 400。
func (h *AdminHandler) RefundDecision(c *gin.Context) {
	if h.decisions == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	task, ok := h.loadTask(c)
	if !ok {
		return
	}
	var req struct {
		ReceiptID   uint   `json:"receipt_id"`
		EvidenceRef string `json:"evidence_ref"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.ReceiptID == 0 {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	operator := fmt.Sprintf("admin:%d", c.GetUint("admin_id"))
	if err := h.decisions.RecordRefundDecision(task.ID, req.ReceiptID, req.EvidenceRef, operator); err != nil {
		if errors.Is(err, gptcontract.ErrRefundDecisionInvalid) {
			ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_status_invalid", err)
			return
		}
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_decision_failed", err)
		return
	}
	response.Success(c, gin.H{"decision": true})
}

// ListReceipts 分页列出收款行（finance）。
// 筛选：disposition / trade_no（精确）/ created_from / created_to（闭区间，RFC3339）。
func (h *AdminHandler) ListReceipts(c *gin.Context) {
	if h.store == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	page, pageSize := parsePaging(c)
	createdFrom, createdTo, ok := parseTimeRange(c)
	if !ok {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	filter := gptcontract.ReceiptListFilter{
		Disposition: strings.TrimSpace(c.Query("disposition")),
		TradeNo:     strings.TrimSpace(c.Query("trade_no")),
		CreatedFrom: createdFrom,
		CreatedTo:   createdTo,
		Page:        page,
		PageSize:    pageSize,
	}
	receipts, total, err := h.store.ListReceiptsFiltered(filter)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_fetch_failed", err)
		return
	}
	orderIDs := receiptOrderIDs(receipts)
	summaries := h.batchOrderSummaries(orderIDs)
	tasksByParent := h.batchTasksByParent(orderIDs)
	now := time.Now().UTC()
	response.SuccessWithPage(c, receiptViews(receipts, summaries, tasksByParent, now),
		response.BuildPagination(page, pageSize, total))
}

func receiptOrderIDs(receipts []*gptdomain.Receipt) []uint {
	ids := make([]uint, 0, len(receipts))
	for _, receipt := range receipts {
		if receipt != nil && receipt.OrderID != nil {
			ids = append(ids, *receipt.OrderID)
		}
	}
	return ids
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
		VerifiedAt        string  `json:"verified_at"`
	}
	_ = c.ShouldBindJSON(&req)

	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	// 金额只接受定点两位小数文本（拒绝指数、负号、超长小数）；非零由业务层再校验。
	amount, err := money.ParseFixed2(req.Amount)
	if err != nil || amount.IsZero() || currency == "" {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	// verified_at 可选：前端传了就按 RFC3339 校验，非法 400；缺省回落服务端当前时间。
	verifiedAt := time.Now().UTC()
	if raw := strings.TrimSpace(req.VerifiedAt); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
			return
		}
		verifiedAt = parsed
	}
	proof := gptcontract.RefundProof{
		RefundRequestNo:   strings.TrimSpace(req.RefundRequestNo),
		OperatorID:        c.GetUint("admin_id"),
		OriginalTradeNo:   strings.TrimSpace(req.OriginalTradeNo),
		Amount:            amount,
		Currency:          currency,
		VerifiedAt:        verifiedAt,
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

func taskView(task *gptdomain.Task, summary OrderSummary, fact gptcontract.SessionFact, now time.Time) gin.H {
	if task == nil {
		return gin.H{}
	}
	var paidAtJSON any
	if summary.PaidAt != nil {
		paidAtJSON = summary.PaidAt.UTC()
	}
	// 满 3 小时仍等待授权 → 待跟进；按 paid_at 实时计算，不落库状态。
	needsFollowUp := summary.PaidAt != nil &&
		task.Status == gptdomain.StatusAwaitingAuth &&
		now.Sub(summary.PaidAt.UTC()) >= followUpThreshold
	var erasedAtJSON any
	if fact.ErasedAt != nil {
		erasedAtJSON = fact.ErasedAt.UTC()
	}
	var sessionState any
	if fact.State != "" {
		sessionState = fact.State
	}
	var sessionEmail any
	if fact.EmailMasked != "" {
		sessionEmail = fact.EmailMasked
	}
	return gin.H{
		"id":                   task.ID,
		"parent_order_id":      task.ParentOrderID,
		"child_order_id":       task.ChildOrderID,
		"order_no":             summary.OrderNo,
		"sku":                  summary.SKUCode,
		"amount":               summary.Amount,
		"currency":             summary.Currency,
		"status":               task.Status,
		"reason":               task.Reason,
		"attempt_no":           task.AttemptNo,
		"merchant_id":          task.MerchantID,
		"upstream_uuid":        task.UpstreamUUID,
		"contact":              "••••",
		"frozen_reason":        task.FrozenReason,
		"next_action_at":       task.NextActionAt,
		"paid_at":              paidAtJSON,
		"needs_follow_up":      needsFollowUp,
		"created_at":           task.CreatedAt,
		"session_state":        sessionState,
		"session_email_masked": sessionEmail,
		"session_erased_at":    erasedAtJSON,
	}
}

func receiptViews(receipts []*gptdomain.Receipt, summaries map[uint]OrderSummary, tasksByParent map[uint]*gptdomain.Task, now time.Time) []gin.H {
	views := make([]gin.H, 0, len(receipts))
	for _, receipt := range receipts {
		if receipt == nil {
			continue
		}
		var summary OrderSummary
		var taskJSON any
		if receipt.OrderID != nil {
			orderID := *receipt.OrderID
			summary = summaries[orderID]
			// 父单任务只属于"已归属正常款"。异常实收 / 待核流水没有订单归属，把它们
			// 也挂上这条任务，后台就会把正常款的冻结原因套到独立收款行上，退款与冲正
			// 按钮被连带禁用，运营无法处置本该单独处理的重复实收（缺陷 N15 残留）。
			if task, ok := tasksByParent[orderID]; ok &&
				receipt.Disposition == string(gptdomain.ReceiptDispositionAttributed) {
				taskJSON = taskView(task, summary, gptcontract.SessionFact{}, now)
			}
		}
		views = append(views, gin.H{
			"id":                receipt.ID,
			"provider":          receipt.Provider,
			"merchant_account":  receipt.MerchantAccount,
			"channel_trade_no":  receipt.ChannelTradeNo,
			"gateway_order_no":  receipt.GatewayOrderNo,
			"payment_id":        receipt.PaymentID,
			"order_id":          receipt.OrderID,
			"order_no":          summary.OrderNo,
			"sku":               summary.SKUCode,
			"amount":            receipt.Amount,
			"currency":          receipt.Currency,
			"disposition":       receipt.Disposition,
			"evidence_source":   receipt.EvidenceSource,
			"proof_kind":        receipt.ProofKind,
			"refund_request_no": receipt.RefundRequestNo,
			"channel_refund_no": receipt.ChannelRefundNo,
			"task":              taskJSON,
			"created_at":        receipt.CreatedAt,
		})
	}
	return views
}

// GetBreaker 只读熔断状态（support / integration / finance）。返回视图只含开关、
// 各类计数与恢复留痕，不含任何凭据、邮箱、卡密或上游自由文本。
func (h *AdminHandler) GetBreaker(c *gin.Context) {
	if h.breaker == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	view, err := h.breaker.Status()
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_review_failed", err)
		return
	}
	response.Success(c, gin.H{"breaker": view})
}

// GetSaleSwitch 只读开售开关（support / integration / finance）。视图只含开关、
// 操作者、原因与时间，不含任何凭据或上游自由文本。
func (h *AdminHandler) GetSaleSwitch(c *gin.Context) {
	if h.saleSwitch == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	view, err := h.saleSwitch.State()
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_review_failed", err)
		return
	}
	response.Success(c, gin.H{"sale_switch": view})
}

// SetSaleSwitch 受权变更开售开关（integration）：body {"enabled": true|false, "reason": "..."}。
// 审计先于写入落库（审计失败不得放行），原因 trim 后非空且 ≤200 字；写入成功后由
// 应用层落结构化日志（事件名 / 操作者 / 时间 / 原因）。关闭与开启走同一入口，
// 关闭在下一次开售判定立即生效（判定每次读库，不缓存）。
func (h *AdminHandler) SetSaleSwitch(c *gin.Context) {
	if h.saleSwitch == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	var req struct {
		Enabled *bool  `json:"enabled"`
		Reason  string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	if req.Enabled == nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len([]rune(reason)) > 200 {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	adminID := c.GetUint("admin_id")
	if adminID == 0 {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_reveal_failed", nil)
		return
	}
	if h.auditor == nil {
		// 无审计出口时 fail-closed：不允许产生无留痕的开售 / 停售。
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_sale_switch_failed", nil)
		return
	}
	entry := AuditRecord{
		OperatorAdminID: adminID,
		Action:          "gpt_recharge.sale_switch",
		Object:          "gpt_recharge/sale_switch",
		Method:          c.Request.Method,
		SourceIP:        c.ClientIP(),
		Detail:          jsonmap.JSON{"enabled": *req.Enabled, "reason": reason},
	}
	if err := h.auditor.RecordContactReveal(entry); err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_sale_switch_failed", err)
		return
	}
	view, err := h.saleSwitch.Set(adminID, *req.Enabled, reason)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_sale_switch_failed", err)
		return
	}
	response.Success(c, gin.H{"sale_switch": view})
}

// RecoverBreaker 受权人工恢复熔断（integration）：body {"reason": "..."}。审计先于
// 恢复落库；审计失败不得放行。reason 为经办人填写的人工复核结论，trim 后非空且 ≤200 字。
func (h *AdminHandler) RecoverBreaker(c *gin.Context) {
	if h.breaker == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len([]rune(reason)) > 200 {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	adminID := c.GetUint("admin_id")
	if adminID == 0 {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_reveal_failed", nil)
		return
	}
	if h.auditor == nil {
		// 无审计出口时 fail-closed：不允许产生无留痕的解除熔断。
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_breaker_recover_failed", nil)
		return
	}
	entry := AuditRecord{
		OperatorAdminID: adminID,
		Action:          "gpt_recharge.breaker_recover",
		Object:          "gpt_recharge/breaker",
		Method:          c.Request.Method,
		SourceIP:        c.ClientIP(),
		Detail:          jsonmap.JSON{"reason": reason},
	}
	if err := h.auditor.RecordContactReveal(entry); err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_breaker_recover_failed", err)
		return
	}
	view, err := h.breaker.Recover(adminID, reason)
	if err != nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_breaker_recover_failed", err)
		return
	}
	response.Success(c, gin.H{"breaker": view})
}

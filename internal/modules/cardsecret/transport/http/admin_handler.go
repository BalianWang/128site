package cardsecrethttp

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/i18n"
	"github.com/dujiao-next/internal/logger"
	auditlogapp "github.com/dujiao-next/internal/modules/auditlog/application"
	cardsecretapp "github.com/dujiao-next/internal/modules/cardsecret/application"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"
	"github.com/dujiao-next/internal/shared/jsonmap"

	"github.com/gin-gonic/gin"
)

type Service interface {
	CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput) (*cardsecretdomain.Batch, int, error)
	ImportCardSecretCSV(cardsecretapp.ImportCardSecretCSVInput) (*cardsecretdomain.Batch, int, error)
	ListCardSecrets(cardsecretapp.ListCardSecretInput) ([]cardsecretdomain.Secret, int64, error)
	UpdateCardSecret(id uint, secret, status string) (*cardsecretdomain.Secret, error)
	BatchUpdateCardSecretStatus(ids []uint, batchID uint, filter cardsecretapp.ListCardSecretInput, status string) (int64, error)
	BatchDeleteCardSecrets(ids []uint, batchID uint, filter cardsecretapp.ListCardSecretInput) (int64, error)
	ExportCardSecrets(ids []uint, batchID uint, filter cardsecretapp.ListCardSecretInput, format string) ([]byte, string, error)
	ExportAvailableCardSecrets(cardsecretapp.ExportAvailableCardSecretInput) (*cardsecretapp.ExportAvailableCardSecretResult, error)
	GetStats(productID, skuID uint) (*cardsecretapp.CardSecretStats, error)
	ListBatches(productID, skuID uint, page, pageSize int) ([]cardsecretapp.CardSecretBatchSummary, int64, error)
}

// AuditRecorder 后台审计留痕窄端口。明文带出类操作（导出 / 联系方式揭示）审计写失败
// 即 fail-closed，绝不"无留痕地外泄"；其余写操作审计失败按 Error 日志暴露但不回滚已完成
// 的业务写入（回 500 会诱使运营重试并重复导入）。审计条目明细绝不携带卡密明文 / 密文 / 指纹。
type AuditRecorder interface {
	Record(input auditlogapp.AuthzRecord) error
}

type AdminHandler struct {
	service Service
	audit   AuditRecorder
}

func NewAdminHandler(service Service, audit AuditRecorder) *AdminHandler {
	if service == nil {
		panic("card secret admin handler: required dependency is nil")
	}
	return &AdminHandler{service: service, audit: audit}
}

// recordAudit 写一条后台审计：返回错误由调用方决定处置。detail 只记录实体标识 / 数量 /
// 范围 / 结果，禁止放入卡密明文、密文或指纹。
func (h *AdminHandler) recordAudit(c *gin.Context, action, object string, detail jsonmap.JSON) error {
	if h == nil || h.audit == nil {
		return nil
	}
	return h.audit.Record(auditlogapp.AuthzRecord{
		OperatorAdminID:  c.GetUint("admin_id"),
		OperatorUsername: strings.TrimSpace(c.GetString("username")),
		Action:           action,
		Object:           object,
		Method:           c.Request.Method,
		RequestID:        strings.TrimSpace(c.GetString("request_id")),
		Detail:           detail,
	})
}

// recordAuditOrAbort 明文带出前的审计闸：审计写不进去就不给数据。返回 false 时已写好
// 500 响应，调用方必须立即 return，且不得再输出任何码体字节。
func (h *AdminHandler) recordAuditOrAbort(c *gin.Context, action, object string, detail jsonmap.JSON) bool {
	if err := h.recordAudit(c, action, object, detail); err != nil {
		logger.Errorw("card_secret_audit_write_failed", "action", action, "error", err)
		ginutil.RespondError(c, response.CodeInternal, "error.card_secret_export_failed", err)
		return false
	}
	return true
}

// recordAuditBestEffort 非明文外泄类写操作的审计：失败只升级为 Error 日志，不让已完成的
// 写入以失败态回给运营（避免重复导入 / 重复改动）。
func (h *AdminHandler) recordAuditBestEffort(c *gin.Context, action, object string, detail jsonmap.JSON) {
	if err := h.recordAudit(c, action, object, detail); err != nil {
		logger.Errorw("card_secret_audit_write_failed", "action", action, "error", err)
	}
}

// requireRevealConfirmation 明文 / 敏感数据带出操作的二次确认头校验；缺
// X-Confirm-Reveal: 1 → 428，语义与 gptrecharge RevealSession 对齐。
func requireRevealConfirmation(c *gin.Context) bool {
	if strings.TrimSpace(c.GetHeader("X-Confirm-Reveal")) != "1" {
		response.ErrorWithHTTPStatus(c, http.StatusPreconditionRequired, response.CodeBadRequest,
			i18n.T(i18n.ResolveLocale(c), "error.card_secret_confirm_required"))
		return false
	}
	return true
}

// filterAuditScope 抽取查询条件的脱敏标识用于审计范围描述；不含任何卡密内容。
func filterAuditScope(filter *CardSecretQueryRequest) jsonmap.JSON {
	if filter == nil {
		return jsonmap.JSON{}
	}
	return jsonmap.JSON{
		"product_id": filter.ProductID,
		"sku_id":     filter.SKUID,
		"batch_id":   filter.BatchID,
		"status":     strings.TrimSpace(filter.Status),
		"batch_no":   strings.TrimSpace(filter.BatchNo),
	}
}

// countExportedSecrets 从导出产物统计带出条数：txt 按非空行，csv 按数据行（去掉表头）。
func countExportedSecrets(content []byte, contentType string) int {
	if strings.Contains(contentType, "csv") {
		rows := strings.Count(string(content), "\n")
		if rows <= 0 {
			return 0
		}
		return rows - 1
	}
	count := 0
	for _, line := range strings.Split(string(content), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}

// CreateCardSecretBatchRequest 批量录入卡密请求
type CreateCardSecretBatchRequest struct {
	ProductID   uint     `json:"product_id" binding:"required"`
	SKUID       uint     `json:"sku_id"`
	Secrets     []string `json:"secrets" binding:"required"`
	BatchNo     string   `json:"batch_no"`
	Note        string   `json:"note"`
	Deduplicate *bool    `json:"deduplicate"`
}

// UpdateCardSecretRequest 更新卡密请求
type UpdateCardSecretRequest struct {
	Secret *string `json:"secret"`
	Status *string `json:"status"`
}

// CardSecretQueryRequest 卡密查询条件
type CardSecretQueryRequest struct {
	ProductID uint   `json:"product_id"`
	SKUID     uint   `json:"sku_id"`
	BatchID   uint   `json:"batch_id"`
	Status    string `json:"status"`
	Secret    string `json:"secret"`
	BatchNo   string `json:"batch_no"`
}

// BatchUpdateCardSecretStatusRequest 批量更新卡密状态请求
type BatchUpdateCardSecretStatusRequest struct {
	IDs     []uint                  `json:"ids"`
	BatchID uint                    `json:"batch_id"`
	Filter  *CardSecretQueryRequest `json:"filter"`
	Status  string                  `json:"status" binding:"required"`
}

// BatchDeleteCardSecretRequest 批量删除卡密请求
type BatchDeleteCardSecretRequest struct {
	IDs     []uint                  `json:"ids"`
	BatchID uint                    `json:"batch_id"`
	Filter  *CardSecretQueryRequest `json:"filter"`
}

// ExportCardSecretRequest 批量导出卡密请求
type ExportCardSecretRequest struct {
	IDs     []uint                  `json:"ids"`
	BatchID uint                    `json:"batch_id"`
	Filter  *CardSecretQueryRequest `json:"filter"`
	Format  string                  `json:"format" binding:"required"`
}

// ExportAvailableCardSecretRequest 可用卡密出库导出请求
type ExportAvailableCardSecretRequest struct {
	ProductID         uint   `json:"product_id" binding:"required"`
	SKUID             uint   `json:"sku_id"`
	BatchID           uint   `json:"batch_id"`
	Limit             int    `json:"limit" binding:"required"`
	Format            string `json:"format" binding:"required"`
	DeleteAfterExport bool   `json:"delete_after_export"`
}

func buildCardSecretListInput(filter *CardSecretQueryRequest) cardsecretapp.ListCardSecretInput {
	if filter == nil {
		return cardsecretapp.ListCardSecretInput{}
	}
	return cardsecretapp.ListCardSecretInput{
		ProductID: filter.ProductID,
		SKUID:     filter.SKUID,
		BatchID:   filter.BatchID,
		Status:    strings.TrimSpace(filter.Status),
		Secret:    strings.TrimSpace(filter.Secret),
		BatchNo:   strings.TrimSpace(filter.BatchNo),
	}
}

// CreateCardSecretBatch 批量录入卡密
func (h *AdminHandler) CreateCardSecretBatch(c *gin.Context) {
	adminID, ok := ginutil.GetAdminID(c)
	if !ok {
		return
	}
	var req CreateCardSecretBatchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}

	auditDetail := jsonmap.JSON{
		"product_id":   req.ProductID,
		"sku_id":       req.SKUID,
		"secret_count": len(req.Secrets),
	}
	batch, created, err := h.service.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
		ProductID:   req.ProductID,
		SKUID:       req.SKUID,
		Secrets:     req.Secrets,
		BatchNo:     req.BatchNo,
		Note:        req.Note,
		Source:      constants.CardSecretSourceManual,
		AdminID:     adminID,
		Deduplicate: req.Deduplicate,
	})
	if err != nil {
		auditDetail["result"] = "failed"
		h.recordAuditBestEffort(c, "card_secret.batch_create", "card_secret/batch", auditDetail)
		switch {
		case errors.Is(err, cardsecretapp.ErrProductSKURequired):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrProductSKUInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrRechargeReservedPrefix):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretcontract.ErrDuplicateFingerprint):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrProductNotFound):
			ginutil.RespondError(c, response.CodeNotFound, "error.product_not_found", nil)
		case errors.Is(err, cardsecretapp.ErrProductFetchFailed):
			ginutil.RespondError(c, response.CodeInternal, "error.product_fetch_failed", err)
		case errors.Is(err, cardsecretapp.ErrBatchCreateFailed):
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_batch_create_failed", err)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_create_failed", err)
		}
		return
	}

	auditDetail["secret_count"] = created
	auditDetail["batch_id"] = batch.ID
	auditDetail["batch_no"] = batch.BatchNo
	auditDetail["result"] = "success"
	h.recordAuditBestEffort(c, "card_secret.batch_create", "card_secret/batch", auditDetail)

	response.Success(c, gin.H{
		"created":  created,
		"batch_id": batch.ID,
		"batch_no": batch.BatchNo,
	})
}

// ImportCardSecretCSV 导入 CSV 卡密
func (h *AdminHandler) ImportCardSecretCSV(c *gin.Context) {
	adminID, ok := ginutil.GetAdminID(c)
	if !ok {
		return
	}
	productID, err := ginutil.ParseQueryUint(c.PostForm("product_id"), true)
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		return
	}
	skuID, err := ginutil.ParseQueryUint(c.DefaultPostForm("sku_id", "0"), false)
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		return
	}
	file, err := c.FormFile("file")
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		return
	}
	batchNo := strings.TrimSpace(c.PostForm("batch_no"))
	note := strings.TrimSpace(c.PostForm("note"))
	deduplicate, err := ginutil.ParseOptionalBoolValue(c.PostForm("deduplicate"))
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		return
	}

	auditDetail := jsonmap.JSON{
		"product_id": productID,
		"sku_id":     skuID,
	}
	batch, created, err := h.service.ImportCardSecretCSV(cardsecretapp.ImportCardSecretCSVInput{
		ProductID:   productID,
		SKUID:       skuID,
		File:        file,
		BatchNo:     batchNo,
		Note:        note,
		AdminID:     adminID,
		Deduplicate: deduplicate,
	})
	if err != nil {
		auditDetail["result"] = "failed"
		h.recordAuditBestEffort(c, "card_secret.import_csv", "card_secret/import", auditDetail)
		switch {
		case errors.Is(err, cardsecretapp.ErrProductSKURequired):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrProductSKUInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrRechargeReservedPrefix):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretcontract.ErrDuplicateFingerprint):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrProductNotFound):
			ginutil.RespondError(c, response.CodeNotFound, "error.product_not_found", nil)
		case errors.Is(err, cardsecretapp.ErrProductFetchFailed):
			ginutil.RespondError(c, response.CodeInternal, "error.product_fetch_failed", err)
		case errors.Is(err, cardsecretapp.ErrBatchCreateFailed):
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_batch_create_failed", err)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_import_failed", err)
		}
		return
	}

	auditDetail["secret_count"] = created
	auditDetail["batch_id"] = batch.ID
	auditDetail["batch_no"] = batch.BatchNo
	auditDetail["result"] = "success"
	h.recordAuditBestEffort(c, "card_secret.import_csv", "card_secret/import", auditDetail)

	response.Success(c, gin.H{
		"created":  created,
		"batch_id": batch.ID,
		"batch_no": batch.BatchNo,
	})
}

// GetCardSecrets 获取卡密列表
func (h *AdminHandler) GetCardSecrets(c *gin.Context) {
	var productID uint
	rawProductID := strings.TrimSpace(c.Query("product_id"))
	if rawProductID != "" {
		parsed, err := ginutil.ParseQueryUint(rawProductID, false)
		if err != nil {
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
			return
		}
		productID = parsed
	}
	var skuID uint
	rawSKUID := strings.TrimSpace(c.Query("sku_id"))
	if rawSKUID != "" {
		parsed, err := ginutil.ParseQueryUint(rawSKUID, false)
		if err != nil {
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
			return
		}
		skuID = parsed
	}
	var batchID uint
	rawBatchID := strings.TrimSpace(c.Query("batch_id"))
	if rawBatchID != "" {
		parsed, err := ginutil.ParseQueryUint(rawBatchID, false)
		if err != nil {
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
			return
		}
		batchID = parsed
	}
	page, pageSize := ginutil.ParsePagination(c)
	status := strings.TrimSpace(c.Query("status"))
	secret := strings.TrimSpace(c.Query("secret"))
	batchNo := strings.TrimSpace(c.Query("batch_no"))

	items, total, err := h.service.ListCardSecrets(cardsecretapp.ListCardSecretInput{
		ProductID: productID,
		SKUID:     skuID,
		BatchID:   batchID,
		Status:    status,
		Secret:    secret,
		BatchNo:   batchNo,
		Page:      page,
		PageSize:  pageSize,
	})
	if err != nil {
		switch {
		case errors.Is(err, cardsecretapp.ErrProductSKURequired):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrProductSKUInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_fetch_failed", err)
		}
		return
	}

	pagination := response.BuildPagination(page, pageSize, total)
	response.SuccessWithPage(c, items, pagination)
}

// UpdateCardSecret 更新卡密
func (h *AdminHandler) UpdateCardSecret(c *gin.Context) {
	rawID, err := ginutil.ParseParamUint(c, "id")
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		return
	}

	var req UpdateCardSecretRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}

	secret := ""
	if req.Secret != nil {
		secret = *req.Secret
	}
	status := ""
	if req.Status != nil {
		status = *req.Status
	}
	if strings.TrimSpace(secret) == "" && strings.TrimSpace(status) == "" {
		ginutil.RespondError(c, response.CodeBadRequest, "error.bad_request", nil)
		return
	}

	item, err := h.service.UpdateCardSecret(rawID, secret, status)
	if err != nil {
		switch {
		case errors.Is(err, cardsecretcontract.ErrProtectedRechargeSecret):
			// 纵深防御：绕过 GetByID 隐藏直接落到仓储守卫的路径也按 400 处理，不落 500。
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_protected", nil)
		case errors.Is(err, cardsecretapp.ErrNotFound):
			ginutil.RespondError(c, response.CodeNotFound, "error.card_secret_not_found", nil)
		case errors.Is(err, cardsecretapp.ErrRechargeReservedPrefix):
			// 普通卡密明文不得使用充值内部保留前缀（缺陷 26）；与导入/批量导入同口径按 400 拒绝。
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrUpdateFailed):
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_update_failed", err)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_update_failed", err)
		}
		return
	}

	response.Success(c, item)
}

// BatchUpdateCardSecretStatus 批量更新卡密状态
func (h *AdminHandler) BatchUpdateCardSecretStatus(c *gin.Context) {
	var req BatchUpdateCardSecretStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}

	auditDetail := jsonmap.JSON{
		"ids_count": len(req.IDs),
		"batch_id":  req.BatchID,
		"status_to": strings.TrimSpace(req.Status),
		"filter":    filterAuditScope(req.Filter),
	}
	rows, err := h.service.BatchUpdateCardSecretStatus(req.IDs, req.BatchID, buildCardSecretListInput(req.Filter), req.Status)
	if err != nil {
		auditDetail["result"] = "failed"
		h.recordAuditBestEffort(c, "card_secret.batch_status_update", "card_secret/batch-status", auditDetail)
		switch {
		case errors.Is(err, cardsecretcontract.ErrProtectedRechargeSecret):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_protected", nil)
		case errors.Is(err, cardsecretapp.ErrInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrNotFound):
			ginutil.RespondError(c, response.CodeNotFound, "error.card_secret_not_found", nil)
		case errors.Is(err, cardsecretapp.ErrUpdateFailed):
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_update_failed", err)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_update_failed", err)
		}
		return
	}

	auditDetail["affected"] = rows
	auditDetail["result"] = "success"
	h.recordAuditBestEffort(c, "card_secret.batch_status_update", "card_secret/batch-status", auditDetail)

	response.Success(c, gin.H{
		"affected": rows,
	})
}

// BatchDeleteCardSecrets 批量删除卡密
func (h *AdminHandler) BatchDeleteCardSecrets(c *gin.Context) {
	var req BatchDeleteCardSecretRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}

	auditDetail := jsonmap.JSON{
		"ids_count": len(req.IDs),
		"batch_id":  req.BatchID,
		"filter":    filterAuditScope(req.Filter),
	}
	rows, err := h.service.BatchDeleteCardSecrets(req.IDs, req.BatchID, buildCardSecretListInput(req.Filter))
	if err != nil {
		auditDetail["result"] = "failed"
		h.recordAuditBestEffort(c, "card_secret.batch_delete", "card_secret/batch-delete", auditDetail)
		switch {
		case errors.Is(err, cardsecretcontract.ErrProtectedRechargeSecret):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_protected", nil)
		case errors.Is(err, cardsecretapp.ErrInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrNotFound):
			ginutil.RespondError(c, response.CodeNotFound, "error.card_secret_not_found", nil)
		case errors.Is(err, cardsecretapp.ErrDeleteFailed):
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_delete_failed", err)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_delete_failed", err)
		}
		return
	}

	auditDetail["affected"] = rows
	auditDetail["result"] = "success"
	h.recordAuditBestEffort(c, "card_secret.batch_delete", "card_secret/batch-delete", auditDetail)

	response.Success(c, gin.H{
		"affected": rows,
	})
}

// ExportCardSecrets 批量导出卡密。明文带出操作：缺 X-Confirm-Reveal: 1 → 428；
// 导出留痕只记条数 / 批次范围 / 格式 / 导出者，明细与响应均不写卡密明文。
func (h *AdminHandler) ExportCardSecrets(c *gin.Context) {
	if !requireRevealConfirmation(c) {
		return
	}
	var req ExportCardSecretRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}

	auditDetail := jsonmap.JSON{
		"batch_id":  req.BatchID,
		"ids_count": len(req.IDs),
		"filter":    filterAuditScope(req.Filter),
		"format":    strings.ToLower(strings.TrimSpace(req.Format)),
	}
	content, contentType, err := h.service.ExportCardSecrets(req.IDs, req.BatchID, buildCardSecretListInput(req.Filter), req.Format)
	if err != nil {
		auditDetail["result"] = "failed"
		h.recordAuditBestEffort(c, "card_secret.export", "card_secret/export", auditDetail)
		switch {
		case errors.Is(err, cardsecretapp.ErrInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrNotFound):
			ginutil.RespondError(c, response.CodeNotFound, "error.card_secret_not_found", nil)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_fetch_failed", err)
		}
		return
	}

	auditDetail["exported_count"] = countExportedSecrets(content, contentType)
	auditDetail["result"] = "success"
	// 明文码体出站前的最后一道闸：审计写不进去就不给数据。
	if !h.recordAuditOrAbort(c, "card_secret.export", "card_secret/export", auditDetail) {
		return
	}

	normalizedFormat := strings.ToLower(strings.TrimSpace(req.Format))
	filename := "card-secrets-" + time.Now().Format("20060102-150405") + "." + normalizedFormat
	c.Header("Content-Type", contentType)
	c.Header("Content-Disposition", "attachment; filename=\""+filename+"\"")
	c.Header("Cache-Control", "no-store")
	c.Data(200, contentType, content)
}

// ExportAvailableCardSecrets 从可用库存中导出卡密并出库。明文带出操作：缺
// X-Confirm-Reveal: 1 → 428；导出留痕只记条数 / 商品批次范围 / 格式 / 导出者。
func (h *AdminHandler) ExportAvailableCardSecrets(c *gin.Context) {
	if !requireRevealConfirmation(c) {
		return
	}
	var req ExportAvailableCardSecretRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		ginutil.RespondBindError(c, err)
		return
	}

	auditDetail := jsonmap.JSON{
		"product_id":          req.ProductID,
		"sku_id":              req.SKUID,
		"batch_id":            req.BatchID,
		"limit":               req.Limit,
		"format":              strings.ToLower(strings.TrimSpace(req.Format)),
		"delete_after_export": req.DeleteAfterExport,
	}
	result, err := h.service.ExportAvailableCardSecrets(cardsecretapp.ExportAvailableCardSecretInput{
		ProductID:         req.ProductID,
		SKUID:             req.SKUID,
		BatchID:           req.BatchID,
		Limit:             req.Limit,
		Format:            req.Format,
		DeleteAfterExport: req.DeleteAfterExport,
	})
	if err != nil {
		auditDetail["result"] = "failed"
		h.recordAuditBestEffort(c, "card_secret.export_available", "card_secret/export-available", auditDetail)
		switch {
		case errors.Is(err, cardsecretapp.ErrInvalid),
			errors.Is(err, cardsecretapp.ErrProductSKUInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrProductNotFound),
			errors.Is(err, cardsecretapp.ErrNotFound):
			ginutil.RespondError(c, response.CodeNotFound, "error.card_secret_not_found", nil)
		case errors.Is(err, cardsecretapp.ErrInsufficient):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_insufficient", nil)
		case errors.Is(err, cardsecretapp.ErrUpdateFailed):
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_update_failed", err)
		case errors.Is(err, cardsecretapp.ErrDeleteFailed):
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_delete_failed", err)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_fetch_failed", err)
		}
		return
	}

	auditDetail["exported_count"] = result.Count
	auditDetail["result"] = "success"
	if !h.recordAuditOrAbort(c, "card_secret.export_available", "card_secret/export-available", auditDetail) {
		return
	}

	normalizedFormat := strings.ToLower(strings.TrimSpace(req.Format))
	filename := "card-secrets-available-" + time.Now().Format("20060102-150405") + "." + normalizedFormat
	c.Header("Content-Type", result.ContentType)
	c.Header("Content-Disposition", "attachment; filename=\""+filename+"\"")
	c.Header("Cache-Control", "no-store")
	c.Header("X-Exported-Count", strconv.Itoa(result.Count))
	c.Data(200, result.ContentType, result.Content)
}

// GetCardSecretStats 获取库存统计
func (h *AdminHandler) GetCardSecretStats(c *gin.Context) {
	productID, err := ginutil.ParseQueryUint(c.Query("product_id"), true)
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		return
	}
	skuID, err := ginutil.ParseQueryUint(c.DefaultQuery("sku_id", "0"), false)
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		return
	}
	stats, err := h.service.GetStats(productID, skuID)
	if err != nil {
		switch {
		case errors.Is(err, cardsecretapp.ErrProductSKURequired):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrProductSKUInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_stats_failed", err)
		}
		return
	}
	response.Success(c, stats)
}

// GetCardSecretBatches 获取卡密批次列表
func (h *AdminHandler) GetCardSecretBatches(c *gin.Context) {
	productID, err := ginutil.ParseQueryUint(c.Query("product_id"), true)
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		return
	}
	page, pageSize := ginutil.ParsePagination(c)
	skuID, err := ginutil.ParseQueryUint(c.DefaultQuery("sku_id", "0"), false)
	if err != nil {
		ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		return
	}

	items, total, err := h.service.ListBatches(productID, skuID, page, pageSize)
	if err != nil {
		switch {
		case errors.Is(err, cardsecretapp.ErrProductSKURequired):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrProductSKUInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		case errors.Is(err, cardsecretapp.ErrInvalid):
			ginutil.RespondError(c, response.CodeBadRequest, "error.card_secret_invalid", nil)
		default:
			ginutil.RespondError(c, response.CodeInternal, "error.card_secret_batch_fetch_failed", err)
		}
		return
	}
	pagination := response.BuildPagination(page, pageSize, total)
	response.SuccessWithPage(c, items, pagination)
}

// GetCardSecretTemplate 下载导入模板
func (h *AdminHandler) GetCardSecretTemplate(c *gin.Context) {
	content := "secret\nCARD-AAA-0001\nCARD-BBB-0002\n"
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", "attachment; filename=\"card-secrets-template.csv\"")
	c.String(200, content)
}

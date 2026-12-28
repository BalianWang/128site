package cardsecrethttp

import (
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	auditlogapp "github.com/dujiao-next/internal/modules/auditlog/application"
	cardsecretapp "github.com/dujiao-next/internal/modules/cardsecret/application"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"

	"github.com/gin-gonic/gin"
)

// fakeAdminService 只实现被测 handler 需要的单卡更新能力；其余方法由零值兜底。
type fakeAdminService struct {
	Service
	updateErr   error
	updateCalls int
}

func (f *fakeAdminService) UpdateCardSecret(id uint, secret, status string) (*cardsecretdomain.Secret, error) {
	f.updateCalls++
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	return &cardsecretdomain.Secret{ID: id, Secret: secret, Status: status}, nil
}

// TestUpdateCardSecretRejectsReservedPrefixAsBadRequest 锁定普通卡编辑的保留前缀拒绝
// 在 HTTP 边界是 400（不是 500）：缺陷 26 的服务端守卫若被映射成 500，运营看到的是
// "系统错误"而不是"这个码体不能用"。
func TestUpdateCardSecretRejectsReservedPrefixAsBadRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &fakeAdminService{updateErr: cardsecretapp.ErrRechargeReservedPrefix}
	h := NewAdminHandler(svc, nil)

	r := gin.New()
	r.PUT("/admin/card-secrets/:id", h.UpdateCardSecret)

	body := `{"secret":"PLUS-EDITED"}`
	req := httptest.NewRequest(http.MethodPut, "/admin/card-secrets/12", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK { // 业务码在包体内，HTTP 层统一 200
		t.Fatalf("http status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.updateCalls != 1 {
		t.Fatalf("service must be called once, got %d", svc.updateCalls)
	}
	var payload struct {
		StatusCode int    `json:"status_code"`
		Msg        string `json:"msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body failed: %v (%s)", err, rec.Body.String())
	}
	if payload.StatusCode != 400 {
		t.Fatalf("reserved prefix must map to 400, got %d (%s)", payload.StatusCode, rec.Body.String())
	}
}

// TestUpdateCardSecretFailsClosedOnProtectedInternalCard 既有纵深防御：内部卡守卫错误
// 仍是 400，且不会被新增分支吞掉。
func TestUpdateCardSecretFailsClosedOnProtectedInternalCard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &fakeAdminService{updateErr: cardsecretcontract.ErrProtectedRechargeSecret}
	h := NewAdminHandler(svc, nil)

	r := gin.New()
	r.PUT("/admin/card-secrets/:id", h.UpdateCardSecret)

	req := httptest.NewRequest(http.MethodPut, "/admin/card-secrets/12", strings.NewReader(`{"secret":"ORD-1"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	var payload struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body failed: %v (%s)", err, rec.Body.String())
	}
	if payload.StatusCode != 400 {
		t.Fatalf("protected internal card must map to 400, got %d", payload.StatusCode)
	}
	if errors.Is(svc.updateErr, cardsecretapp.ErrRechargeReservedPrefix) {
		t.Fatal("fixture sanity: sentinel must not be reserved-prefix")
	}
}

// failingAuditRecorder 模拟审计落库失败：用于锁定「明文码体出站前必须有留痕」。
type failingAuditRecorder struct{}

func (failingAuditRecorder) Record(auditlogapp.AuthzRecord) error {
	return errors.New("audit store unavailable")
}

// fakeAuditRecorder 记录后台审计条目；不模拟落库失败（失败路径由专用用例覆盖）。
type fakeAuditRecorder struct {
	records []auditlogapp.AuthzRecord
}

func (f *fakeAuditRecorder) Record(input auditlogapp.AuthzRecord) error {
	f.records = append(f.records, input)
	return nil
}

// auditFakeService 实现后台 handler 所需端口；未覆盖的方法由嵌入的零值接口兜底。
type auditFakeService struct {
	Service

	createBatchErr     error
	importCSVErr       error
	batchStatusErr     error
	batchDeleteErr     error
	exportErr          error
	exportAvailableErr error
	createBatchCalls   int
	importCSVCalls     int
	batchStatusCalls   int
	batchDeleteCalls   int
	exportCalls        int
	exportAvailCalls   int
}

func (f *auditFakeService) CreateCardSecretBatch(in cardsecretapp.CreateCardSecretBatchInput) (*cardsecretdomain.Batch, int, error) {
	f.createBatchCalls++
	if f.createBatchErr != nil {
		return nil, 0, f.createBatchErr
	}
	return &cardsecretdomain.Batch{ID: 2, BatchNo: "BATCH-20261228063224-3256", ProductID: in.ProductID, SKUID: in.SKUID}, len(in.Secrets), nil
}

func (f *auditFakeService) ImportCardSecretCSV(in cardsecretapp.ImportCardSecretCSVInput) (*cardsecretdomain.Batch, int, error) {
	f.importCSVCalls++
	if f.importCSVErr != nil {
		return nil, 0, f.importCSVErr
	}
	return &cardsecretdomain.Batch{ID: 2, BatchNo: "BATCH-20261228063224-3256", ProductID: in.ProductID, SKUID: in.SKUID}, 5, nil
}

func (f *auditFakeService) BatchUpdateCardSecretStatus(ids []uint, batchID uint, filter cardsecretapp.ListCardSecretInput, status string) (int64, error) {
	f.batchStatusCalls++
	if f.batchStatusErr != nil {
		return 0, f.batchStatusErr
	}
	return 3, nil
}

func (f *auditFakeService) BatchDeleteCardSecrets(ids []uint, batchID uint, filter cardsecretapp.ListCardSecretInput) (int64, error) {
	f.batchDeleteCalls++
	if f.batchDeleteErr != nil {
		return 0, f.batchDeleteErr
	}
	return 2, nil
}

func (f *auditFakeService) ExportCardSecrets(ids []uint, batchID uint, filter cardsecretapp.ListCardSecretInput, format string) ([]byte, string, error) {
	f.exportCalls++
	if f.exportErr != nil {
		return nil, "", f.exportErr
	}
	return []byte("CARD-AAA-0001\nCARD-BBB-0002"), "text/plain; charset=utf-8", nil
}

func (f *auditFakeService) ExportAvailableCardSecrets(in cardsecretapp.ExportAvailableCardSecretInput) (*cardsecretapp.ExportAvailableCardSecretResult, error) {
	f.exportAvailCalls++
	if f.exportAvailableErr != nil {
		return nil, f.exportAvailableErr
	}
	return &cardsecretapp.ExportAvailableCardSecretResult{
		Content:     []byte("CARD-CCC-0001\nCARD-DDD-0002"),
		ContentType: "text/plain; charset=utf-8",
		Count:       2,
	}, nil
}

func newAuditRouter(h *AdminHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("admin_id", uint(7))
		c.Set("username", "operator-admin")
		c.Set("request_id", "req-audit-001")
		c.Next()
	})
	r.POST("/admin/card-secrets/batch", h.CreateCardSecretBatch)
	r.POST("/admin/card-secrets/import", h.ImportCardSecretCSV)
	r.PATCH("/admin/card-secrets/batch-status", h.BatchUpdateCardSecretStatus)
	r.POST("/admin/card-secrets/batch-delete", h.BatchDeleteCardSecrets)
	r.POST("/admin/card-secrets/export", h.ExportCardSecrets)
	r.POST("/admin/card-secrets/export-available", h.ExportAvailableCardSecrets)
	return r
}

// auditRecordFor 取指定 action 的审计条目；找不到直接失败。
func auditRecordFor(t *testing.T, records []auditlogapp.AuthzRecord, action string) auditlogapp.AuthzRecord {
	t.Helper()
	for _, rec := range records {
		if rec.Action == action {
			return rec
		}
	}
	t.Fatalf("audit record for action %q not found; records=%+v", action, records)
	return auditlogapp.AuthzRecord{}
}

// TestCardSecretBatchCreateWritesAudit 批量录入成功后必须留痕：谁、何时、对哪个批次、
// 导入了多少张、结果如何；明细不得包含任何卡密明文。
func TestCardSecretBatchCreateWritesAudit(t *testing.T) {
	svc := &auditFakeService{}
	audit := &fakeAuditRecorder{}
	h := NewAdminHandler(svc, audit)
	r := newAuditRouter(h)

	body := `{"product_id": 11, "sku_id": 3, "secrets": ["CARD-AAA-0001", "CARD-BBB-0002", "CARD-CCC-0003", "CARD-DDD-0004", "CARD-EEE-0005"]}`
	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/batch", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.createBatchCalls != 1 {
		t.Fatalf("service called %d times, want 1", svc.createBatchCalls)
	}
	if len(audit.records) != 1 {
		t.Fatalf("audit records=%d, want 1", len(audit.records))
	}
	rec1 := auditRecordFor(t, audit.records, "card_secret.batch_create")
	if rec1.OperatorAdminID != 7 {
		t.Fatalf("operator=%d, want 7", rec1.OperatorAdminID)
	}
	if rec1.OperatorUsername != "operator-admin" {
		t.Fatalf("operator username=%q, want operator-admin", rec1.OperatorUsername)
	}
	if rec1.Object != "card_secret/batch" {
		t.Fatalf("object=%q", rec1.Object)
	}
	if rec1.Method != http.MethodPost {
		t.Fatalf("method=%q", rec1.Method)
	}
	if rec1.Detail["result"] != "success" {
		t.Fatalf("detail=%v, want result=success", rec1.Detail)
	}
	if rec1.Detail["secret_count"].(int) != 5 {
		t.Fatalf("secret_count=%v", rec1.Detail["secret_count"])
	}
	if rec1.Detail["batch_id"].(uint) != 2 {
		t.Fatalf("batch_id=%v", rec1.Detail["batch_id"])
	}
	if rec1.Detail["batch_no"].(string) != "BATCH-20261228063224-3256" {
		t.Fatalf("batch_no=%v", rec1.Detail["batch_no"])
	}
	assertNoSecretLeak(t, audit.records)
}

// TestCardSecretImportCSVWritesAudit CSV 导入成功同样留痕，明细只记数量与批次标识。
func TestCardSecretImportCSVWritesAudit(t *testing.T) {
	svc := &auditFakeService{}
	audit := &fakeAuditRecorder{}
	h := NewAdminHandler(svc, audit)
	r := newAuditRouter(h)

	var buf strings.Builder
	writer := multipart.NewWriter(&buf)
	_ = writer.WriteField("product_id", "11")
	_ = writer.WriteField("sku_id", "3")
	_ = writer.WriteField("batch_no", "BATCH-20261228063224-3256")
	fileWriter, _ := writer.CreateFormFile("file", "secrets.csv")
	_, _ = fileWriter.Write([]byte("secret\nCARD-AAA-0001\n"))
	writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/import", strings.NewReader(buf.String()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.importCSVCalls != 1 {
		t.Fatalf("service called %d times, want 1", svc.importCSVCalls)
	}
	rec1 := auditRecordFor(t, audit.records, "card_secret.import_csv")
	if rec1.OperatorAdminID != 7 {
		t.Fatalf("operator=%d, want 7", rec1.OperatorAdminID)
	}
	if rec1.Detail["result"] != "success" {
		t.Fatalf("detail=%v, want result=success", rec1.Detail)
	}
	if rec1.Detail["secret_count"].(int) != 5 {
		t.Fatalf("secret_count=%v", rec1.Detail["secret_count"])
	}
	assertNoSecretLeak(t, audit.records)
}

// TestCardSecretBatchStatusWritesAudit 批量改状态留痕：目标状态、影响行数、范围与结果。
func TestCardSecretBatchStatusWritesAudit(t *testing.T) {
	svc := &auditFakeService{}
	audit := &fakeAuditRecorder{}
	h := NewAdminHandler(svc, audit)
	r := newAuditRouter(h)

	body := `{"ids": [2, 3, 4], "batch_id": 2, "status": "used"}`
	req := httptest.NewRequest(http.MethodPatch, "/admin/card-secrets/batch-status", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.batchStatusCalls != 1 {
		t.Fatalf("service called %d times, want 1", svc.batchStatusCalls)
	}
	rec1 := auditRecordFor(t, audit.records, "card_secret.batch_status_update")
	if rec1.OperatorAdminID != 7 {
		t.Fatalf("operator=%d, want 7", rec1.OperatorAdminID)
	}
	if rec1.Detail["result"] != "success" {
		t.Fatalf("detail=%v, want result=success", rec1.Detail)
	}
	if rec1.Detail["status_to"].(string) != "used" {
		t.Fatalf("status_to=%v", rec1.Detail["status_to"])
	}
	if rec1.Detail["affected"].(int64) != 3 {
		t.Fatalf("affected=%v", rec1.Detail["affected"])
	}
	if rec1.Detail["ids_count"].(int) != 3 {
		t.Fatalf("ids_count=%v", rec1.Detail["ids_count"])
	}
	assertNoSecretLeak(t, audit.records)
}

// TestCardSecretBatchDeleteWritesAudit 批量删除留痕：影响行数、范围与结果。
func TestCardSecretBatchDeleteWritesAudit(t *testing.T) {
	svc := &auditFakeService{}
	audit := &fakeAuditRecorder{}
	h := NewAdminHandler(svc, audit)
	r := newAuditRouter(h)

	body := `{"ids": [2, 3], "batch_id": 2}`
	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/batch-delete", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.batchDeleteCalls != 1 {
		t.Fatalf("service called %d times, want 1", svc.batchDeleteCalls)
	}
	rec1 := auditRecordFor(t, audit.records, "card_secret.batch_delete")
	if rec1.OperatorAdminID != 7 {
		t.Fatalf("operator=%d, want 7", rec1.OperatorAdminID)
	}
	if rec1.Detail["result"] != "success" {
		t.Fatalf("detail=%v, want result=success", rec1.Detail)
	}
	if rec1.Detail["affected"].(int64) != 2 {
		t.Fatalf("affected=%v", rec1.Detail["affected"])
	}
	assertNoSecretLeak(t, audit.records)
}

// TestCardSecretOperationFailureStillAudited 服务端拒绝（非法请求）时同样留一条失败记录，
// 便于事后回答"谁尝试过什么操作、被哪一层挡住"。
func TestCardSecretOperationFailureStillAudited(t *testing.T) {
	svc := &auditFakeService{createBatchErr: cardsecretapp.ErrInvalid}
	audit := &fakeAuditRecorder{}
	h := NewAdminHandler(svc, audit)
	r := newAuditRouter(h)

	body := `{"product_id": 11, "secrets": ["CARD-AAA-0001"]}`
	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/batch", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if svc.createBatchCalls != 1 {
		t.Fatalf("service called %d times, want 1", svc.createBatchCalls)
	}
	rec1 := auditRecordFor(t, audit.records, "card_secret.batch_create")
	if rec1.Detail["result"] != "failed" {
		t.Fatalf("detail=%v, want result=failed", rec1.Detail)
	}
	assertNoSecretLeak(t, audit.records)
}

// TestCardSecretExportRequiresConfirmation 导出普通卡密属于明文带出操作：缺
// X-Confirm-Reveal: 1 时必须 428 拒绝，不触达服务、不留导出数据。
func TestCardSecretExportRequiresConfirmation(t *testing.T) {
	svc := &auditFakeService{}
	audit := &fakeAuditRecorder{}
	h := NewAdminHandler(svc, audit)
	r := newAuditRouter(h)

	body := `{"batch_id": 2, "format": "txt"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/export", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("status=%d body=%s, want 428", rec.Code, rec.Body.String())
	}
	if svc.exportCalls != 0 {
		t.Fatalf("export service must not be called without confirmation, calls=%d", svc.exportCalls)
	}
	if len(audit.records) != 0 {
		t.Fatalf("audit records=%d, want 0 on missing confirmation", len(audit.records))
	}
}

// TestCardSecretExportAvailableRequiresConfirmation 可用库存出库导出同样需要二次确认头。
func TestCardSecretExportAvailableRequiresConfirmation(t *testing.T) {
	svc := &auditFakeService{}
	audit := &fakeAuditRecorder{}
	h := NewAdminHandler(svc, audit)
	r := newAuditRouter(h)

	body := `{"product_id": 11, "limit": 2, "format": "txt"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/export-available", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("status=%d body=%s, want 428", rec.Code, rec.Body.String())
	}
	if svc.exportAvailCalls != 0 {
		t.Fatalf("export-available service must not be called without confirmation, calls=%d", svc.exportAvailCalls)
	}
	if len(audit.records) != 0 {
		t.Fatalf("audit records=%d, want 0 on missing confirmation", len(audit.records))
	}
}

// TestCardSecretExportWritesAudit 二次确认后的普通卡密导出留痕：条数、批次范围、格式与导出者；
// 明细与响应都不得携带卡密明文。
func TestCardSecretExportWritesAudit(t *testing.T) {
	svc := &auditFakeService{}
	audit := &fakeAuditRecorder{}
	h := NewAdminHandler(svc, audit)
	r := newAuditRouter(h)

	body := `{"batch_id": 2, "format": "txt"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/export", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Confirm-Reveal", "1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.exportCalls != 1 {
		t.Fatalf("service called %d times, want 1", svc.exportCalls)
	}
	rec1 := auditRecordFor(t, audit.records, "card_secret.export")
	if rec1.OperatorAdminID != 7 {
		t.Fatalf("operator=%d, want 7", rec1.OperatorAdminID)
	}
	if rec1.Detail["result"] != "success" {
		t.Fatalf("detail=%v, want result=success", rec1.Detail)
	}
	if rec1.Detail["exported_count"].(int) != 2 {
		t.Fatalf("exported_count=%v", rec1.Detail["exported_count"])
	}
	if rec1.Detail["batch_id"].(uint) != 2 {
		t.Fatalf("batch_id=%v", rec1.Detail["batch_id"])
	}
	if rec1.Detail["format"].(string) != "txt" {
		t.Fatalf("format=%v", rec1.Detail["format"])
	}
	assertNoSecretLeak(t, audit.records)
}

// TestCardSecretExportAvailableWritesAudit 出库导出留痕：条数、商品 / 批次范围与导出者。
func TestCardSecretExportAvailableWritesAudit(t *testing.T) {
	svc := &auditFakeService{}
	audit := &fakeAuditRecorder{}
	h := NewAdminHandler(svc, audit)
	r := newAuditRouter(h)

	body := `{"product_id": 11, "sku_id": 3, "batch_id": 2, "limit": 2, "format": "txt", "delete_after_export": true}`
	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/export-available", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Confirm-Reveal", "1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.exportAvailCalls != 1 {
		t.Fatalf("service called %d times, want 1", svc.exportAvailCalls)
	}
	rec1 := auditRecordFor(t, audit.records, "card_secret.export_available")
	if rec1.OperatorAdminID != 7 {
		t.Fatalf("operator=%d, want 7", rec1.OperatorAdminID)
	}
	if rec1.Detail["result"] != "success" {
		t.Fatalf("detail=%v, want result=success", rec1.Detail)
	}
	if rec1.Detail["exported_count"].(int) != 2 {
		t.Fatalf("exported_count=%v", rec1.Detail["exported_count"])
	}
	if rec1.Detail["product_id"].(uint) != 11 {
		t.Fatalf("product_id=%v", rec1.Detail["product_id"])
	}
	assertNoSecretLeak(t, audit.records)
}

// assertNoSecretLeak 红线：审计明细里绝不出现卡密明文 / 密文 / 指纹标记。
func assertNoSecretLeak(t *testing.T, records []auditlogapp.AuthzRecord) {
	t.Helper()
	markers := []string{"CARD-AAA", "CARD-BBB", "CARD-CCC", "CARD-DDD", "CARD-EEE", "fingerprint", "ciphertext", "secret_plaintext"}
	for _, rec := range records {
		blob, _ := json.Marshal(rec.Detail)
		for _, marker := range markers {
			if strings.Contains(string(blob), marker) {
				t.Fatalf("audit detail leaks marker %q: %s", marker, blob)
			}
		}
	}
}

// TestCardSecretExportAbortsWhenAuditWriteFails 明文码体出站前审计写失败必须 fail-closed：
// 返回 500 且响应体里不能出现任何卡密内容，否则等于「无留痕外泄」。
func TestCardSecretExportAbortsWhenAuditWriteFails(t *testing.T) {
	svc := &auditFakeService{}
	h := NewAdminHandler(svc, failingAuditRecorder{})
	r := newAuditRouter(h)

	body := `{"batch_id": 2, "format": "txt"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/export", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Confirm-Reveal", "1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// 本模块统一用 HTTP 200 + body status_code 表达业务错误码。
	if code := bodyStatusCode(t, rec); code != 500 {
		t.Fatalf("status_code=%d body=%s, want 500", code, rec.Body.String())
	}
	if svc.exportCalls != 1 {
		t.Fatalf("export service calls=%d, want 1", svc.exportCalls)
	}
	if strings.Contains(rec.Body.String(), "CARD-AAA-0001") {
		t.Fatalf("audit failure must not leak card secrets, body=%s", rec.Body.String())
	}
}

// TestCardSecretExportAvailableAbortsWhenAuditWriteFails 出库导出同口径 fail-closed。
func TestCardSecretExportAvailableAbortsWhenAuditWriteFails(t *testing.T) {
	svc := &auditFakeService{}
	h := NewAdminHandler(svc, failingAuditRecorder{})
	r := newAuditRouter(h)

	body := `{"product_id": 3, "sku_id": 9, "limit": 1, "format": "txt"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/card-secrets/export-available", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Confirm-Reveal", "1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if code := bodyStatusCode(t, rec); code != 500 {
		t.Fatalf("status_code=%d body=%s, want 500", code, rec.Body.String())
	}
	if svc.exportAvailCalls != 1 {
		t.Fatalf("export-available calls=%d, want 1", svc.exportAvailCalls)
	}
	if strings.Contains(rec.Body.String(), "CARD-") {
		t.Fatalf("audit failure must not leak card secrets, body=%s", rec.Body.String())
	}
}

func bodyStatusCode(t *testing.T, rec *httptest.ResponseRecorder) int {
	t.Helper()
	var payload struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body failed: %v (%s)", err, rec.Body.String())
	}
	return payload.StatusCode
}

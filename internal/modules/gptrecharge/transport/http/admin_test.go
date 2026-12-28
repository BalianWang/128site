package gpthttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"github.com/gin-gonic/gin"
)

type fakeAdminReadStore struct {
	task            *gptdomain.Task
	tasks           []*gptdomain.Task
	parentTasks     []*gptdomain.Task
	receipts        []*gptdomain.Receipt
	receiptsByOrder []*gptdomain.Receipt
	taskFilter      gptcontract.TaskListFilter
	receiptFilter   gptcontract.ReceiptListFilter
}

func (f *fakeAdminReadStore) GetTaskByID(id uint) (*gptdomain.Task, error) {
	return f.task, nil
}

func (f *fakeAdminReadStore) ListTasksFiltered(filter gptcontract.TaskListFilter) ([]*gptdomain.Task, int64, error) {
	f.taskFilter = filter
	return f.tasks, int64(len(f.tasks)), nil
}

func (f *fakeAdminReadStore) ListReceiptsFiltered(filter gptcontract.ReceiptListFilter) ([]*gptdomain.Receipt, int64, error) {
	f.receiptFilter = filter
	return f.receipts, int64(len(f.receipts)), nil
}

func (f *fakeAdminReadStore) ListReceiptsByOrderID(uint) ([]*gptdomain.Receipt, error) {
	return f.receiptsByOrder, nil
}

func (f *fakeAdminReadStore) ListTasksByParentOrderIDs([]uint) ([]*gptdomain.Task, error) {
	return f.parentTasks, nil
}

// countingSummaryReader 统计批量快照读取次数，用于断言列表不产生 N+1。
type countingSummaryReader struct {
	summaries map[uint]OrderSummary
	calls     int
}

func (r *countingSummaryReader) GetOrderSummariesByIDs(ids []uint) (map[uint]OrderSummary, error) {
	r.calls++
	return r.summaries, nil
}

type fakeRevealer struct {
	plaintext string
	err       error
}

func (f *fakeRevealer) DecryptContactCiphertext(string) (string, error) {
	return f.plaintext, f.err
}

type fakeRevealAuditor struct {
	records []AuditRecord
	fail    error
}

func (f *fakeRevealAuditor) RecordContactReveal(entry AuditRecord) error {
	if f.fail != nil {
		return f.fail
	}
	f.records = append(f.records, entry)
	return nil
}

type fakeReviewService struct {
	taskID     uint
	reason     string
	evidence   string
	operator   string
	called     bool
	invalid    bool
	storeError error
}

func (f *fakeReviewService) RecordReview(taskID uint, reason, evidenceRef, operator string) error {
	f.called = true
	f.taskID = taskID
	f.reason = reason
	f.evidence = evidenceRef
	f.operator = operator
	if f.storeError != nil {
		return f.storeError
	}
	if f.invalid {
		return gptcontract.ErrReviewInvalid
	}
	return nil
}

type fakeDecisionService struct {
	taskID     uint
	receiptID  uint
	evidence   string
	operator   string
	called     bool
	invalid    bool
	storeError error
}

func (f *fakeDecisionService) RecordRefundDecision(taskID, receiptID uint, evidenceRef, operator string) error {
	f.called = true
	f.taskID = taskID
	f.receiptID = receiptID
	f.evidence = evidenceRef
	f.operator = operator
	if f.storeError != nil {
		return f.storeError
	}
	if f.invalid {
		return gptcontract.ErrRefundDecisionInvalid
	}
	return nil
}

func doAdminRequest(handler *AdminHandler, method, path string, adminID uint, body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if adminID != 0 {
			c.Set("admin_id", adminID)
		}
		c.Next()
	})
	router.GET("/gpt-recharge/orders/:id", handler.GetTask)
	router.POST("/gpt-recharge/orders/:id/contact", handler.RevealContact)
	router.POST("/gpt-recharge/orders/:id/review", handler.Review)
	router.POST("/gpt-recharge/orders/:id/refund-decision", handler.RefundDecision)

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func keysOf(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func decodeAdminBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body struct {
		StatusCode int            `json:"status_code"`
		Data       map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v body=%s", err, rec.Body.String())
	}
	return body.Data
}

func decodeStatus(t *testing.T, rec *httptest.ResponseRecorder) int {
	t.Helper()
	var body struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode status: %v body=%s", err, rec.Body.String())
	}
	return body.StatusCode
}

func TestAdminRevealContactMaskedByDefaultAndAuditedPlaintext(t *testing.T) {
	task := &gptdomain.Task{ID: 42, ParentOrderID: uintPtr(1001), ContactCiphertext: "cipher"}
	store := &fakeAdminReadStore{task: task}
	auditor := &fakeRevealAuditor{}
	revealer := &fakeRevealer{plaintext: "buyer@example.com"}
	reviews := &fakeReviewService{}
	handler := NewAdminHandler(store, nil, revealer, auditor, nil, nil, reviews, nil, nil, nil, nil)

	// 默认读取：联系方式掩码，不回明文。
	rec := doAdminRequest(handler, http.MethodGet, fmt.Sprintf("/gpt-recharge/orders/%d", task.ID), 7, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("default get status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeAdminBody(t, rec)
	if got := data["contact"]; got != "••••" {
		t.Fatalf("default contact=%v, want masked", got)
	}

	// 明文查看：二次确认后解密返回明文，审计落库并断言经办人与目标任务。
	rec = doAdminContactRevealRequest(handler, "42", 7, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("reveal status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = decodeAdminBody(t, rec)
	if got := data["contact"]; got != "buyer@example.com" {
		t.Fatalf("reveal contact=%v, want plaintext", got)
	}
	if len(auditor.records) != 1 {
		t.Fatalf("audit records=%d, want 1", len(auditor.records))
	}
	record := auditor.records[0]
	if record.OperatorAdminID != 7 {
		t.Fatalf("audit operator=%d, want 7", record.OperatorAdminID)
	}
	if record.TargetID != task.ID {
		t.Fatalf("audit target=%d, want %d", record.TargetID, task.ID)
	}
	if record.Action == "" || record.Object == "" {
		t.Fatal("audit action/object must not be empty")
	}
}

func TestAdminRevealContactFailsClosedOnAuditError(t *testing.T) {
	task := &gptdomain.Task{ID: 42, ContactCiphertext: "cipher"}
	store := &fakeAdminReadStore{task: task}
	revealer := &fakeRevealer{plaintext: "buyer@example.com"}

	// 审计写入失败：500，响应不含明文。
	auditor := &fakeRevealAuditor{fail: errors.New("audit sink unavailable")}
	handler := NewAdminHandler(store, nil, revealer, auditor, nil, nil, &fakeReviewService{}, nil, nil, nil, nil)
	rec := doAdminContactRevealRequest(handler, "42", 7, true)
	if got := decodeStatus(t, rec); got != http.StatusInternalServerError {
		t.Fatalf("audit failure status=%d, want 500", got)
	}
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("audit failure response must not contain plaintext contact")
	}

	// 审计端口缺失同样 fail-closed。
	handlerNoAudit := NewAdminHandler(store, nil, revealer, nil, nil, nil, &fakeReviewService{}, nil, nil, nil, nil)
	rec = doAdminContactRevealRequest(handlerNoAudit, "42", 7, true)
	if got := decodeStatus(t, rec); got != http.StatusInternalServerError {
		t.Fatalf("nil auditor status=%d, want 500", got)
	}
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("nil auditor response must not contain plaintext contact")
	}

	// 解密失败同样不回明文。
	revealErr := &fakeRevealer{err: errors.New("decrypt failed")}
	handlerRevealErr := NewAdminHandler(store, nil, revealErr, &fakeRevealAuditor{}, nil, nil, &fakeReviewService{}, nil, nil, nil, nil)
	rec = doAdminContactRevealRequest(handlerRevealErr, "42", 7, true)
	if got := decodeStatus(t, rec); got != http.StatusInternalServerError {
		t.Fatalf("decrypt failure status=%d, want 500", got)
	}
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("decrypt failure response must not contain plaintext contact")
	}
}

// TestRevealContactRequiresConfirmation 缺 X-Confirm-Reveal 时拒绝（428），不解密、不留审计，
// 响应不携带买家联系方式明文。二次确认语义与 RevealSession 对齐。
func TestRevealContactRequiresConfirmation(t *testing.T) {
	task := &gptdomain.Task{ID: 42, ParentOrderID: uintPtr(1001), ContactCiphertext: "cipher"}
	store := &fakeAdminReadStore{task: task}
	auditor := &fakeRevealAuditor{}
	revealer := &fakeRevealer{plaintext: "buyer@example.com"}
	h := NewAdminHandler(store, nil, revealer, auditor, nil, nil, nil, nil, nil, nil, nil)

	rec := doAdminContactRevealRequest(h, "42", 7, false)
	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("status=%d body=%s, want 428", rec.Code, rec.Body.String())
	}
	if len(auditor.records) != 0 {
		t.Fatalf("audit records=%d, want 0 on missing confirmation", len(auditor.records))
	}
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("missing confirmation response must not contain plaintext contact")
	}
}

func TestAdminReviewPersistsConclusionAndRejectsInvalid(t *testing.T) {
	task := &gptdomain.Task{ID: 42, Status: gptdomain.StatusManualReview}
	store := &fakeAdminReadStore{task: task}
	reviews := &fakeReviewService{}
	handler := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, reviews, nil, nil, nil, nil)

	// 合法复核结论落库：原因 + 脱敏证据 + 经办人。
	body := `{"reason":"manual check: card key mismatch","evidence_ref":"ev-admin-001"}`
	rec := doAdminRequest(handler, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/review", task.ID), 9, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("review status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !reviews.called || reviews.taskID != task.ID {
		t.Fatalf("review service taskID=%d called=%v", reviews.taskID, reviews.called)
	}
	if reviews.reason != "manual check: card key mismatch" || reviews.evidence != "ev-admin-001" || reviews.operator != "admin:9" {
		t.Fatalf("review captured=%+v", reviews)
	}

	// 空结论拒绝。
	reviews2 := &fakeReviewService{}
	handler2 := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, reviews2, nil, nil, nil, nil)
	rec = doAdminRequest(handler2, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/review", task.ID), 9, `{"reason":"  "}`)
	if got := decodeStatus(t, rec); got != http.StatusBadRequest {
		t.Fatalf("empty reason status=%d, want 400", got)
	}
	if reviews2.called {
		t.Fatal("empty reason must not reach review service")
	}

	// 非法状态（应用层拒绝哨兵）→ 400。
	reviews3 := &fakeReviewService{invalid: true}
	handler3 := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, reviews3, nil, nil, nil, nil)
	rec = doAdminRequest(handler3, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/review", task.ID), 9, body)
	if got := decodeStatus(t, rec); got != http.StatusBadRequest {
		t.Fatalf("invalid review status=%d, want 400", got)
	}

	// 仓储落库失败 → 500。
	reviews4 := &fakeReviewService{storeError: errors.New("db unavailable")}
	handler4 := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, reviews4, nil, nil, nil, nil)
	rec = doAdminRequest(handler4, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/review", task.ID), 9, body)
	if got := decodeStatus(t, rec); got != http.StatusInternalServerError {
		t.Fatalf("store error status=%d, want 500", got)
	}
}

// fakeSessionAdminSource 记录后台会话只读事实端口的调用；可按用例指定单笔回读结果。
type fakeSessionAdminSource struct {
	listFacts []gptcontract.SessionFact
	reveal    gptcontract.SessionReveal
	revealErr error
	listIDs   []uint
	revealID  uint
}

func (f *fakeSessionAdminSource) ListSessionFacts(_ context.Context, orderIDs []uint) ([]gptcontract.SessionFact, error) {
	f.listIDs = orderIDs
	return f.listFacts, nil
}

func (f *fakeSessionAdminSource) RevealForAdmin(_ context.Context, orderID uint) (gptcontract.SessionReveal, error) {
	f.revealID = orderID
	if f.revealErr != nil {
		return gptcontract.SessionReveal{}, f.revealErr
	}
	return f.reveal, nil
}

func uintPtr(v uint) *uint { return &v }

func adminListRouter(h *AdminHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/gpt-recharge/orders", h.ListTasks)
	r.GET("/gpt-recharge/receipts", h.ListReceipts)
	return r
}

func adminTask(id, parent uint) *gptdomain.Task {
	return &gptdomain.Task{ID: id, ParentOrderID: &parent, Status: gptdomain.StatusAwaitingAuth, CreatedAt: time.Now().UTC()}
}

func TestAdminListTasksPaginatesFiltersAndBatchesSnapshots(t *testing.T) {
	store := &fakeAdminReadStore{tasks: []*gptdomain.Task{adminTask(1, 101), adminTask(2, 102), adminTask(3, 103)}}
	summaries := &countingSummaryReader{summaries: map[uint]OrderSummary{
		101: {OrderNo: "DJ-101", SKUCode: "PLUS-1", Amount: "9.90", Currency: "CNY"},
		102: {OrderNo: "DJ-102", SKUCode: "PLUS-1", Amount: "9.90", Currency: "CNY"},
		103: {OrderNo: "DJ-103", SKUCode: "PLUS-1", Amount: "9.90", Currency: "CNY"},
	}}
	h := NewAdminHandler(store, summaries, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, nil, nil, nil, nil)
	r := adminListRouter(h)

	req := httptest.NewRequest(http.MethodGet,
		"/gpt-recharge/orders?page=2&page_size=2&status=awaiting_auth&contact=buyer@example.com&created_from=2026-12-25T00:00:00Z&created_to=2026-12-25T23:59:59Z", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if store.taskFilter.Page != 2 || store.taskFilter.PageSize != 2 {
		t.Fatalf("paging not consumed: %+v", store.taskFilter)
	}
	if store.taskFilter.Status != "awaiting_auth" || store.taskFilter.Contact != "buyer@example.com" {
		t.Fatalf("filters not consumed: %+v", store.taskFilter)
	}
	if store.taskFilter.CreatedFrom == nil || store.taskFilter.CreatedTo == nil {
		t.Fatal("time range must be parsed")
	}
	// M5：3 条任务只批量查一次订单快照，查询次数不随行数线性增长。
	if summaries.calls != 1 {
		t.Fatalf("summary batch calls=%d, want 1 (no N+1)", summaries.calls)
	}

	var body struct {
		Data       []map[string]any `json:"data"`
		Pagination struct {
			Page      int   `json:"page"`
			PageSize  int   `json:"page_size"`
			Total     int64 `json:"total"`
			TotalPage int   `json:"total_page"`
		} `json:"pagination"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Pagination.Page != 2 || body.Pagination.PageSize != 2 || body.Pagination.Total != 3 {
		t.Fatalf("pagination=%+v body=%s", body.Pagination, rec.Body.String())
	}
	if len(body.Data) != 3 || body.Data[0]["order_no"] != "DJ-101" || body.Data[0]["amount"] != "9.90" {
		t.Fatalf("task views=%v", body.Data)
	}
}

func TestAdminListTasksRejectsInvalidTime(t *testing.T) {
	store := &fakeAdminReadStore{}
	h := NewAdminHandler(store, &countingSummaryReader{}, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, nil, nil, nil, nil)
	r := adminListRouter(h)
	req := httptest.NewRequest(http.MethodGet, "/gpt-recharge/orders?created_from=not-a-rfc3339", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if got := decodeStatus(t, rec); got != http.StatusBadRequest {
		t.Fatalf("business status=%d body=%s", got, rec.Body.String())
	}
}

func TestAdminListTasksPageSizeClamped(t *testing.T) {
	store := &fakeAdminReadStore{}
	h := NewAdminHandler(store, &countingSummaryReader{}, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, nil, nil, nil, nil)
	r := adminListRouter(h)
	req := httptest.NewRequest(http.MethodGet, "/gpt-recharge/orders?page_size=500", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if store.taskFilter.PageSize != 100 {
		t.Fatalf("page_size=%d, want clamped 100", store.taskFilter.PageSize)
	}
}

// TestAdminOverdueFilter `overdue=1` 只回传按不可变 paid_at 计算的 3 小时截止时点；不带该
// 参数时行为不变，不注入超时过滤。
func TestAdminOverdueFilter(t *testing.T) {
	store := &fakeAdminReadStore{tasks: []*gptdomain.Task{adminTask(1, 101)}}
	summaries := &countingSummaryReader{summaries: map[uint]OrderSummary{
		101: {OrderNo: "DJ-101", SKUCode: "PLUS-1", Amount: "9.90", Currency: "CNY", PaidAt: ptrTime(time.Now().UTC())},
	}}
	h := NewAdminHandler(store, summaries, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, nil, nil, nil, nil)
	r := adminListRouter(h)

	req := httptest.NewRequest(http.MethodGet, "/gpt-recharge/orders?overdue=1", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if store.taskFilter.OverdueBefore == nil {
		t.Fatal("overdue=1 must set OverdueBefore cutoff")
	}
	cutoff := *store.taskFilter.OverdueBefore
	if age := time.Now().UTC().Sub(cutoff); age < followUpThreshold-time.Minute {
		t.Fatalf("cutoff=%v, age=%v, want ~now-3h", cutoff, age)
	}

	// 不带 overdue 参数：行为不变，不注入超时过滤。
	req2 := httptest.NewRequest(http.MethodGet, "/gpt-recharge/orders", nil)
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if store.taskFilter.OverdueBefore != nil {
		t.Fatalf("OverdueBefore=%v, must be nil without overdue=1", store.taskFilter.OverdueBefore)
	}
}

func ptrTime(v time.Time) *time.Time { return &v }

func TestAdminListReceiptsFiltersAndPaginates(t *testing.T) {
	orderID := uint(101)
	receipt := &gptdomain.Receipt{ID: 7, OrderID: &orderID, ChannelTradeNo: "T-1", Disposition: "attributed", Currency: "CNY"}
	store := &fakeAdminReadStore{receipts: []*gptdomain.Receipt{receipt}}
	h := NewAdminHandler(store, &countingSummaryReader{}, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, nil, nil, nil, nil)
	r := adminListRouter(h)

	req := httptest.NewRequest(http.MethodGet, "/gpt-recharge/receipts?disposition=attributed&trade_no=T-1&page=1&page_size=10", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if store.receiptFilter.Disposition != "attributed" || store.receiptFilter.TradeNo != "T-1" {
		t.Fatalf("receipt filters not consumed: %+v", store.receiptFilter)
	}
	if store.receiptFilter.Page != 1 || store.receiptFilter.PageSize != 10 {
		t.Fatalf("receipt paging not consumed: %+v", store.receiptFilter)
	}
	var body struct {
		Data       []map[string]any `json:"data"`
		Pagination struct {
			Total int64 `json:"total"`
		} `json:"pagination"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Pagination.Total != 1 || len(body.Data) != 1 {
		t.Fatalf("body=%s", rec.Body.String())
	}
}

// fakeQueryService 记录后台补查走了哪条通道（Poll 推进状态 / Requery 只取证）。
type fakeQueryService struct {
	polled     bool
	requeried  bool
	taskID     uint
	attempt    uint64
	err        error
	conclusion gptcontract.RequeryConclusion
	hasLatest  bool
}

func (f *fakeQueryService) Poll(_ context.Context, taskID uint, attempt uint64) error {
	f.polled = true
	f.taskID = taskID
	f.attempt = attempt
	return f.err
}

func (f *fakeQueryService) Requery(_ context.Context, taskID uint, attempt uint64) (gptcontract.RequeryConclusion, error) {
	f.requeried = true
	f.taskID = taskID
	f.attempt = attempt
	if f.err != nil {
		return gptcontract.RequeryConclusion{}, f.err
	}
	return f.conclusion, nil
}

func (f *fakeQueryService) LatestRequery(_ uint) (gptcontract.RequeryConclusion, bool, error) {
	if f.err != nil || !f.hasLatest {
		return gptcontract.RequeryConclusion{}, false, f.err
	}
	return f.conclusion, true, nil
}

func doAdminQueryRequest(handler *AdminHandler, taskID string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/gpt-recharge/orders/:id/query", handler.Query)
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/"+taskID+"/query", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// TestAdminQueryRoutesManualReviewToRequery 缺陷 22：已冻结 / 转人工的任务只能走
// 只读取证补查（Requery），在途任务仍走会推进状态的 Poll。
func TestAdminQueryRoutesManualReviewToRequery(t *testing.T) {
	cases := []struct {
		name        string
		task        *gptdomain.Task
		wantPoll    bool
		wantRequery bool
	}{
		{
			name:     "in_flight_uses_poll",
			task:     &gptdomain.Task{ID: 51, AttemptNo: 2, Status: gptdomain.StatusProcessing},
			wantPoll: true,
		},
		{
			name:        "manual_review_uses_requery",
			task:        &gptdomain.Task{ID: 52, AttemptNo: 3, Status: gptdomain.StatusManualReview, FrozenReason: "result_conflict"},
			wantRequery: true,
		},
		{
			name:        "frozen_in_flight_uses_requery",
			task:        &gptdomain.Task{ID: 53, AttemptNo: 1, Status: gptdomain.StatusVerification, FrozenReason: "card_key_mismatch"},
			wantRequery: true,
		},
	}
	for _, tc := range cases {
		store := &fakeAdminReadStore{task: tc.task}
		query := &fakeQueryService{}
		handler := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, &fakeRefundService{}, query, &fakeReviewService{}, nil, nil, nil, nil)

		rec := doAdminQueryRequest(handler, fmt.Sprintf("%d", tc.task.ID))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: http code=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
		if query.polled != tc.wantPoll || query.requeried != tc.wantRequery {
			t.Fatalf("%s: polled=%v requeried=%v, want polled=%v requeried=%v",
				tc.name, query.polled, query.requeried, tc.wantPoll, tc.wantRequery)
		}
		if query.taskID != tc.task.ID || query.attempt != uint64(tc.task.AttemptNo) {
			t.Fatalf("%s: routed task=%d attempt=%d", tc.name, query.taskID, query.attempt)
		}
	}
}

// R06 验收（第三轮复核 N15 残留）：同一父单下"正常款已冻结"时，独立异常款的收款行
// 不能被挂上那条任务——挂上去后台就把正常款的冻结原因套到异常款身上，退款/冲正按钮
// 一起变灰，运营再怎么点也操作不了本该独立处理的重复实收。
func TestAdminListReceiptsScopesParentTaskToAttributedRows(t *testing.T) {
	orderID := uint(101)
	frozen := &gptdomain.Task{
		ID:            9,
		ParentOrderID: &orderID,
		Status:        gptdomain.StatusManualReview,
		FrozenReason:  "上游冲正冻结",
		CreatedAt:     time.Now().UTC(),
	}
	store := &fakeAdminReadStore{
		parentTasks: []*gptdomain.Task{frozen},
		receipts: []*gptdomain.Receipt{
			{ID: 7, OrderID: &orderID, ChannelTradeNo: "T-ATT", Disposition: gptdomain.ReceiptDispositionAttributed, Currency: "CNY"},
			{ID: 8, OrderID: &orderID, ChannelTradeNo: "T-EXC", Disposition: gptdomain.ReceiptDispositionException, Currency: "CNY"},
		},
	}
	h := NewAdminHandler(store, &countingSummaryReader{}, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, nil, nil, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/gpt-recharge/receipts", nil)
	rec := httptest.NewRecorder()
	adminListRouter(h).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data []struct {
			TradeNo string         `json:"channel_trade_no"`
			Task    map[string]any `json:"task"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	tasks := map[string]map[string]any{}
	for _, row := range body.Data {
		tasks[row.TradeNo] = row.Task
	}
	attributedTask := tasks["T-ATT"]
	if attributedTask == nil || attributedTask["frozen_reason"] != "上游冲正冻结" {
		t.Fatalf("attributed row task=%v, want frozen parent task", attributedTask)
	}
	if exceptionTask := tasks["T-EXC"]; exceptionTask != nil {
		t.Fatalf("exception row carries parent task %v: its own disposition must decide the actions", exceptionTask)
	}
}

// TestReviewS04QueryReturnsConclusionAndDetailReadsBack 缺陷 5 / S04：补查响应必须带回
// 脱敏结论，任务详情必须能回读到最近一条结论（刷新后仍可见）。此前后台只拿到
// {"queried":true}，查到了什么全靠猜。
func TestReviewS04QueryReturnsConclusionAndDetailReadsBack(t *testing.T) {
	conclusion := gptcontract.RequeryConclusion{
		Outcome:   gptcontract.RequeryOutcomeUpstreamSucceeded,
		Status:    "succeeded",
		AttemptNo: 2,
		At:        time.Now().UTC(),
	}
	store := &fakeAdminReadStore{task: &gptdomain.Task{
		ID: 61, AttemptNo: 2, Status: gptdomain.StatusManualReview, FrozenReason: "result_conflict",
	}}
	query := &fakeQueryService{conclusion: conclusion, hasLatest: true}
	handler := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, &fakeRefundService{}, query, &fakeReviewService{}, nil, nil, nil, nil)

	rec := doAdminQueryRequest(handler, "61")
	if rec.Code != http.StatusOK {
		t.Fatalf("query http code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, gptcontract.RequeryOutcomeUpstreamSucceeded) {
		t.Fatalf("query response lost the conclusion: %s", body)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/gpt-recharge/orders/:id", handler.GetTask)
	req := httptest.NewRequest(http.MethodGet, "/gpt-recharge/orders/61", nil)
	detail := httptest.NewRecorder()
	router.ServeHTTP(detail, req)
	if detail.Code != http.StatusOK {
		t.Fatalf("detail http code=%d body=%s", detail.Code, detail.Body.String())
	}
	if !strings.Contains(detail.Body.String(), gptcontract.RequeryOutcomeUpstreamSucceeded) {
		t.Fatalf("task detail must surface last requery conclusion: %s", detail.Body.String())
	}
}

// TestAdminRefundDecisionRegistersAndRejectsInvalid 退款裁决端点：有权限登记裁决，绑定收款行 /
// 证据 / 经办人；缺收款行 400 不触达服务，应用层拒绝哨兵同样 400。
func TestAdminRefundDecisionRegistersAndRejectsInvalid(t *testing.T) {
	task := &gptdomain.Task{ID: 42, Status: gptdomain.StatusManualReview}
	store := &fakeAdminReadStore{task: task}

	// 有权限：合法裁决落库。
	decisions := &fakeDecisionService{}
	handler := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, decisions, nil, nil, nil)
	body := `{"receipt_id": 17, "evidence_ref": "ev-decision-001"}`
	rec := doAdminRequest(handler, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/refund-decision", task.ID), 9, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("decision status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !decisions.called || decisions.taskID != task.ID || decisions.receiptID != 17 {
		t.Fatalf("decision captured=%+v", decisions)
	}
	if decisions.evidence != "ev-decision-001" || decisions.operator != "admin:9" {
		t.Fatalf("decision captured=%+v", decisions)
	}

	// 缺收款行 → 400，不触达服务。
	decisions2 := &fakeDecisionService{}
	handler2 := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, decisions2, nil, nil, nil)
	rec = doAdminRequest(handler2, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/refund-decision", task.ID), 9, `{"evidence_ref":"ev-decision-002"}`)
	if got := decodeStatus(t, rec); got != http.StatusBadRequest {
		t.Fatalf("missing receipt status=%d, want 400", got)
	}
	if decisions2.called {
		t.Fatal("missing receipt must not reach decision service")
	}

	// 无权裁决（应用层拒绝哨兵）→ 400。
	decisions3 := &fakeDecisionService{invalid: true}
	handler3 := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, decisions3, nil, nil, nil)
	rec = doAdminRequest(handler3, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/refund-decision", task.ID), 9, body)
	if got := decodeStatus(t, rec); got != http.StatusBadRequest {
		t.Fatalf("invalid decision status=%d, want 400", got)
	}
}

// 明文泄露面红线：令牌 / 上游密钥名与原文一律不得出现在后台响应、审计 detail 或错误串里。
var sessionLeakMarkers = []string{"tok-secret", "sess-secret", "accessToken", "sessionToken", "access_token", "session_token"}

func assertNoSessionLeak(t *testing.T, body string, records []AuditRecord) {
	t.Helper()
	for _, marker := range sessionLeakMarkers {
		if strings.Contains(body, marker) {
			t.Fatalf("response body leaks session marker %q: %s", marker, body)
		}
	}
	for _, record := range records {
		blob, _ := json.Marshal(record)
		for _, marker := range sessionLeakMarkers {
			if strings.Contains(string(blob), marker) {
				t.Fatalf("audit record leaks session marker %q: %s", marker, blob)
			}
		}
	}
}

func doAdminContactRevealRequest(handler *AdminHandler, taskID string, adminID uint, confirmed bool) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if adminID != 0 {
			c.Set("admin_id", adminID)
		}
		c.Next()
	})
	router.POST("/gpt-recharge/orders/:id/contact", handler.RevealContact)
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/"+taskID+"/contact", nil)
	if confirmed {
		req.Header.Set("X-Confirm-Reveal", "1")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func doAdminRevealRequest(handler *AdminHandler, taskID string, adminID uint, confirmed bool) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if adminID != 0 {
			c.Set("admin_id", adminID)
		}
		c.Next()
	})
	router.POST("/gpt-recharge/orders/:id/reveal-session", handler.RevealSession)
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/"+taskID+"/reveal-session", nil)
	if confirmed {
		req.Header.Set("X-Confirm-Reveal", "1")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// TestAdminListCarriesSessionMaskFacts 列表只回会话掩码事实（状态 / 掩码邮箱 / 擦除时点），
// 不回完整邮箱与任何凭据原文；批量事实按父订单 ID 对齐。
func TestAdminListCarriesSessionMaskFacts(t *testing.T) {
	store := &fakeAdminReadStore{tasks: []*gptdomain.Task{adminTask(1, 101), adminTask(2, 102)}}
	sessions := &fakeSessionAdminSource{listFacts: []gptcontract.SessionFact{
		{OrderID: 101, State: "attached", EmailMasked: "b***@e***.com", AccountMasked: "acc***", ErasedAt: nil},
		{OrderID: 102, State: "erased", EmailMasked: "", AccountMasked: "", ErasedAt: ptrTime(time.Now().UTC())},
	}}
	h := NewAdminHandler(store, &countingSummaryReader{}, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, nil, nil, sessions, nil, nil)
	r := adminListRouter(h)

	req := httptest.NewRequest(http.MethodGet, "/gpt-recharge/orders?status=awaiting_auth", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sessions.listIDs) != 2 {
		t.Fatalf("batch session facts called with IDs=%v, want 2", sessions.listIDs)
	}
	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Data) != 2 {
		t.Fatalf("data=%v", body.Data)
	}
	first := body.Data[0]
	if first["session_state"] != "attached" || first["session_email_masked"] != "b***@e***.com" {
		t.Fatalf("first row session facts=%v", first)
	}
	if first["session_erased_at"] != nil {
		t.Fatalf("first row erased_at=%v, want nil", first["session_erased_at"])
	}
	second := body.Data[1]
	if second["session_state"] != "erased" || second["session_erased_at"] == nil {
		t.Fatalf("second row session facts=%v", second)
	}
	assertNoSessionLeak(t, rec.Body.String(), nil)
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("list must not carry full session email")
	}
}

// TestRevealSessionRequiresConfirmation 缺 X-Confirm-Reveal 时拒绝（428），不读会话、不留审计。
func TestRevealSessionRequiresConfirmation(t *testing.T) {
	task := &gptdomain.Task{ID: 42, ParentOrderID: uintPtr(1001)}
	store := &fakeAdminReadStore{task: task}
	auditor := &fakeRevealAuditor{}
	sessions := &fakeSessionAdminSource{}
	h := NewAdminHandler(store, nil, &fakeRevealer{}, auditor, nil, nil, nil, nil, sessions, nil, nil)

	rec := doAdminRevealRequest(h, "42", 7, false)
	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("status=%d body=%s, want 428", rec.Code, rec.Body.String())
	}
	if len(auditor.records) != 0 {
		t.Fatalf("audit records=%d, want 0 on missing confirmation", len(auditor.records))
	}
	if sessions.revealID != 0 {
		t.Fatal("session source must not be called without confirmation")
	}
	assertNoSessionLeak(t, rec.Body.String(), auditor.records)
}

// TestRevealSessionReturnsControlledFactsAndAudits 二次确认后只回受控 PII（完整邮箱仅此一项）
// 与掩码账号 / 状态 / 擦除时点 / 指纹；令牌与密文绝不回传，审计留痕一次，响应不缓存。
func TestRevealSessionReturnsControlledFactsAndAudits(t *testing.T) {
	task := &gptdomain.Task{ID: 42, ParentOrderID: uintPtr(1001)}
	store := &fakeAdminReadStore{task: task}
	auditor := &fakeRevealAuditor{}
	sessions := &fakeSessionAdminSource{reveal: gptcontract.SessionReveal{
		State:       "attached",
		Email:       "buyer@example.com",
		AccountID:   "acc***",
		ErasedAt:    nil,
		Fingerprint: "fp-123",
		Revealable:  true,
	}}
	h := NewAdminHandler(store, nil, &fakeRevealer{}, auditor, nil, nil, nil, nil, sessions, nil, nil)

	rec := doAdminRevealRequest(h, "42", 7, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeAdminBody(t, rec)
	wantKeys := map[string]bool{
		"session_state": true, "email": true, "account": true,
		"erased_at": true, "evidence_fingerprint": true, "revealable": true,
	}
	if len(data) != len(wantKeys) {
		t.Fatalf("reveal body keys=%v, want exactly six keys: %v", keysOf(data), keysOf(data))
	}
	for k := range wantKeys {
		if _, ok := data[k]; !ok {
			t.Fatalf("reveal body missing key %q, keys=%v", k, keysOf(data))
		}
	}
	if data["email"] != "buyer@example.com" || data["account"] != "acc***" {
		t.Fatalf("reveal facts=%v", data)
	}
	if data["session_state"] != "attached" || data["evidence_fingerprint"] != "fp-123" {
		t.Fatalf("reveal facts=%v", data)
	}
	if data["revealable"] != true {
		t.Fatalf("revealable=%v", data["revealable"])
	}
	if cache := rec.Header().Get("Cache-Control"); cache != "no-store" {
		t.Fatalf("Cache-Control=%q, want no-store", cache)
	}
	if len(auditor.records) != 1 {
		t.Fatalf("audit records=%d, want 1", len(auditor.records))
	}
	record := auditor.records[0]
	if record.Action != "recharge_session_reveal" || record.OperatorAdminID != 7 || record.TargetID != task.ID {
		t.Fatalf("audit record=%+v", record)
	}
	if record.Detail["fingerprint"] != "fp-123" {
		t.Fatalf("audit detail=%+v", record.Detail)
	}
	assertNoSessionLeak(t, rec.Body.String(), auditor.records)
}

// TestRevealSessionAlreadyErasedAuditsRejectedAttempt 密文已擦除 / 无绑定会话：410 拒绝，
// 仍写一条被拒查看尝试的审计；响应不携带邮箱或凭据。
func TestRevealSessionAlreadyErasedAuditsRejectedAttempt(t *testing.T) {
	task := &gptdomain.Task{ID: 42, ParentOrderID: uintPtr(1001)}
	store := &fakeAdminReadStore{task: task}
	auditor := &fakeRevealAuditor{}
	sessions := &fakeSessionAdminSource{reveal: gptcontract.SessionReveal{
		State:      "erased",
		Revealable: false,
	}}
	h := NewAdminHandler(store, nil, &fakeRevealer{}, auditor, nil, nil, nil, nil, sessions, nil, nil)

	rec := doAdminRevealRequest(h, "42", 7, true)
	if rec.Code != http.StatusGone {
		t.Fatalf("status=%d body=%s, want 410", rec.Code, rec.Body.String())
	}
	if len(auditor.records) != 1 {
		t.Fatalf("audit records=%d, want 1 rejected attempt", len(auditor.records))
	}
	record := auditor.records[0]
	if record.Action != "recharge_session_reveal" {
		t.Fatalf("audit action=%q", record.Action)
	}
	if record.Detail["rejected"] != true {
		t.Fatalf("audit detail=%+v, want rejected=true", record.Detail)
	}
	assertNoSessionLeak(t, rec.Body.String(), auditor.records)
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("erased response must not carry email")
	}
}

// TestRevealSessionAuditFailureFailsClosed 审计写失败时 fail-closed 500，响应不带明文。
func TestRevealSessionAuditFailureFailsClosed(t *testing.T) {
	task := &gptdomain.Task{ID: 42, ParentOrderID: uintPtr(1001)}
	store := &fakeAdminReadStore{task: task}
	auditor := &fakeRevealAuditor{fail: errors.New("audit sink unavailable")}
	sessions := &fakeSessionAdminSource{reveal: gptcontract.SessionReveal{
		State: "attached", Email: "buyer@example.com", Revealable: true,
	}}
	h := NewAdminHandler(store, nil, &fakeRevealer{}, auditor, nil, nil, nil, nil, sessions, nil, nil)

	rec := doAdminRevealRequest(h, "42", 7, true)
	if got := decodeStatus(t, rec); got != http.StatusInternalServerError {
		t.Fatalf("audit failure status=%d, want 500", got)
	}
	assertNoSessionLeak(t, rec.Body.String(), auditor.records)
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("audit failure response must not carry email")
	}
}

// fakeBreakerAdmin 熔断后台端口替身；记录恢复入参与调用次数，便于审计先后次序断言。
type fakeBreakerAdmin struct {
	view           gptcontract.BreakerView
	err            error
	recoverCalled  bool
	recoverAdminID uint
	recoverReason  string
}

func (f *fakeBreakerAdmin) Status() (gptcontract.BreakerView, error) { return f.view, f.err }

func (f *fakeBreakerAdmin) Recover(adminID uint, reason string) (gptcontract.BreakerView, error) {
	f.recoverCalled = true
	f.recoverAdminID = adminID
	f.recoverReason = reason
	return f.view, f.err
}

func breakerRouter(handler *AdminHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("admin_id", uint(7))
		c.Next()
	})
	router.GET("/gpt-recharge/breaker", handler.GetBreaker)
	router.POST("/gpt-recharge/breaker/recover", handler.RecoverBreaker)
	return router
}

// TestGetBreakerReturnsReadOnlyStatus 只读端点返回熔断视图：开关、各类计数与恢复留痕，
// 不含凭据 / 邮箱 / 卡密。
func TestGetBreakerReturnsReadOnlyStatus(t *testing.T) {
	breaker := &fakeBreakerAdmin{view: gptcontract.BreakerView{
		Open:     true,
		Streak:   map[string]int{"40022": 5},
		OpenedAt: "2026-12-27T01:00:00Z",
	}}
	handler := NewAdminHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, breaker, nil)

	rec := httptest.NewRecorder()
	breakerRouter(handler).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/breaker", nil))
	if code := decodeStatus(t, rec); code != 0 {
		t.Fatalf("status_code=%d body=%s", code, rec.Body.String())
	}
	data := decodeAdminBody(t, rec)
	raw, ok := data["breaker"].(map[string]any)
	if !ok {
		t.Fatalf("breaker view missing: %s", rec.Body.String())
	}
	if raw["open"] != true {
		t.Fatalf("open=%v, want true", raw["open"])
	}
	streak, _ := raw["streak"].(map[string]any)
	if streak["40022"] != float64(5) {
		t.Fatalf("streak=%v", streak)
	}
}

// TestRecoverBreakerRejectsEmptyReason 空 reason 拒绝，不落恢复、不写审计。
func TestRecoverBreakerRejectsEmptyReason(t *testing.T) {
	breaker := &fakeBreakerAdmin{}
	auditor := &fakeRevealAuditor{}
	handler := NewAdminHandler(nil, nil, nil, auditor, nil, nil, nil, nil, nil, breaker, nil)

	rec := httptest.NewRecorder()
	breakerRouter(handler).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gpt-recharge/breaker/recover", strings.NewReader(`{"reason":"  "}`)))
	if code := decodeStatus(t, rec); code != http.StatusBadRequest {
		t.Fatalf("status_code=%d body=%s, want 400", code, rec.Body.String())
	}
	if breaker.recoverCalled {
		t.Fatal("recover must not be called with empty reason")
	}
	if len(auditor.records) != 0 {
		t.Fatalf("audit must not be written for rejected recover: %#v", auditor.records)
	}
}

// TestRecoverBreakerRejectsOversizedReason 超过 200 字的 reason 拒绝。
func TestRecoverBreakerAdminHandlerRejectsOversizedReason(t *testing.T) {
	breaker := &fakeBreakerAdmin{}
	handler := NewAdminHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, breaker, nil)
	reason := strings.Repeat("已", 201)
	body, _ := json.Marshal(map[string]string{"reason": reason})

	rec := httptest.NewRecorder()
	breakerRouter(handler).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gpt-recharge/breaker/recover", strings.NewReader(string(body))))
	if code := decodeStatus(t, rec); code != http.StatusBadRequest {
		t.Fatalf("status_code=%d body=%s, want 400", code, rec.Body.String())
	}
	if breaker.recoverCalled {
		t.Fatal("recover must not be called with oversized reason")
	}
}

// TestRecoverBreakerAuditsThenRecovers 审计先于恢复落库：成功时记录经办人与原因，
// 再调用恢复端口；视图回传不含敏感原文。
func TestRecoverBreakerAuditsThenRecovers(t *testing.T) {
	breaker := &fakeBreakerAdmin{view: gptcontract.BreakerView{Open: false, Streak: map[string]int{}}}
	auditor := &fakeRevealAuditor{}
	handler := NewAdminHandler(nil, nil, nil, auditor, nil, nil, nil, nil, nil, breaker, nil)

	rec := httptest.NewRecorder()
	breakerRouter(handler).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gpt-recharge/breaker/recover", strings.NewReader(`{"reason":"上游已恢复，复核通过"}`)))
	if code := decodeStatus(t, rec); code != 0 {
		t.Fatalf("status_code=%d body=%s", code, rec.Body.String())
	}
	if !breaker.recoverCalled || breaker.recoverAdminID != 7 || breaker.recoverReason != "上游已恢复，复核通过" {
		t.Fatalf("recover not invoked correctly: %#v", breaker)
	}
	if len(auditor.records) != 1 {
		t.Fatalf("audit records=%d, want 1", len(auditor.records))
	}
	entry := auditor.records[0]
	if entry.Action != "gpt_recharge.breaker_recover" || entry.Object != "gpt_recharge/breaker" {
		t.Fatalf("audit action/object=%#v", entry)
	}
	if entry.Detail["reason"] != "上游已恢复，复核通过" {
		t.Fatalf("audit reason=%v", entry.Detail["reason"])
	}
}

// TestRecoverBreakerAuditFailureBlocks 审计失败时 fail-closed：恢复端口不得被调用。
func TestRecoverBreakerAuditFailureBlocks(t *testing.T) {
	breaker := &fakeBreakerAdmin{}
	auditor := &fakeRevealAuditor{fail: errors.New("audit sink unavailable")}
	handler := NewAdminHandler(nil, nil, nil, auditor, nil, nil, nil, nil, nil, breaker, nil)

	rec := httptest.NewRecorder()
	breakerRouter(handler).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gpt-recharge/breaker/recover", strings.NewReader(`{"reason":"上游已恢复"}`)))
	if code := decodeStatus(t, rec); code != http.StatusInternalServerError {
		t.Fatalf("status_code=%d body=%s, want 500", code, rec.Body.String())
	}
	if breaker.recoverCalled {
		t.Fatal("recover must not be called when audit fails")
	}
}

// fakeSaleSwitchAdmin 开售开关后台端口替身：记录调用并返回固定视图 / 错误。
type fakeSaleSwitchAdmin struct {
	view      gptcontract.SaleSwitchView
	err       error
	setCalled bool
	setAdmin  uint
	setOn     bool
	setReason string
}

func (f *fakeSaleSwitchAdmin) State() (gptcontract.SaleSwitchView, error) { return f.view, f.err }

func (f *fakeSaleSwitchAdmin) Set(adminID uint, enabled bool, reason string) (gptcontract.SaleSwitchView, error) {
	f.setCalled = true
	f.setAdmin = adminID
	f.setOn = enabled
	f.setReason = reason
	return f.view, f.err
}

func saleSwitchRouter(handler *AdminHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("admin_id", uint(7))
		c.Next()
	})
	router.GET("/gpt-recharge/sale-switch", handler.GetSaleSwitch)
	router.POST("/gpt-recharge/sale-switch", handler.SetSaleSwitch)
	return router
}

// TestGetSaleSwitchReturnsAuditedState 只读端点回传开关、操作者、原因与时间，不含敏感原文。
func TestGetSaleSwitchReturnsAuditedState(t *testing.T) {
	sw := &fakeSaleSwitchAdmin{view: gptcontract.SaleSwitchView{
		Enabled:   true,
		Operator:  "admin:7",
		Reason:    "真付联调开售",
		UpdatedAt: "2026-12-27T10:00:00Z",
	}}
	handler := NewAdminHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, sw)

	rec := httptest.NewRecorder()
	saleSwitchRouter(handler).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/sale-switch", nil))
	if code := decodeStatus(t, rec); code != 0 {
		t.Fatalf("status_code=%d body=%s", code, rec.Body.String())
	}
	raw, ok := decodeAdminBody(t, rec)["sale_switch"].(map[string]any)
	if !ok {
		t.Fatalf("sale switch view missing: %s", rec.Body.String())
	}
	if raw["enabled"] != true || raw["operator"] != "admin:7" || raw["reason"] != "真付联调开售" {
		t.Fatalf("view=%v", raw)
	}
}

// TestSetSaleSwitchRejectsInvalidInput 缺少 enabled / 空原因 / 超长原因一律拒绝，
// 且既不写审计也不调用开关端口。
func TestSetSaleSwitchRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "missing_enabled", body: `{"reason":"开售"}`},
		{name: "blank_reason", body: `{"enabled":true,"reason":"   "}`},
		{name: "oversized_reason", body: `{"enabled":true,"reason":"` + strings.Repeat("已", 201) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := &fakeSaleSwitchAdmin{}
			auditor := &fakeRevealAuditor{}
			handler := NewAdminHandler(nil, nil, nil, auditor, nil, nil, nil, nil, nil, nil, sw)
			rec := httptest.NewRecorder()
			saleSwitchRouter(handler).ServeHTTP(rec,
				httptest.NewRequest(http.MethodPost, "/gpt-recharge/sale-switch", strings.NewReader(tc.body)))
			if code := decodeStatus(t, rec); code != http.StatusBadRequest {
				t.Fatalf("status_code=%d body=%s, want 400", code, rec.Body.String())
			}
			if sw.setCalled {
				t.Fatal("sale switch must not be written for rejected input")
			}
			if len(auditor.records) != 0 {
				t.Fatalf("audit must not be written for rejected input: %#v", auditor.records)
			}
		})
	}
}

// TestSetSaleSwitchAuditsThenWrites 审计先于写入：成功时留痕经办人 / 开关 / 原因，
// 再调用开关端口，最后回传留痕视图。
func TestSetSaleSwitchAuditsThenWrites(t *testing.T) {
	sw := &fakeSaleSwitchAdmin{view: gptcontract.SaleSwitchView{
		Enabled: true, Operator: "admin:7", Reason: "真付联调开售", UpdatedAt: "2026-12-27T10:00:00Z",
	}}
	auditor := &fakeRevealAuditor{}
	handler := NewAdminHandler(nil, nil, nil, auditor, nil, nil, nil, nil, nil, nil, sw)

	rec := httptest.NewRecorder()
	saleSwitchRouter(handler).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gpt-recharge/sale-switch",
		strings.NewReader(`{"enabled":true,"reason":" 真付联调开售 "}`)))
	if code := decodeStatus(t, rec); code != 0 {
		t.Fatalf("status_code=%d body=%s", code, rec.Body.String())
	}
	if !sw.setCalled || sw.setAdmin != 7 || !sw.setOn || sw.setReason != "真付联调开售" {
		t.Fatalf("sale switch not invoked correctly: %#v", sw)
	}
	if len(auditor.records) != 1 {
		t.Fatalf("audit records=%d, want 1", len(auditor.records))
	}
	entry := auditor.records[0]
	if entry.Action != "gpt_recharge.sale_switch" || entry.Object != "gpt_recharge/sale_switch" {
		t.Fatalf("audit action/object=%#v", entry)
	}
	if entry.Detail["enabled"] != true || entry.Detail["reason"] != "真付联调开售" {
		t.Fatalf("audit detail=%v", entry.Detail)
	}
	raw, _ := decodeAdminBody(t, rec)["sale_switch"].(map[string]any)
	if raw["enabled"] != true {
		t.Fatalf("response view=%v", raw)
	}
}

// TestSetSaleSwitchFailsClosedWithoutAudit 无审计出口 / 审计失败时 fail-closed：
// 不得产生无留痕的开售或停售，开关端口不被调用。
func TestSetSaleSwitchFailsClosedWithoutAudit(t *testing.T) {
	t.Run("no_auditor", func(t *testing.T) {
		sw := &fakeSaleSwitchAdmin{}
		handler := NewAdminHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, sw)
		rec := httptest.NewRecorder()
		saleSwitchRouter(handler).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gpt-recharge/sale-switch",
			strings.NewReader(`{"enabled":true,"reason":"开售"}`)))
		if code := decodeStatus(t, rec); code != http.StatusInternalServerError {
			t.Fatalf("status_code=%d body=%s, want 500", code, rec.Body.String())
		}
		if sw.setCalled {
			t.Fatal("sale switch must not be written without audit")
		}
	})
	t.Run("audit_error", func(t *testing.T) {
		sw := &fakeSaleSwitchAdmin{}
		auditor := &fakeRevealAuditor{fail: errors.New("audit sink unavailable")}
		handler := NewAdminHandler(nil, nil, nil, auditor, nil, nil, nil, nil, nil, nil, sw)
		rec := httptest.NewRecorder()
		saleSwitchRouter(handler).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gpt-recharge/sale-switch",
			strings.NewReader(`{"enabled":true,"reason":"开售"}`)))
		if code := decodeStatus(t, rec); code != http.StatusInternalServerError {
			t.Fatalf("status_code=%d body=%s, want 500", code, rec.Body.String())
		}
		if sw.setCalled {
			t.Fatal("sale switch must not be written when audit fails")
		}
	})
}

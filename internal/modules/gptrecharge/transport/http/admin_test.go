package gpthttp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"

	"github.com/gin-gonic/gin"
)

type fakeAdminReadStore struct {
	task *gptdomain.Task
}

func (f *fakeAdminReadStore) GetTaskByID(id uint) (*gptdomain.Task, error) {
	return f.task, nil
}

func (f *fakeAdminReadStore) ListTasks(uint, int) ([]*gptdomain.Task, error) { return nil, nil }

func (f *fakeAdminReadStore) ListReceipts(uint, int) ([]*gptdomain.Receipt, error) { return nil, nil }

func (f *fakeAdminReadStore) ListReceiptsByOrderID(uint) ([]*gptdomain.Receipt, error) {
	return nil, nil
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

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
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
	handler := NewAdminHandler(store, nil, revealer, auditor, nil, nil, reviews)

	// 默认读取：联系方式掩码，不回明文。
	rec := doAdminRequest(handler, http.MethodGet, fmt.Sprintf("/gpt-recharge/orders/%d", task.ID), 7, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("default get status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeAdminBody(t, rec)
	if got := data["contact"]; got != "••••" {
		t.Fatalf("default contact=%v, want masked", got)
	}

	// 明文查看：解密返回明文，审计落库并断言经办人与目标任务。
	rec = doAdminRequest(handler, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/contact", task.ID), 7, "")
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
	handler := NewAdminHandler(store, nil, revealer, auditor, nil, nil, &fakeReviewService{})
	rec := doAdminRequest(handler, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/contact", task.ID), 7, "")
	if got := decodeStatus(t, rec); got != http.StatusInternalServerError {
		t.Fatalf("audit failure status=%d, want 500", got)
	}
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("audit failure response must not contain plaintext contact")
	}

	// 审计端口缺失同样 fail-closed。
	handlerNoAudit := NewAdminHandler(store, nil, revealer, nil, nil, nil, &fakeReviewService{})
	rec = doAdminRequest(handlerNoAudit, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/contact", task.ID), 7, "")
	if got := decodeStatus(t, rec); got != http.StatusInternalServerError {
		t.Fatalf("nil auditor status=%d, want 500", got)
	}
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("nil auditor response must not contain plaintext contact")
	}

	// 解密失败同样不回明文。
	revealErr := &fakeRevealer{err: errors.New("decrypt failed")}
	handlerRevealErr := NewAdminHandler(store, nil, revealErr, &fakeRevealAuditor{}, nil, nil, &fakeReviewService{})
	rec = doAdminRequest(handlerRevealErr, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/contact", task.ID), 7, "")
	if got := decodeStatus(t, rec); got != http.StatusInternalServerError {
		t.Fatalf("decrypt failure status=%d, want 500", got)
	}
	if strings.Contains(rec.Body.String(), "buyer@example.com") {
		t.Fatal("decrypt failure response must not contain plaintext contact")
	}
}

func TestAdminReviewPersistsConclusionAndRejectsInvalid(t *testing.T) {
	task := &gptdomain.Task{ID: 42, Status: gptdomain.StatusManualReview}
	store := &fakeAdminReadStore{task: task}
	reviews := &fakeReviewService{}
	handler := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, reviews)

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
	handler2 := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, reviews2)
	rec = doAdminRequest(handler2, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/review", task.ID), 9, `{"reason":"  "}`)
	if got := decodeStatus(t, rec); got != http.StatusBadRequest {
		t.Fatalf("empty reason status=%d, want 400", got)
	}
	if reviews2.called {
		t.Fatal("empty reason must not reach review service")
	}

	// 非法状态（应用层拒绝哨兵）→ 400。
	reviews3 := &fakeReviewService{invalid: true}
	handler3 := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, reviews3)
	rec = doAdminRequest(handler3, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/review", task.ID), 9, body)
	if got := decodeStatus(t, rec); got != http.StatusBadRequest {
		t.Fatalf("invalid review status=%d, want 400", got)
	}

	// 仓储落库失败 → 500。
	reviews4 := &fakeReviewService{storeError: errors.New("db unavailable")}
	handler4 := NewAdminHandler(store, nil, &fakeRevealer{}, &fakeRevealAuditor{}, nil, nil, reviews4)
	rec = doAdminRequest(handler4, http.MethodPost, fmt.Sprintf("/gpt-recharge/orders/%d/review", task.ID), 9, body)
	if got := decodeStatus(t, rec); got != http.StatusInternalServerError {
		t.Fatalf("store error status=%d, want 500", got)
	}
}

func uintPtr(v uint) *uint { return &v }

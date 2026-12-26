package cardsecrethttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	cardsecretapp "github.com/dujiao-next/internal/modules/cardsecret/application"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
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
	h := NewAdminHandler(svc)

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
	h := NewAdminHandler(svc)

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

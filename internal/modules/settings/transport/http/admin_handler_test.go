package settingshttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/dujiao-next/internal/constants"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

type adminSettingsStub struct {
	updateCalls int
	rows        map[string]jsonmap.JSON
}

func (s *adminSettingsStub) GetByKey(key string) (jsonmap.JSON, error) {
	if s.rows == nil {
		return nil, nil
	}
	return s.rows[key], nil
}

func (s *adminSettingsStub) UpdateWithEffects(key string, value map[string]interface{}) (settingsapp.UpdateResult, error) {
	s.updateCalls++
	if s.rows == nil {
		s.rows = map[string]jsonmap.JSON{}
	}
	s.rows[key] = jsonmap.JSON(value)
	return settingsapp.UpdateResult{Value: jsonmap.JSON(value)}, nil
}

func (s *adminSettingsStub) InvalidateCallbackRoutesCache() {}

func TestAdminHandlerRejectsGoogleAuthOnGenericUpdate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := &adminSettingsStub{}
	handler := NewAdminHandler(stub)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/v1/admin/settings",
		strings.NewReader(`{"key":"`+constants.SettingKeyGoogleAuthConfig+`","value":{"enabled":true,"client_id":""}}`),
	)
	context.Request.Header.Set("Content-Type", "application/json")

	handler.Update(context)

	if stub.updateCalls != 0 {
		t.Fatalf("generic update persisted protected Google auth config")
	}
	var body struct {
		StatusCode int    `json:"status_code"`
		Msg        string `json:"msg"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response %q: %v", recorder.Body.String(), err)
	}
	if recorder.Code != http.StatusOK || body.StatusCode != 400 {
		t.Fatalf("http=%d status_code=%d body=%s", recorder.Code, body.StatusCode, recorder.Body.String())
	}
	if !strings.Contains(body.Msg, "/admin/settings/google-auth") {
		t.Fatalf("unexpected rejection message: %q", body.Msg)
	}
}

// 有专用接口的配置一律不能走通用接口，否则会跳过校验与运行时生效。
func TestAdminHandlerRejectsDedicatedKeysOnGenericUpdate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for key, endpoint := range dedicatedSettingEndpoints {
		stub := &adminSettingsStub{}
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPut, "/api/v1/admin/settings", strings.NewReader(`{"key":"`+key+`","value":{}}`))
		ctx.Request.Header.Set("Content-Type", "application/json")
		NewAdminHandler(stub).Update(ctx)
		if stub.updateCalls != 0 || !strings.Contains(recorder.Body.String(), endpoint) {
			t.Fatalf("%s: generic update must be rejected with hint %s, body=%s", key, endpoint, recorder.Body.String())
		}
	}
}

// TestAdminHandlerRejectsBreakerKeyOnGenericUpdate 熔断键只能经受权恢复端点写入：
// 通用 PUT /admin/settings 必须拒绝，既有熔断行完全不变，且不经审计/恢复路径。
func TestAdminHandlerRejectsBreakerKeyOnGenericUpdate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := &adminSettingsStub{rows: map[string]jsonmap.JSON{
		constants.SettingKeyGptRechargeSubmitBreaker: {"open": true, "streak": jsonmap.JSON{"40022": 5}},
	}}
	handler := NewAdminHandler(stub)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/v1/admin/settings",
		strings.NewReader(`{"key":"`+constants.SettingKeyGptRechargeSubmitBreaker+`","value":{"open":false,"streak":{}}}`),
	)
	ctx.Request.Header.Set("Content-Type", "application/json")

	handler.Update(ctx)

	if stub.updateCalls != 0 {
		t.Fatal("generic update must not persist the breaker key")
	}
	stored := stub.rows[constants.SettingKeyGptRechargeSubmitBreaker]
	if stored["open"] != true {
		t.Fatalf("breaker row was mutated: %#v", stored)
	}
	var body struct {
		StatusCode int    `json:"status_code"`
		Msg        string `json:"msg"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", recorder.Body.String(), err)
	}
	if body.StatusCode != http.StatusBadRequest {
		t.Fatalf("status_code=%d body=%s, want 400", body.StatusCode, recorder.Body.String())
	}
	if !strings.Contains(body.Msg, "/admin/gpt-recharge/breaker/recover") {
		t.Fatalf("message missing dedicated endpoint hint: %q", body.Msg)
	}
}

// TestAdminHandlerAllowsNonDedicatedRegisteredKey 护栏不误伤其他非专用键：通用写路径仍可落库。
func TestAdminHandlerAllowsNonDedicatedRegisteredKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := &adminSettingsStub{rows: map[string]jsonmap.JSON{}}
	handler := NewAdminHandler(stub)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/v1/admin/settings",
		strings.NewReader(`{"key":"`+constants.SettingKeyNavConfig+`","value":{"items":[]}}`),
	)
	ctx.Request.Header.Set("Content-Type", "application/json")

	handler.Update(ctx)

	if stub.updateCalls != 1 {
		t.Fatalf("non-dedicated key must be written, updateCalls=%d", stub.updateCalls)
	}
	var body struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", recorder.Body.String(), err)
	}
	if body.StatusCode != 0 {
		t.Fatalf("body=%s, want success", recorder.Body.String())
	}
}

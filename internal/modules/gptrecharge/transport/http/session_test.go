package gpthttp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gptcredential "github.com/dujiao-next/internal/modules/gptrecharge/application/credential"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	"github.com/gin-gonic/gin"
)

type fakeSessionService struct {
	submitResult gptcredential.Result
	submitErr    error
	destroyErr   error
	attachErr    error

	seenActor     gptcontract.Actor
	seenRaw       string
	seenRef       string
	seenOrderID   uint
	attachCalled  bool
	destroyCalled bool
}

func (f *fakeSessionService) Submit(_ context.Context, tenantID, browserDigest, raw string) (gptcredential.Result, error) {
	f.seenActor = gptcontract.Actor{TenantID: tenantID, BrowserDigest: browserDigest}
	f.seenRaw = raw
	return f.submitResult, f.submitErr
}

func (f *fakeSessionService) Destroy(_ context.Context, tenantID, ref, browserDigest string) error {
	f.destroyCalled = true
	f.seenActor = gptcontract.Actor{TenantID: tenantID, BrowserDigest: browserDigest}
	f.seenRef = ref
	return f.destroyErr
}

func (f *fakeSessionService) AttachToOrder(_ context.Context, tenantID string, orderID uint, ref, browserDigest string) error {
	f.attachCalled = true
	f.seenActor = gptcontract.Actor{TenantID: tenantID, BrowserDigest: browserDigest}
	f.seenOrderID = orderID
	f.seenRef = ref
	return f.attachErr
}

func newSessionRouter(svc SessionService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}
	handler := NewSessionHandler(svc, resolver)
	router := gin.New()
	recharge := router.Group("/gpt-recharge")
	recharge.POST("/sessions", handler.Submit)
	recharge.DELETE("/sessions/:session_ref", handler.Destroy)
	recharge.POST("/orders/:order_id/session", handler.Attach)
	return router
}

func addSessionActor(req *http.Request) {
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
}

// 安全断言：提交会话的响应体只能回 session_ref / expires_at / 掩码邮箱 / 掩码账号，
// 绝不回显原始 JSON、token 或完整邮箱。
func TestSessionHTTPResponseNeverEchoesCredential(t *testing.T) {
	svc := &fakeSessionService{submitResult: gptcredential.Result{
		SessionRef:      "ref-9f3a",
		ExpiresAt:       time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC),
		EmailMasked:     "b***@e***.com",
		AccountIDMasked: "acc***",
	}}
	router := newSessionRouter(svc)

	nested := `{"user":{"email":"secret@example.com"},"accessToken":"tok-secret","sessionToken":"sess-secret"}`
	body := `{"session":` + jsonString(nested) + `}`
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	addSessionActor(req)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	for _, leak := range []string{"tok-secret", "sess-secret", "accessToken", "secret@example.com", nested} {
		if strings.Contains(out, leak) {
			t.Fatalf("响应泄露 %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, "ref-9f3a") || !strings.Contains(out, "b***@e***.com") || !strings.Contains(out, "acc***") {
		t.Fatalf("响应缺少掩码回执: %s", out)
	}
}

func TestSessionSubmitRequiresActor(t *testing.T) {
	svc := &fakeSessionService{}
	router := newSessionRouter(svc)
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/sessions", strings.NewReader(`{"session":"{}"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if svc.seenActor.BrowserDigest != "" {
		t.Fatal("无浏览器凭据不得进入用例层")
	}
}

func TestSessionDestroyReturns204(t *testing.T) {
	svc := &fakeSessionService{}
	router := newSessionRouter(svc)
	req := httptest.NewRequest(http.MethodDelete, "/gpt-recharge/sessions/ref-9f3a", nil)
	addSessionActor(req)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !svc.destroyCalled || svc.seenRef != "ref-9f3a" {
		t.Fatalf("销毁未到达用例层: %+v", svc)
	}
}

func TestSessionAttachBindsByOrderNo(t *testing.T) {
	svc := &fakeSessionService{}
	router := newSessionRouter(svc)
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/session",
		strings.NewReader(`{"session_ref":"ref-9f3a"}`))
	req.Header.Set("Content-Type", "application/json")
	addSessionActor(req)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !svc.attachCalled || svc.seenOrderID != 5001 || svc.seenRef != "ref-9f3a" {
		t.Fatalf("补交未到达用例层: %+v", svc)
	}
}

// T17-R2：目标单不可补交与令牌本身过期必须映射到各自业务码与文案，互不共用"会话已过期"。
func TestSessionAttachMapsDistinctRejectionCodes(t *testing.T) {
	type body struct {
		StatusCode int    `json:"status_code"`
		Msg        string `json:"msg"`
	}
	cases := []struct {
		name    string
		err     error
		wantMsg string
		notMsg  string
	}{
		{"not attachable", gptcontract.ErrSessionNotAttachable, "该订单当前暂不支持补交", "会话已过期"},
		{"token expired", gptcontract.ErrSessionAccessTokenExpired, "会话已过期", "该订单当前暂不支持补交"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeSessionService{attachErr: tc.err}
			router := newSessionRouter(svc)
			req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/session",
				strings.NewReader(`{"session_ref":"ref-9f3a"}`))
			req.Header.Set("Content-Type", "application/json")
			addSessionActor(req)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			var out body
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode: %v body=%s", err, rec.Body.String())
			}
			if out.StatusCode != http.StatusBadRequest {
				t.Fatalf("status_code=%d, want 400", out.StatusCode)
			}
			if !strings.Contains(out.Msg, tc.wantMsg) {
				t.Fatalf("msg=%q, want contains %q", out.Msg, tc.wantMsg)
			}
			if strings.Contains(out.Msg, tc.notMsg) {
				t.Fatalf("msg=%q must not contain %q", out.Msg, tc.notMsg)
			}
		})
	}
}

// jsonString 把一段 JSON 文本编码为请求体里的字符串字面量（转义后内嵌）。
func jsonString(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

type fakeAccountSnapshotter struct {
	snap   gptcontract.AccountSnapshot
	called bool
}

func (f *fakeAccountSnapshotter) SnapshotBySession(_ context.Context, _, _, _ string) gptcontract.AccountSnapshot {
	f.called = true
	return f.snap
}

// 装配了核验端口时，提交回执同时回 account_id（掩码账号串）与 account 快照对象。
func TestSessionSubmitReturnsAccountSnapshot(t *testing.T) {
	svc := &fakeSessionService{submitResult: gptcredential.Result{
		SessionRef:      "ref-9f3a",
		ExpiresAt:       time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC),
		EmailMasked:     "b***@e***.com",
		AccountIDMasked: "acc***",
	}}
	snap := gptcontract.AccountSnapshot{
		Email:              "a@b.com",
		Name:               "Zhang San",
		PlanType:           "plus",
		PlanLabel:          "Plus",
		SubscriptionStatus: gptcontract.SubscriptionActive,
		CheckStatus:        gptcontract.AccountCheckOK,
		CheckedAt:          time.Date(2026, 12, 27, 13, 10, 0, 0, time.UTC),
	}
	snapshotter := &fakeAccountSnapshotter{snap: snap}
	handler := NewSessionHandler(svc, &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}})
	handler.SetAccountSnapshotter(snapshotter)
	router := gin.New()
	recharge := router.Group("/gpt-recharge")
	recharge.POST("/sessions", handler.Submit)

	nested := `{"user":{"email":"secret@example.com"},"accessToken":"tok-secret"}`
	body := `{"session":` + jsonString(nested) + `}`
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	addSessionActor(req)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}

	var out struct {
		Data struct {
			SessionRef string                      `json:"session_ref"`
			Email      string                      `json:"email"`
			AccountID  string                      `json:"account_id"`
			Account    gptcontract.AccountSnapshot `json:"account"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, rec.Body.String())
	}
	if out.Data.AccountID != "acc***" {
		t.Fatalf("account_id = %q", out.Data.AccountID)
	}
	if out.Data.Account.PlanType != "plus" || out.Data.Account.SubscriptionStatus != "active" {
		t.Fatalf("account 快照不完整: %+v", out.Data.Account)
	}
	if !snapshotter.called {
		t.Fatal("快照端口未被调用")
	}
	// 快照对象不得回显原始 token 或完整邮箱之外的凭据。
	if strings.Contains(rec.Body.String(), "tok-secret") {
		t.Fatalf("响应泄露 token: %s", rec.Body.String())
	}
}

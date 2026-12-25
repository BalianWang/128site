package gpthttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/modules/gptrecharge/application"
	"github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	"github.com/gin-gonic/gin"
)

func TestTrustedOriginAndCookieActor(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("missing_origin_passes_non_browser_client", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/recharge/recover", nil)
		if !TrustedOrigin(c, nil) {
			t.Fatal("missing Origin must be allowed for non-browser clients")
		}
	})

	t.Run("same_host_origin_passes", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/recharge/recover", nil)
		c.Request.Host = "shop.example.com"
		c.Request.Header.Set("Origin", "https://shop.example.com")
		if !TrustedOrigin(c, nil) {
			t.Fatal("same-host Origin must pass")
		}
	})

	t.Run("cross_site_origin_rejected", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/recharge/recover", nil)
		c.Request.Host = "shop.example.com"
		c.Request.Header.Set("Origin", "https://evil.example")
		if TrustedOrigin(c, nil) {
			t.Fatal("cross-site Origin must be rejected")
		}
	})

	t.Run("trusted_origin_list_passes", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/recharge/recover", nil)
		c.Request.Host = "shop.example.com"
		c.Request.Header.Set("Origin", "https://cdn.example.com")
		if !TrustedOrigin(c, []string{"cdn.example.com"}) {
			t.Fatal("explicit trusted Origin must pass")
		}
	})

	t.Run("cross_site_fetch_without_origin_rejected", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/recharge/recover", nil)
		c.Request.Host = "shop.example.com"
		c.Request.Header.Set("Sec-Fetch-Site", "cross-site")
		if TrustedOrigin(c, nil) {
			t.Fatal("cross-site Sec-Fetch-Site must be rejected without Origin")
		}
	})

	t.Run("referer_non_trusted_rejected", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/recharge/recover", nil)
		c.Request.Host = "shop.example.com"
		c.Request.Header.Set("Referer", "https://evil.example/login")
		if TrustedOrigin(c, nil) {
			t.Fatal("non-trusted Referer must be rejected")
		}
	})

	t.Run("referer_trusted_passes", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/recharge/recover", nil)
		c.Request.Host = "shop.example.com"
		c.Request.Header.Set("Referer", "https://shop.example.com/orders")
		if !TrustedOrigin(c, nil) {
			t.Fatal("trusted Referer must pass")
		}
	})

	t.Run("cookie_actor_parsed_and_malformed_rejected", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/recharge/1", nil)
		c.Request.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "digest-abc|2"})

		actor := ActorFromCookie(c, "main.example.test")
		want := contract.Actor{TenantID: "main.example.test", BrowserDigest: "digest-abc", AccessVersion: 2}
		if actor != want {
			t.Fatalf("actor = %+v, want %+v", actor, want)
		}

		bad, _ := gin.CreateTestContext(httptest.NewRecorder())
		bad.Request = httptest.NewRequest("GET", "/recharge/1", nil)
		bad.Request.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "not-a-cookie"})
		if (ActorFromCookie(bad, "main.example.test") != contract.Actor{}) {
			t.Fatal("malformed cookie must yield zero actor")
		}
	})
}

type fakeAccessService struct {
	boundResult  contract.RecoveryResult
	boundErr     error
	readSummary  contract.SafeSummary
	readErr      error
	readSeen     contract.Actor
	readOrderID  uint
	issueCode    string
	issueErr     error
	issueOrderID uint
	issueSeen    contract.Actor
}

func (f *fakeAccessService) IssueRecoveryCode(orderID uint, actor contract.Actor) (string, error) {
	f.issueOrderID = orderID
	f.issueSeen = actor
	return f.issueCode, f.issueErr
}

func (f *fakeAccessService) RecoverBound(contact, code string, target contract.Actor) (contract.RecoveryResult, error) {
	f.readSeen = target
	return f.boundResult, f.boundErr
}

func (f *fakeAccessService) ReadOrder(orderID uint, actor contract.Actor) (contract.SafeSummary, error) {
	f.readSeen = actor
	f.readOrderID = orderID
	return f.readSummary, f.readErr
}

func TestRecoverHandlerRefreshesCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const parentOrderNo = "DJ-RECOVER-1002"
	svc := &fakeAccessService{boundResult: contract.RecoveryResult{OrderID: 1002, AccessVersion: 1}}
	h := NewHandler(svc, &fakeOrderResolver{order: &orderdomain.Order{ID: 1002, OrderNo: parentOrderNo}}, nil)

	r := gin.New()
	r.POST("/recharge/recover", func(c *gin.Context) { h.Recover(c, "main.example.test") })
	r.GET("/recharge/:order_id", func(c *gin.Context) { h.GetRechargeOrder(c, "main.example.test") })

	// 目标设备持旧版本 Cookie（digest-B|0），找回成功后响应应刷新为 digest-B|1。
	recoverReq := httptest.NewRequest("POST", "/recharge/recover", strings.NewReader(`{"contact":"buyer@example.com","code":"abc"}`))
	recoverReq.Header.Set("Content-Type", "application/json")
	recoverReq.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "digest-B|0"})
	recoverRec := httptest.NewRecorder()
	r.ServeHTTP(recoverRec, recoverReq)

	if recoverRec.Code != http.StatusOK {
		t.Fatalf("recover http status=%d body=%s", recoverRec.Code, recoverRec.Body.String())
	}
	var refreshed *http.Cookie
	for _, ck := range recoverRec.Result().Cookies() {
		if ck.Name == AccessCookieName {
			refreshed = ck
		}
	}
	if refreshed == nil {
		t.Fatal("recover must refresh access cookie")
	}
	if refreshed.Value != "digest-B|1" {
		t.Fatalf("refreshed cookie=%s, want digest-B|1", refreshed.Value)
	}

	// 响应只回公开订单号：内部父单 ID 不是前端可用的查单标识（缺陷 24）。
	var recoverBody struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(recoverRec.Body.Bytes(), &recoverBody); err != nil {
		t.Fatalf("decode recover body: %v", err)
	}
	if got := recoverBody.Data["order_no"]; got != parentOrderNo {
		t.Fatalf("recover data.order_no=%v, want %s", got, parentOrderNo)
	}
	if _, leaked := recoverBody.Data["order_id"]; leaked {
		t.Fatalf("recover response must not expose internal order_id, body=%s", recoverRec.Body.String())
	}

	// 旧版本 Cookie 读详情被拒（业务码 403）；新 Cookie 读详情成功。
	svc.readErr = application.ErrAccessDenied
	oldReq := httptest.NewRequest("GET", "/recharge/"+parentOrderNo, nil)
	oldReq.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "digest-B|0"})
	oldRec := httptest.NewRecorder()
	r.ServeHTTP(oldRec, oldReq)
	if oldRec.Code != http.StatusOK {
		t.Fatalf("old cookie read http status=%d", oldRec.Code)
	}
	var oldBody struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(oldRec.Body.Bytes(), &oldBody); err != nil {
		t.Fatalf("decode old read body: %v", err)
	}
	if oldBody.StatusCode != 403 {
		t.Fatalf("old cookie read status_code=%d, want 403", oldBody.StatusCode)
	}

	svc.readErr = nil
	svc.readSummary = contract.SafeSummary{OrderNo: "RG-1002"}
	newReq := httptest.NewRequest("GET", "/recharge/"+parentOrderNo, nil)
	newReq.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "digest-B|1"})
	newRec := httptest.NewRecorder()
	r.ServeHTTP(newRec, newReq)
	if newRec.Code != http.StatusOK {
		t.Fatalf("new cookie read http status=%d body=%s", newRec.Code, newRec.Body.String())
	}
	if svc.readSeen.AccessVersion != 1 {
		t.Fatalf("read actor version=%d, want 1", svc.readSeen.AccessVersion)
	}
}

// 父单解析不到时按服务端错误返回：绝不把内部父单 ID 当订单号交给前端，
// 否则一次性找回码已被消费、页面却拿着一个打不开的标识（缺陷 24）。
func TestRecoverHandlerNeverLeaksInternalOrderID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &fakeAccessService{boundResult: contract.RecoveryResult{OrderID: 4321, AccessVersion: 1}}
	h := NewHandler(svc, &fakeOrderResolver{}, nil)

	r := gin.New()
	r.POST("/recharge/recover", func(c *gin.Context) { h.Recover(c, "main.example.test") })

	req := httptest.NewRequest("POST", "/recharge/recover", strings.NewReader(`{"contact":"buyer@example.com","code":"abc"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "digest-B|0"})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	var body struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.StatusCode != 500 {
		t.Fatalf("status_code=%d body=%s, want 500", body.StatusCode, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "4321") {
		t.Fatalf("recover error body must not expose internal order id, body=%s", rec.Body.String())
	}
}

func TestGetRechargeOrderResolvesRealOrderNo(t *testing.T) {
	const orderNo = "DJ20261225120000000001"
	gin.SetMode(gin.TestMode)
	svc := &fakeAccessService{readSummary: contract.SafeSummary{
		OrderNo:       orderNo,
		Stage:         "queued",
		PaymentStatus: "paid",
	}}
	h := NewHandler(svc, &fakeOrderResolver{order: &orderdomain.Order{ID: 1002, OrderNo: orderNo}}, nil)
	r := gin.New()
	r.GET("/orders/:order_id", func(c *gin.Context) { h.GetRechargeOrder(c, "main.example.test") })

	req := httptest.NewRequest(http.MethodGet, "/orders/"+orderNo, nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "digest-A|0"})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.readOrderID != 1002 {
		t.Fatalf("service got orderID=%d, want 1002 (resolved from orderNo)", svc.readOrderID)
	}
	if svc.readSeen.BrowserDigest != "digest-A" || svc.readSeen.AccessVersion != 0 {
		t.Fatalf("actor=%+v", svc.readSeen)
	}
	// 缺陷 25：线协议必须显式给出买家阶段与支付态，且不再出现父单原始 status 字段。
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body failed: %v (%s)", err, rec.Body.String())
	}
	if body.Data["stage"] != "queued" || body.Data["payment_status"] != "paid" {
		t.Fatalf("stage/payment_status missing or wrong: %s", rec.Body.String())
	}
	if _, ok := body.Data["status"]; ok {
		t.Fatalf("legacy status key must be gone: %s", rec.Body.String())
	}
}

func TestGetRechargeOrderUnknownOrderNoIs404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &fakeAccessService{}
	h := NewHandler(svc, &fakeOrderResolver{order: nil}, nil)
	r := gin.New()
	r.GET("/orders/:order_id", func(c *gin.Context) { h.GetRechargeOrder(c, "main.example.test") })

	req := httptest.NewRequest(http.MethodGet, "/orders/DJ2026122599999999999999", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if got := decodeStatus(t, rec); got != http.StatusNotFound {
		t.Fatalf("business status=%d body=%s", got, rec.Body.String())
	}
	if svc.readOrderID != 0 {
		t.Fatalf("unknown order must not reach service, readOrderID=%d", svc.readOrderID)
	}
}

func TestIssueRecoveryAcceptsEmptyBodyByPathOrderNo(t *testing.T) {
	const orderNo = "DJ20261225120000000001"
	gin.SetMode(gin.TestMode)
	svc := &fakeAccessService{issueCode: "CODE-1"}
	h := NewHandler(svc, &fakeOrderResolver{order: &orderdomain.Order{ID: 1002, OrderNo: orderNo}}, nil)
	r := gin.New()
	r.POST("/orders/:order_id/recovery-code", func(c *gin.Context) { h.IssueRecovery(c, "main.example.test") })

	req := httptest.NewRequest(http.MethodPost, "/orders/"+orderNo+"/recovery-code", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "digest-A|0"})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.issueOrderID != 1002 {
		t.Fatalf("issue orderID=%d, want 1002", svc.issueOrderID)
	}
	var body struct {
		Data struct {
			RecoveryCode string `json:"recovery_code"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Data.RecoveryCode != "CODE-1" {
		t.Fatalf("recovery_code=%s body=%s", body.Data.RecoveryCode, rec.Body.String())
	}
}

func TestIssueRecoveryAccessDeniedIs403(t *testing.T) {
	const orderNo = "DJ20261225120000000001"
	gin.SetMode(gin.TestMode)
	svc := &fakeAccessService{issueErr: application.ErrAccessDenied}
	h := NewHandler(svc, &fakeOrderResolver{order: &orderdomain.Order{ID: 1002, OrderNo: orderNo}}, nil)
	r := gin.New()
	r.POST("/orders/:order_id/recovery-code", func(c *gin.Context) { h.IssueRecovery(c, "main.example.test") })

	req := httptest.NewRequest(http.MethodPost, "/orders/"+orderNo+"/recovery-code", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "digest-A|0"})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if got := decodeStatus(t, rec); got != http.StatusForbidden {
		t.Fatalf("business status=%d body=%s", got, rec.Body.String())
	}
	if svc.issueOrderID != 1002 {
		t.Fatalf("denied orderID=%d, want 1002", svc.issueOrderID)
	}
}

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
		const tenant = "main.example.test"
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/recharge/1", nil)
		c.Request.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})

		// 缺陷 35：Cookie 只放原值，摘要在服务端派生；Cookie 不再携带访问版本。
		actor := ActorFromCookie(c, tenant)
		want := contract.Actor{TenantID: tenant, BrowserDigest: contract.DeriveBrowserDigest(tenant, testBrowserRawA)}
		if actor != want {
			t.Fatalf("actor = %+v, want %+v", actor, want)
		}
		if actor.BrowserDigest == testBrowserRawA {
			t.Fatal("digest must be derived server-side, not echoed from cookie")
		}

		for _, value := range []string{
			"not-a-cookie",
			"digest-abc|2",                  // 旧格式：摘要|版本，fail-closed
			testBrowserRawA,                 // 无前缀原值：无法与原值/摘要区分
			"b1.",                           // 空原值
			"b1." + strings.Repeat("a", 63), // 长度不足
			"b1." + strings.Repeat("A", 64), // 大写十六进制
			"b1." + strings.Repeat("z", 64), // 非十六进制
		} {
			bad, _ := gin.CreateTestContext(httptest.NewRecorder())
			bad.Request = httptest.NewRequest("GET", "/recharge/1", nil)
			bad.Request.AddCookie(&http.Cookie{Name: AccessCookieName, Value: value})
			if (ActorFromCookie(bad, tenant) != contract.Actor{}) {
				t.Fatalf("malformed cookie %q must yield zero actor", value)
			}
		}

		// 写入即原值、读出即同一摘要：Cookie 里绝不能是落库摘要，否则解析时会被
		// 当成原值二次派生，合法浏览器静默失权（缺陷 35 的原始症状）。
		rec := httptest.NewRecorder()
		rc, _ := gin.CreateTestContext(rec)
		rc.Request = httptest.NewRequest("GET", "/recharge/1", nil)
		SetAccessCookie(rc, testBrowserRawA, true)
		var written *http.Cookie
		for _, ck := range rec.Result().Cookies() {
			if ck.Name == AccessCookieName {
				written = ck
			}
		}
		if written == nil {
			t.Fatal("SetAccessCookie must write the access cookie")
		}
		if want := contract.BrowserCookiePrefix + testBrowserRawA; written.Value != want {
			t.Fatalf("cookie value=%q, want raw %q", written.Value, want)
		}
		if strings.Contains(written.Value, testDigest(tenant, testBrowserRawA)) {
			t.Fatalf("cookie must never carry the stored digest, got %q", written.Value)
		}
		if !written.HttpOnly || !written.Secure || written.SameSite != http.SameSiteLaxMode || written.Path != "/" {
			t.Fatalf("cookie flags=%+v, want HttpOnly+Secure+Lax+path /", written)
		}
		echoed, _ := gin.CreateTestContext(httptest.NewRecorder())
		echoed.Request = httptest.NewRequest("GET", "/recharge/1", nil)
		echoed.Request.AddCookie(&http.Cookie{Name: AccessCookieName, Value: written.Value})
		if got := ActorFromCookie(echoed, tenant); got.BrowserDigest != testDigest(tenant, testBrowserRawA) {
			t.Fatalf("roundtrip digest=%q, want %q", got.BrowserDigest, testDigest(tenant, testBrowserRawA))
		}

		// 换站点必须换摘要：同一原值在不同站点得到不同落库摘要。
		other := ActorFromCookie(c, "other.example.test")
		if other.BrowserDigest == actor.BrowserDigest {
			t.Fatal("digest must be tenant-bound")
		}
	})
}

// 浏览器凭据测试夹具：Cookie 只放 64 位十六进制原值（前缀 b1.），
// 落库摘要一律由站点 + 原值在服务端派生（缺陷 35）。
const (
	testBrowserRawA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testBrowserRawB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func testCookieValue(raw string) string { return "b1." + raw }

func testDigest(tenant, raw string) string { return contract.DeriveBrowserDigest(tenant, raw) }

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

// 找回成功后身份不变：目标设备本来就持有自己的 Cookie（找回前置条件），
// 传输层不再改写 Cookie，也不再把访问版本写进 Cookie（缺陷 35）。
func TestRecoverHandlerKeepsIdentityCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const parentOrderNo = "DJ-RECOVER-1002"
	svc := &fakeAccessService{boundResult: contract.RecoveryResult{OrderID: 1002, AccessVersion: 1}}
	h := NewHandler(svc, &fakeOrderResolver{order: &orderdomain.Order{ID: 1002, OrderNo: parentOrderNo}}, nil)

	r := gin.New()
	r.POST("/recharge/recover", func(c *gin.Context) { h.Recover(c, "main.example.test") })
	r.GET("/recharge/:order_id", func(c *gin.Context) { h.GetRechargeOrder(c, "main.example.test") })

	// 目标设备已持有自己的 Cookie：找回成功后不应再写访问 Cookie。
	recoverReq := httptest.NewRequest("POST", "/recharge/recover", strings.NewReader(`{"contact":"buyer@example.com","code":"abc"}`))
	recoverReq.Header.Set("Content-Type", "application/json")
	recoverReq.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawB)})
	recoverRec := httptest.NewRecorder()
	r.ServeHTTP(recoverRec, recoverReq)

	if recoverRec.Code != http.StatusOK {
		t.Fatalf("recover http status=%d body=%s", recoverRec.Code, recoverRec.Body.String())
	}
	for _, ck := range recoverRec.Result().Cookies() {
		if ck.Name == AccessCookieName {
			t.Fatalf("recover must not rewrite access cookie, got %s", ck.Value)
		}
	}
	if svc.readSeen.BrowserDigest != testDigest("main.example.test", testBrowserRawB) {
		t.Fatalf("service must receive server-derived digest, got %q", svc.readSeen.BrowserDigest)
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

	// 持自己 Cookie 的设备可读详情；没有凭据的请求一律 403，且不触达服务。
	svc.readSummary = contract.SafeSummary{OrderNo: "RG-1002"}
	okReq := httptest.NewRequest("GET", "/recharge/"+parentOrderNo, nil)
	okReq.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawB)})
	okRec := httptest.NewRecorder()
	r.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("owner cookie read http status=%d body=%s", okRec.Code, okRec.Body.String())
	}
	if svc.readSeen.BrowserDigest != testDigest("main.example.test", testBrowserRawB) {
		t.Fatalf("read actor digest=%q, want derived digest", svc.readSeen.BrowserDigest)
	}

	svc.readOrderID = 0
	noCookieReq := httptest.NewRequest("GET", "/recharge/"+parentOrderNo, nil)
	noCookieRec := httptest.NewRecorder()
	r.ServeHTTP(noCookieRec, noCookieReq)
	if got := decodeStatus(t, noCookieRec); got != http.StatusForbidden {
		t.Fatalf("missing cookie status_code=%d body=%s, want 403", got, noCookieRec.Body.String())
	}
	if svc.readOrderID != 0 {
		t.Fatalf("missing cookie must not reach service, readOrderID=%d", svc.readOrderID)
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
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawB)})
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
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if svc.readOrderID != 1002 {
		t.Fatalf("service got orderID=%d, want 1002 (resolved from orderNo)", svc.readOrderID)
	}
	if svc.readSeen.BrowserDigest != testDigest("main.example.test", testBrowserRawA) {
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
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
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
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if got := decodeStatus(t, rec); got != http.StatusForbidden {
		t.Fatalf("business status=%d body=%s", got, rec.Body.String())
	}
	if svc.issueOrderID != 1002 {
		t.Fatalf("denied orderID=%d, want 1002", svc.issueOrderID)
	}
}

package gpthttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/modules/gptrecharge/application"
	"github.com/dujiao-next/internal/modules/gptrecharge/contract"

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
	boundResult contract.RecoveryResult
	boundErr    error
	readSummary contract.SafeSummary
	readErr     error
	readSeen    contract.Actor
}

func (f *fakeAccessService) IssueRecoveryCode(orderID uint, actor contract.Actor) (string, error) {
	return "", nil
}

func (f *fakeAccessService) RecoverBound(contact, code string, target contract.Actor) (contract.RecoveryResult, error) {
	f.readSeen = target
	return f.boundResult, f.boundErr
}

func (f *fakeAccessService) ReadOrder(orderID uint, actor contract.Actor) (contract.SafeSummary, error) {
	f.readSeen = actor
	return f.readSummary, f.readErr
}

func TestRecoverHandlerRefreshesCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &fakeAccessService{boundResult: contract.RecoveryResult{OrderID: 1002, AccessVersion: 1}}
	h := NewHandler(svc, nil)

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

	// 旧版本 Cookie 读详情被拒（业务码 403）；新 Cookie 读详情成功。
	svc.readErr = application.ErrAccessDenied
	oldReq := httptest.NewRequest("GET", "/recharge/1002", nil)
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
	newReq := httptest.NewRequest("GET", "/recharge/1002", nil)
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

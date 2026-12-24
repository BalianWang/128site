package gpthttp

import (
	"net/http"
	"net/http/httptest"
	"testing"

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

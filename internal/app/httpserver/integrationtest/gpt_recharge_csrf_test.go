package integrationtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dujiao-next/internal/app/httpserver"
	gpthttp "github.com/dujiao-next/internal/modules/gptrecharge/transport/http"
	"github.com/dujiao-next/internal/platform/http/response"
	"github.com/dujiao-next/internal/shared/csrf"

	"github.com/stretchr/testify/require"
)

type browserSession struct {
	cookie    *http.Cookie
	csrfToken string
	reused    bool
}

// postBrowser 直接发起 /browser 请求，返回原始响应以便断言 Set-Cookie 行为。
func postBrowser(t *testing.T, engine http.Handler, existing *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/browser", nil)
	if existing != nil {
		req.AddCookie(existing)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

// establishBrowser 走真实路由建立/复用浏览器会话。
func establishBrowser(t *testing.T, engine http.Handler, existing *http.Cookie) browserSession {
	t.Helper()
	rec := postBrowser(t, engine, existing)
	require.Equal(t, http.StatusOK, rec.Code, "browser body=%s", rec.Body.String())

	var body struct {
		Data struct {
			CSRFToken string `json:"csrf_token"`
			Reused    bool   `json:"reused"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotEmpty(t, body.Data.CSRFToken, "浏览器会话必须回传 CSRF 令牌")

	cookie := existing
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == gpthttp.AccessCookieName {
			cookie = ck
		}
	}
	require.NotNil(t, cookie, "首次建立会话必须下发访问凭据 Cookie")
	return browserSession{cookie: cookie, csrfToken: body.Data.CSRFToken, reused: body.Data.Reused}
}

func postWithSession(engine http.Handler, path string, session browserSession, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.AddCookie(&http.Cookie{Name: gpthttp.AccessCookieName, Value: session.cookie.Value})
	if token != "" {
		req.Header.Set(csrf.TokenHeader, token)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

// TestRechargeCsrfTokenBoundToReusedBrowserSession 是缺陷 10 的后端验收：
// 重复进入页面必须复用同一浏览器身份并补发绑定令牌，令牌与身份严格绑定，
// 跨身份复用令牌必须被拒绝。
func TestRechargeCsrfTokenBoundToReusedBrowserSession(t *testing.T) {
	c := setupRechargeContainerCompliance(t, true)
	engine := httpserver.SetupRouter(c.Config, c)

	first := establishBrowser(t, engine, nil)
	require.False(t, first.reused, "无凭据时必须新建会话")

	againRec := postBrowser(t, engine, first.cookie)
	require.Equal(t, http.StatusOK, againRec.Code)
	var againBody struct {
		Data struct {
			CSRFToken string `json:"csrf_token"`
			Reused    bool   `json:"reused"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(againRec.Body.Bytes(), &againBody))
	again := browserSession{cookie: first.cookie, csrfToken: againBody.Data.CSRFToken, reused: againBody.Data.Reused}
	require.True(t, again.reused, "已有合法凭据时必须复用，不得轮换浏览器身份")
	require.Empty(t, againRec.Result().Cookies(), "复用分支不得重发访问凭据 Cookie")
	require.Equal(t, first.csrfToken, again.csrfToken, "复用身份后令牌必须稳定（否则旧标签页全部 403）")

	// 复用后写请求仍然可用（刷新/多标签场景）。
	okRec := postWithSession(engine, "/api/v1/gpt-recharge/recover", again, again.csrfToken)
	require.NotEqual(t, http.StatusForbidden, okRec.Code, "复用会话后受保护写请求不得被 CSRF 拒绝: %s", okRec.Body.String())

	// 伪造令牌必须拒绝。
	badRec := postWithSession(engine, "/api/v1/gpt-recharge/recover", again, "forged-token")
	require.Equal(t, http.StatusForbidden, badRec.Code)

	// 缺令牌必须拒绝。
	missingRec := postWithSession(engine, "/api/v1/gpt-recharge/recover", again, "")
	require.Equal(t, http.StatusForbidden, missingRec.Code)

	// 另一浏览器身份的令牌不得用于本身份。
	other := establishBrowser(t, engine, nil)
	require.False(t, other.reused)
	require.NotEqual(t, first.csrfToken, other.csrfToken, "不同浏览器身份的令牌必须不同")
	crossRec := postWithSession(engine, "/api/v1/gpt-recharge/recover", other, first.csrfToken)
	require.Equal(t, http.StatusForbidden, crossRec.Code)

	// 响应码为权限拒绝（403 FORBIDDEN），前端据此重建会话并重试一次。
	var body struct {
		StatusCode int `json:"status_code"`
	}
	require.NoError(t, json.Unmarshal(crossRec.Body.Bytes(), &body))
	require.Equal(t, response.CodeForbidden, body.StatusCode)
}

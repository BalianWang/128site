package gpthttp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/dujiao-next/internal/modules/gptrecharge/application"
	"github.com/dujiao-next/internal/modules/gptrecharge/contract"

	"github.com/gin-gonic/gin"
)

// TestMapAuthorizeErrorClassification 锁定授权 / 换号错误到业务码的映射：
// 客户端可纠正类必须是 4xx（否则买家看到"服务器错误"、告警被误触发），
// 上游暂不可用与未知故障才归 5xx，且不得把内部错误细节透给前端。
func TestMapAuthorizeErrorClassification(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &StorefrontHandler{}

	cases := []struct {
		name     string
		err      error
		wantCode int
	}{
		{"access_denied", application.ErrAccessDenied, 403},
		{"account_change_denied", application.ErrChangeAccountDenied, 403},
		{"challenge_invalid", application.ErrChallengeInvalid, 400},
		{"grant_invalid", contract.ErrGrantInvalid, 400},
		{"grant_expired", contract.ErrGrantExpired, 400},
		{"grant_target_mismatch", contract.ErrGrantTargetMismatch, 403},
		{"grant_uncomparable", contract.ErrGrantUncomparable, 403},
		{"authorization_unavailable", application.ErrAuthorizationUnavailable, 500},
		{"merchant_grant_not_configured", contract.ErrMerchantGrantNotConfigured, 500},
		{"unknown", errors.New("unexpected boom"), 500},
		{"wrapped_access_denied", fmt.Errorf("wrap: %w", application.ErrAccessDenied), 403},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/gpt-recharge/orders/DJ1/challenge", nil)

			h.mapAuthorizeError(c, tc.err)

			var body struct {
				StatusCode int    `json:"status_code"`
				Message    string `json:"message"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v body=%s", err, rec.Body.String())
			}
			if body.StatusCode != tc.wantCode {
				t.Fatalf("status code = %d, want %d (body=%s)", body.StatusCode, tc.wantCode, rec.Body.String())
			}
			// 内部错误细节（含 err 文本）不得出现在响应里。
			if tc.err != nil && body.Message != "" && body.Message == tc.err.Error() {
				t.Fatalf("response message leaks internal error text: %s", body.Message)
			}
		})
	}
}

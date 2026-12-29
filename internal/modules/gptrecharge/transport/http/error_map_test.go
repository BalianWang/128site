package gpthttp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/dujiao-next/internal/modules/gptrecharge/application"
	orderapplication "github.com/dujiao-next/internal/modules/order/application"

	"github.com/gin-gonic/gin"
)

// TestMapOrderErrorClassification 锁定下单错误分级：买家可纠正类回 4xx 且不带 err；
// 数据库 / 事务 / 装配类故障必须回 5xx（否则服务端故障被伪装成"参数无效"，且不留日志）。
func TestMapOrderErrorClassification(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &StorefrontHandler{}

	cases := []struct {
		name     string
		err      error
		wantCode int
	}{
		{"access_denied", application.ErrAccessDenied, 403},
		{"checkout_invalid", application.ErrCheckoutInvalid, 400},
		{"sku_unsupported", application.ErrCheckoutSKUUnsupported, 400},
		{"order_slot_conflict", orderapplication.ErrRechargeSlotConflict, 400},
		{"order_checkout_invalid", orderapplication.ErrRechargeCheckoutInvalid, 400},
		{"order_plan_mismatch", orderapplication.ErrRechargePlanMismatch, 400},
		{"card_secret_insufficient", orderapplication.ErrCardSecretInsufficient, 400},
		{"product_sku_invalid", orderapplication.ErrProductSKUInvalid, 400},
		{"product_not_available", orderapplication.ErrProductNotAvailable, 400},
		{"db_failure", orderapplication.ErrOrderCreateFailed, 500},
		{"tx_adapter_missing", orderapplication.ErrRechargeTxAdapterMissing, 500},
		{"unknown", errors.New("unexpected boom"), 500},
		{"wrapped_slot_conflict", fmt.Errorf("wrap: %w", orderapplication.ErrRechargeSlotConflict), 400},
		{"order_already_paid", orderapplication.ErrRechargeOrderAlreadyPaid, 409},
		{"recheck_unavailable", orderapplication.ErrRechargeRecheckUnavailable, 409},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/gpt-recharge/orders", nil)

			h.mapOrderError(c, tc.err)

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
			if tc.err != nil && body.Message == tc.err.Error() {
				t.Fatalf("internal error text leaked to client: %s", body.Message)
			}
		})
	}
}

// TestMapSaleGateErrorSeparatesCapabilityFromReadiness 锁定缺陷 02 的入口语义：
// 上游未提供受托授权契约时，开售拒绝必须与"Worker 未就绪 / 总开关关闭"分开返回，
// 买家看到的是能力缺失提示，而不是"稍后重试"。
func TestMapSaleGateErrorSeparatesCapabilityFromReadiness(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &StorefrontHandler{}

	cases := []struct {
		name     string
		err      error
		status   int
		wantCode int
		wantMsg  string
	}{
		{"authorization_unavailable", application.ErrSaleAuthorizationUnavailable, 500, 500, "上游授权服务暂不可用，请稍后重试"},
		{"sale_disabled", application.ErrSaleDisabled, 409, 409, "订阅充值服务尚未开售"},
		{"not_ready", application.ErrSaleNotReady, 500, 500, "订阅充值服务尚未开售"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/gpt-recharge/orders", nil)

			h.mapSaleGateError(c, tc.status, tc.err)

			var body struct {
				StatusCode int    `json:"status_code"`
				Msg        string `json:"msg"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v body=%s", err, rec.Body.String())
			}
			if body.StatusCode != tc.wantCode {
				t.Fatalf("status code = %d, want %d", body.StatusCode, tc.wantCode)
			}
			if body.Msg != tc.wantMsg {
				t.Fatalf("msg = %q, want %q", body.Msg, tc.wantMsg)
			}
		})
	}
}

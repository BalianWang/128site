package paymenthttp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	reseller "github.com/dujiao-next/internal/modules/reseller/contract"
	"github.com/dujiao-next/internal/platform/http/response"

	"github.com/gin-gonic/gin"
)

func TestRespondPaymentCreateError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name string
		err  error
		code int
		msg  string
	}{
		{
			name: "gateway response invalid",
			err:  ErrPaymentGatewayResponseInvalid,
			code: response.CodeBadRequest,
			msg:  "支付网关响应异常",
		},
		{
			name: "recharge channel not allowed",
			err:  ErrPaymentChannelNotAllowedForRecharge,
			code: response.CodeBadRequest,
			msg:  "钱包充值不支持此支付渠道",
		},
		{
			name: "unknown error",
			err:  errors.New("boom"),
			code: response.CodeInternal,
			msg:  "创建支付失败",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder := newResponseTestContext()

			respondPaymentCreateError(c, tt.err)

			assertErrorResponse(t, recorder, tt.code, tt.msg)
		})
	}
}

func TestRespondPaymentCaptureError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name string
		err  error
		code int
		msg  string
	}{
		{
			name: "amount mismatch",
			err:  ErrPaymentAmountMismatch,
			code: response.CodeBadRequest,
			msg:  "支付金额不匹配",
		},
		{
			name: "unknown error",
			err:  errors.New("boom"),
			code: response.CodeInternal,
			msg:  "支付回调处理失败",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder := newResponseTestContext()

			respondPaymentCaptureError(c, tt.err)

			assertErrorResponse(t, recorder, tt.code, tt.msg)
		})
	}
}

func newResponseTestContext() (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	return c, recorder
}

func assertErrorResponse(t *testing.T, recorder *httptest.ResponseRecorder, wantCode int, wantMsg string) {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("HTTP status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var body response.Response
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body.StatusCode != wantCode {
		t.Fatalf("status_code = %d, want %d; body=%s", body.StatusCode, wantCode, recorder.Body.String())
	}
	if body.Msg != wantMsg {
		t.Fatalf("msg = %q, want %q; body=%s", body.Msg, wantMsg, recorder.Body.String())
	}
}

type forceNewPaymentWriter struct {
	inputs []CreatePaymentInput
	result *CreatePaymentResult
	err    error
}

func (w *forceNewPaymentWriter) CreatePayment(input CreatePaymentInput) (*CreatePaymentResult, error) {
	w.inputs = append(w.inputs, input)
	return w.result, w.err
}

func (w *forceNewPaymentWriter) GetPayment(uint) (*paymentdomain.Payment, error) {
	return nil, nil
}

func (w *forceNewPaymentWriter) CapturePayment(CapturePaymentInput) (*paymentdomain.Payment, error) {
	return nil, nil
}

type forceNewOrderLookup struct {
	order *orderdomain.Order
	err   error
}

func (l *forceNewOrderLookup) GetOrderByGuestOrderNoForTenant(reseller.TenantContext, string, string, string) (*orderdomain.Order, error) {
	return l.order, l.err
}

func (l *forceNewOrderLookup) GetOrderByGuestForTenant(reseller.TenantContext, uint, string, string) (*orderdomain.Order, error) {
	return l.order, l.err
}

func (l *forceNewOrderLookup) GetOrderByUserOrderNoForTenant(reseller.TenantContext, string, uint) (*orderdomain.Order, error) {
	return l.order, l.err
}

func (l *forceNewOrderLookup) GetOrderByUserForTenant(reseller.TenantContext, uint, uint) (*orderdomain.Order, error) {
	return l.order, l.err
}

func TestCreatePaymentHandlersPassForceNew(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, wantForceNew := range []bool{false, true} {
		for _, guest := range []bool{false, true} {
			name := "login"
			if guest {
				name = "guest"
			}
			if wantForceNew {
				name += "-force-new-true"
			} else {
				name += "-force-new-default-false"
			}

			t.Run(name, func(t *testing.T) {
				writer := &forceNewPaymentWriter{
					result: &CreatePaymentResult{Payment: &paymentdomain.Payment{ID: 1}},
				}
				orderLookup := &forceNewOrderLookup{
					order: &orderdomain.Order{ID: 42, OrderNo: "ORDER-1"},
				}
				handler := NewWriteHandler(orderLookup, orderLookup, writer)

				body := map[string]interface{}{
					"order_no":   "ORDER-1",
					"channel_id": 7,
				}
				if wantForceNew {
					body["force_new"] = true
				}
				bodyBytes, err := json.Marshal(body)
				if err != nil {
					t.Fatalf("marshal request body: %v", err)
				}

				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/payments", strings.NewReader(string(bodyBytes)))
				c.Request.Header.Set("Content-Type", "application/json")
				if guest {
					raw := base64.RawURLEncoding.EncodeToString([]byte("guest@example.com\nsecret"))
					c.Request.Header.Set("Authorization", "Guest "+raw)
				} else {
					c.Set("user_id", uint(9))
				}

				if guest {
					handler.CreateGuestPayment(c)
				} else {
					handler.CreatePayment(c)
				}

				if recorder.Code != http.StatusOK {
					t.Fatalf("HTTP status = %d, body=%s", recorder.Code, recorder.Body.String())
				}
				if len(writer.inputs) != 1 {
					t.Fatalf("CreatePayment calls = %d, want 1", len(writer.inputs))
				}
				if got := writer.inputs[0].ForceNew; got != wantForceNew {
					t.Fatalf("ForceNew = %v, want %v", got, wantForceNew)
				}
				if writer.inputs[0].OrderID != 42 || writer.inputs[0].ChannelID != 7 {
					t.Fatalf("unexpected payment input: %+v", writer.inputs[0])
				}
			})
		}
	}
}

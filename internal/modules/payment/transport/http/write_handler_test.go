package paymenthttp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	reseller "github.com/dujiao-next/internal/modules/reseller/contract"
	"github.com/dujiao-next/internal/platform/http/response"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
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

type createPaymentOrderLookup struct {
	forceNewOrderLookup
	userOrder      *orderdomain.Order
	guestOrder     *orderdomain.Order
	userErr        error
	guestErr       error
	userCalls      int
	guestCalls     int
	lastUserOrder  string
	lastGuestOrder string
	lastGuestEmail string
	lastGuestPwd   string
}

func (l *createPaymentOrderLookup) GetOrderByUserOrderNoForTenant(
	_ reseller.TenantContext, orderNo string, userID uint,
) (*orderdomain.Order, error) {
	l.userCalls++
	l.lastUserOrder = orderNo
	if l.userErr != nil {
		return nil, l.userErr
	}
	return l.userOrder, nil
}

func (l *createPaymentOrderLookup) GetOrderByGuestOrderNoForTenant(
	_ reseller.TenantContext, orderNo, email, password string,
) (*orderdomain.Order, error) {
	l.guestCalls++
	l.lastGuestOrder = orderNo
	l.lastGuestEmail = email
	l.lastGuestPwd = password
	if l.guestErr != nil {
		return nil, l.guestErr
	}
	return l.guestOrder, nil
}

type createPaymentRequestOptions struct {
	body          any
	rawBody       string
	guest         bool
	userID        *uint
	authHeader    string
	omitGuestAuth bool
}

func performCreatePaymentRequest(
	t *testing.T,
	handler *WriteHandler,
	opts createPaymentRequestOptions,
) (*httptest.ResponseRecorder, response.Response) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var bodyReader *strings.Reader
	if opts.rawBody != "" {
		bodyReader = strings.NewReader(opts.rawBody)
	} else {
		bodyBytes, err := json.Marshal(opts.body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		bodyReader = strings.NewReader(string(bodyBytes))
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/payments", bodyReader)
	c.Request.Header.Set("Content-Type", "application/json")
	if opts.userID != nil {
		c.Set("user_id", *opts.userID)
	}
	if opts.guest && !opts.omitGuestAuth {
		if opts.authHeader != "" {
			c.Request.Header.Set("Authorization", opts.authHeader)
		} else {
			raw := base64.RawURLEncoding.EncodeToString([]byte("guest@example.com\nsecret"))
			c.Request.Header.Set("Authorization", "Guest "+raw)
		}
	}

	if opts.guest {
		handler.CreateGuestPayment(c)
	} else {
		handler.CreatePayment(c)
	}

	if recorder.Code != http.StatusOK {
		t.Fatalf("HTTP status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	var decoded response.Response
	if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode response %q: %v", recorder.Body.String(), err)
	}
	return recorder, decoded
}

func assertCreatePaymentStatusCode(t *testing.T, decoded response.Response, want int, wantMsg string) {
	t.Helper()
	if decoded.StatusCode != want {
		t.Fatalf("status_code = %d, want %d; response=%+v", decoded.StatusCode, want, decoded)
	}
	if wantMsg == "" {
		if decoded.Msg == "" {
			t.Fatalf("error response must contain a message: %+v", decoded)
		}
		return
	}
	if decoded.Msg != wantMsg {
		t.Fatalf("msg = %q, want %q; response=%+v", decoded.Msg, wantMsg, decoded)
	}
}

func assertCreatePaymentSuccessPayload(t *testing.T, decoded response.Response, paymentID, channelID uint) {
	t.Helper()
	if decoded.StatusCode != 0 || decoded.Msg != "success" {
		t.Fatalf("success response mismatch: %+v", decoded)
	}
	data, ok := decoded.Data.(map[string]any)
	if !ok {
		t.Fatalf("data type = %T, want map[string]any", decoded.Data)
	}
	if got, ok := data["payment_id"].(float64); !ok || uint(got) != paymentID {
		t.Fatalf("payment_id = %#v, want %d", data["payment_id"], paymentID)
	}
	if got, ok := data["channel_id"].(float64); !ok || uint(got) != channelID {
		t.Fatalf("channel_id = %#v, want %d", data["channel_id"], channelID)
	}
}

func TestMemberCreatePaymentHandlerErrorAndSuccessBranches(t *testing.T) {
	validBody := map[string]any{"order_no": "ORDER-1", "channel_id": 8, "use_balance": true, "force_new": true}
	order := &orderdomain.Order{ID: 42, OrderNo: "ORDER-1"}
	userID := uint(9)
	successPayment := &paymentdomain.Payment{
		ID:        123,
		ChannelID: 8,
		Amount:    money.FromDecimal(decimal.NewFromInt(50)),
	}

	tests := []struct {
		name           string
		userID         *uint
		body           any
		rawBody        string
		orderErr       error
		paymentErr     error
		wantCode       int
		wantMsg        string
		wantOrderCalls int
		wantPayCalls   int
		wantOrderID    uint
		wantChannelID  uint
		wantUseBalance bool
		wantForceNew   bool
		assertSuccess  bool
	}{
		{
			name:           "missing user id is unauthorized",
			body:           validBody,
			wantCode:       response.CodeUnauthorized,
			wantOrderCalls: 0,
			wantPayCalls:   0,
		},
		{
			name:           "missing order number is a bind error",
			userID:         &userID,
			body:           map[string]any{"channel_id": 8},
			wantCode:       response.CodeBadRequest,
			wantMsg:        "OrderNo: 不能为空",
			wantOrderCalls: 0,
			wantPayCalls:   0,
		},
		{
			name:           "malformed json is a bind error",
			userID:         &userID,
			rawBody:        `{"order_no":`,
			wantCode:       response.CodeBadRequest,
			wantMsg:        "请求参数错误",
			wantOrderCalls: 0,
			wantPayCalls:   0,
		},
		{
			name:           "order not found maps to 404",
			userID:         &userID,
			body:           validBody,
			orderErr:       ErrOrderNotFound,
			wantCode:       response.CodeNotFound,
			wantMsg:        "订单不存在",
			wantOrderCalls: 1,
			wantPayCalls:   0,
		},
		{
			name:           "generic order lookup failure maps to 500",
			userID:         &userID,
			body:           validBody,
			orderErr:       errors.New("database unavailable"),
			wantCode:       response.CodeInternal,
			wantOrderCalls: 1,
			wantPayCalls:   0,
		},
		{
			name:           "payment invalid error maps to 400",
			userID:         &userID,
			body:           validBody,
			orderErr:       nil,
			paymentErr:     ErrPaymentInvalid,
			wantCode:       response.CodeBadRequest,
			wantMsg:        "支付请求不合法",
			wantOrderCalls: 1,
			wantPayCalls:   1,
			wantOrderID:    42,
			wantChannelID:  8,
			wantUseBalance: true,
			wantForceNew:   true,
		},
		{
			name:           "successful creation passes normalized input",
			userID:         &userID,
			body:           validBody,
			wantCode:       0,
			wantOrderCalls: 1,
			wantPayCalls:   1,
			wantOrderID:    42,
			wantChannelID:  8,
			wantUseBalance: true,
			wantForceNew:   true,
			assertSuccess:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := &createPaymentOrderLookup{userOrder: order, userErr: tt.orderErr}
			writer := &forceNewPaymentWriter{
				result: &CreatePaymentResult{Payment: successPayment, Channel: &paymentdomain.PaymentChannel{ID: 8}},
				err:    tt.paymentErr,
			}
			handler := NewWriteHandler(lookup, lookup, writer)

			_, decoded := performCreatePaymentRequest(t, handler, createPaymentRequestOptions{
				body:    tt.body,
				rawBody: tt.rawBody,
				userID:  tt.userID,
			})
			if tt.wantCode != 0 {
				assertCreatePaymentStatusCode(t, decoded, tt.wantCode, tt.wantMsg)
			} else {
				assertCreatePaymentSuccessPayload(t, decoded, successPayment.ID, 8)
			}
			if lookup.userCalls != tt.wantOrderCalls {
				t.Fatalf("user order calls = %d, want %d", lookup.userCalls, tt.wantOrderCalls)
			}
			if len(writer.inputs) != tt.wantPayCalls {
				t.Fatalf("payment calls = %d, want %d", len(writer.inputs), tt.wantPayCalls)
			}
			if tt.wantPayCalls == 1 {
				input := writer.inputs[0]
				if input.OrderID != tt.wantOrderID || input.ChannelID != tt.wantChannelID ||
					input.UseBalance != tt.wantUseBalance || input.ForceNew != tt.wantForceNew {
					t.Fatalf("unexpected payment input: %+v", input)
				}
				if input.Context == nil || input.RequestScheme != "http" {
					t.Fatalf("request context/scheme not propagated: ctx=%v scheme=%q", input.Context, input.RequestScheme)
				}
			}
		})
	}
}

func TestGuestCreatePaymentHandlerErrorAndSuccessBranches(t *testing.T) {
	validBody := map[string]any{
		"order_no":    "GUEST-ORDER-1",
		"channel_id":  9,
		"use_balance": true,
		"force_new":   true,
	}
	order := &orderdomain.Order{ID: 77, OrderNo: "GUEST-ORDER-1"}
	successPayment := &paymentdomain.Payment{ID: 456, ChannelID: 9}

	tests := []struct {
		name           string
		authHeader     string
		omitGuestAuth  bool
		body           any
		rawBody        string
		orderErr       error
		paymentErr     error
		wantCode       int
		wantMsg        string
		wantOrderCalls int
		wantPayCalls   int
		assertSuccess  bool
	}{
		{
			name:           "missing credentials returns guest email required",
			omitGuestAuth:  true,
			body:           validBody,
			wantCode:       response.CodeBadRequest,
			wantMsg:        "游客邮箱不能为空",
			wantOrderCalls: 0,
			wantPayCalls:   0,
		},
		{
			name:           "malformed credentials returns guest email required",
			authHeader:     "Guest not-base64!",
			body:           validBody,
			wantCode:       response.CodeBadRequest,
			wantMsg:        "游客邮箱不能为空",
			wantOrderCalls: 0,
			wantPayCalls:   0,
		},
		{
			name:           "missing order number is a bind error before credentials",
			authHeader:     "Guest " + base64.RawURLEncoding.EncodeToString([]byte("guest@example.com\nsecret")),
			body:           map[string]any{"channel_id": 9},
			wantCode:       response.CodeBadRequest,
			wantMsg:        "OrderNo: 不能为空",
			wantOrderCalls: 0,
			wantPayCalls:   0,
		},
		{
			name:           "missing channel is a bind error",
			authHeader:     "Guest " + base64.RawURLEncoding.EncodeToString([]byte("guest@example.com\nsecret")),
			body:           map[string]any{"order_no": "GUEST-ORDER-1"},
			wantCode:       response.CodeBadRequest,
			wantMsg:        "ChannelID: 不能为空",
			wantOrderCalls: 0,
			wantPayCalls:   0,
		},
		{
			name:           "guest order not found maps to 404",
			authHeader:     "Guest " + base64.RawURLEncoding.EncodeToString([]byte("guest@example.com\nsecret")),
			body:           validBody,
			orderErr:       ErrGuestOrderNotFound,
			wantCode:       response.CodeNotFound,
			wantMsg:        "未找到匹配的游客订单",
			wantOrderCalls: 1,
			wantPayCalls:   0,
		},
		{
			name:           "generic guest lookup failure maps to 500",
			authHeader:     "Guest " + base64.RawURLEncoding.EncodeToString([]byte("guest@example.com\nsecret")),
			body:           validBody,
			orderErr:       errors.New("order database down"),
			wantCode:       response.CodeInternal,
			wantOrderCalls: 1,
			wantPayCalls:   0,
		},
		{
			name:           "guest payment creation error is mapped",
			authHeader:     "Guest " + base64.RawURLEncoding.EncodeToString([]byte("guest@example.com\nsecret")),
			body:           validBody,
			paymentErr:     ErrPaymentChannelInactive,
			wantCode:       response.CodeBadRequest,
			wantMsg:        "支付渠道已停用",
			wantOrderCalls: 1,
			wantPayCalls:   1,
		},
		{
			name:           "successful guest creation forces balance off and propagates fields",
			authHeader:     "Guest " + base64.RawURLEncoding.EncodeToString([]byte("guest@example.com\nsecret")),
			body:           validBody,
			wantCode:       0,
			wantOrderCalls: 1,
			wantPayCalls:   1,
			assertSuccess:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := &createPaymentOrderLookup{guestOrder: order, guestErr: tt.orderErr}
			writer := &forceNewPaymentWriter{
				result: &CreatePaymentResult{Payment: successPayment, Channel: &paymentdomain.PaymentChannel{ID: 9}},
				err:    tt.paymentErr,
			}
			handler := NewWriteHandler(lookup, lookup, writer)

			_, decoded := performCreatePaymentRequest(t, handler, createPaymentRequestOptions{
				body:          tt.body,
				rawBody:       tt.rawBody,
				guest:         true,
				authHeader:    tt.authHeader,
				omitGuestAuth: tt.omitGuestAuth,
			})
			if tt.wantCode != 0 {
				assertCreatePaymentStatusCode(t, decoded, tt.wantCode, tt.wantMsg)
			} else {
				assertCreatePaymentSuccessPayload(t, decoded, successPayment.ID, 9)
			}
			if lookup.guestCalls != tt.wantOrderCalls {
				t.Fatalf("guest order calls = %d, want %d", lookup.guestCalls, tt.wantOrderCalls)
			}
			if len(writer.inputs) != tt.wantPayCalls {
				t.Fatalf("payment calls = %d, want %d", len(writer.inputs), tt.wantPayCalls)
			}
			if tt.wantPayCalls == 1 {
				input := writer.inputs[0]
				if input.OrderID != order.ID || input.ChannelID != 9 || input.UseBalance || !input.ForceNew {
					t.Fatalf("unexpected guest payment input: %+v", input)
				}
				if lookup.lastGuestEmail != "guest@example.com" || lookup.lastGuestPwd != "secret" ||
					lookup.lastGuestOrder != "GUEST-ORDER-1" {
					t.Fatalf("guest lookup credentials/order not propagated: order=%q email=%q password=%q",
						lookup.lastGuestOrder, lookup.lastGuestEmail, lookup.lastGuestPwd)
				}
			}
		})
	}
}

func TestNewWriteHandlerRejectsNilDependencies(t *testing.T) {
	lookup := &forceNewOrderLookup{}
	writer := &forceNewPaymentWriter{}
	tests := []struct {
		name        string
		guestOrders GuestOrderLookup
		userOrders  UserOrderLookup
		payments    PaymentWriter
	}{
		{name: "nil guest lookup", guestOrders: nil, userOrders: lookup, payments: writer},
		{name: "nil user lookup", guestOrders: lookup, userOrders: nil, payments: writer},
		{name: "nil payment writer", guestOrders: lookup, userOrders: lookup, payments: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				recovered := recover()
				if recovered == nil {
					t.Fatal("expected panic for nil dependency")
				}
				if !strings.Contains(fmt.Sprint(recovered), "required dependency is nil") {
					t.Fatalf("panic = %v, want required dependency message", recovered)
				}
			}()
			NewWriteHandler(tt.guestOrders, tt.userOrders, tt.payments)
		})
	}
}

type retryAfterTestError struct {
	seconds int64
}

func (e retryAfterTestError) Error() string { return "rate limited" }

func (e retryAfterTestError) RetryAfterSeconds() int64 { return e.seconds }

func TestRetryAfterSeconds(t *testing.T) {
	if got := retryAfterSeconds(retryAfterTestError{seconds: 12}); got != 12 {
		t.Fatalf("retryAfterSeconds = %d, want 12", got)
	}
	if got := retryAfterSeconds(errors.New("no retry hint")); got != 0 {
		t.Fatalf("retryAfterSeconds for plain error = %d, want 0", got)
	}
}

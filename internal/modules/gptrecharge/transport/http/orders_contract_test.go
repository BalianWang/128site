package gpthttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"

	"github.com/gin-gonic/gin"
)

type fakeCheckoutService struct {
	called bool
	input  gptcontract.CheckoutInput
	order  *orderdomain.Order
	err    error
}

func (f *fakeCheckoutService) CreateRechargeOrder(input gptcontract.CheckoutInput) (*orderdomain.Order, error) {
	f.called = true
	f.input = input
	if f.err != nil {
		return nil, f.err
	}
	if f.order != nil {
		return f.order, nil
	}
	return &orderdomain.Order{ID: 9001, OrderNo: "RG-9001"}, nil
}

type fakePlanCatalog struct {
	items []PlanItem
	err   error
}

func (f *fakePlanCatalog) Plans(_ context.Context) ([]PlanItem, error) {
	return f.items, f.err
}

func newContractRouter(orders CheckoutOrderService, gate SaleGate, plans PlanCatalog) *gin.Engine {
	gin.SetMode(gin.TestMode)
	handler := NewStorefrontHandler(nil, orders, nil, nil, nil, gate, plans, nil, "test-secret")
	router := gin.New()
	g := router.Group("/gpt-recharge")
	g.GET("/plans", handler.Plans)
	g.POST("/orders", handler.CreateOrder)
	return router
}

func decodeContractBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body struct {
		StatusCode int            `json:"status_code"`
		Data       map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v body=%s", err, rec.Body.String())
	}
	return body.Data
}

func newCreateRequest(body string, idempotencyKey string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	return req
}

func TestPlansReturnsObjectArray(t *testing.T) {
	plans := &fakePlanCatalog{items: []PlanItem{
		{SKUID: 11, SKUCode: "PLUS", Name: "PLUS", Price: "100.00", Currency: "CNY", Saleable: true},
		{SKUID: 12, SKUCode: "PRO5", Name: "PRO5", Price: "500.00", Currency: "CNY", Saleable: false},
	}}
	router := newContractRouter(nil, fakeSaleGate{}, plans)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeContractBody(t, rec)
	raw, ok := data["plans"].([]any)
	if !ok {
		t.Fatalf("plans must be an array, got %T body=%s", data["plans"], rec.Body.String())
	}
	if len(raw) != 2 {
		t.Fatalf("plans len=%d, want 2", len(raw))
	}
	first := raw[0].(map[string]any)
	for _, field := range []string{"sku_id", "sku_code", "price", "currency", "saleable"} {
		if _, exists := first[field]; !exists {
			t.Fatalf("plan item missing field %q, body=%s", field, rec.Body.String())
		}
	}
	if first["sku_code"] != "PLUS" || first["saleable"] != true {
		t.Fatalf("first plan=%+v", first)
	}
}

func TestPlansEmptyWhenSaleClosed(t *testing.T) {
	plans := &fakePlanCatalog{items: []PlanItem{{SKUCode: "PLUS"}}}
	router := newContractRouter(nil, fakeSaleGate{err: errors.New("not ready")}, plans)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeContractBody(t, rec)
	raw, _ := data["plans"].([]any)
	if len(raw) != 0 {
		t.Fatalf("closed gate must return empty directory, body=%s", rec.Body.String())
	}
}

func TestCreateOrderAcceptsBothSkuAndSkuID(t *testing.T) {
	t.Run("sku code field", func(t *testing.T) {
		orders := &fakeCheckoutService{}
		router := newContractRouter(orders, fakeSaleGate{}, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newCreateRequest(`{"sku":"PLUS","contact":"buyer@example.com","request_key":"rk-1"}`, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !orders.called || orders.input.SKU != "PLUS" || orders.input.SKUID != "" {
			t.Fatalf("service sku=%q sku_id=%q called=%v", orders.input.SKU, orders.input.SKUID, orders.called)
		}
	})

	t.Run("sku_id numeric field forwarded separately", func(t *testing.T) {
		orders := &fakeCheckoutService{}
		router := newContractRouter(orders, fakeSaleGate{}, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newCreateRequest(`{"sku_id":"12","contact":"buyer@example.com","request_key":"rk-2"}`, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !orders.called || orders.input.SKUID != "12" || orders.input.SKU != "" {
			t.Fatalf("service sku=%q sku_id=%q called=%v", orders.input.SKU, orders.input.SKUID, orders.called)
		}
	})
}

func TestCreateOrderRejectsEmptySkuIdentity(t *testing.T) {
	orders := &fakeCheckoutService{}
	router := newContractRouter(orders, fakeSaleGate{}, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, newCreateRequest(`{"contact":"buyer@example.com","request_key":"rk-3"}`, ""))
	if got := decodeOrderStatus(t, rec); got != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", got, rec.Body.String())
	}
	if orders.called {
		t.Fatal("empty sku identity must not reach order service")
	}
}

func TestCreateOrderRejectsMissingRequestKey(t *testing.T) {
	orders := &fakeCheckoutService{}
	router := newContractRouter(orders, fakeSaleGate{}, nil)

	// 头与 body 都缺 request_key。
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, newCreateRequest(`{"sku":"PLUS","contact":"buyer@example.com"}`, ""))
	if got := decodeOrderStatus(t, rec); got != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", got, rec.Body.String())
	}
	if orders.called {
		t.Fatal("missing request_key must not reach order service")
	}
}

func TestCreateOrderRequestKeyHeaderPreferredAndBodyFallback(t *testing.T) {
	t.Run("header takes priority", func(t *testing.T) {
		orders := &fakeCheckoutService{}
		router := newContractRouter(orders, fakeSaleGate{}, nil)
		body := `{"sku":"PLUS","contact":"buyer@example.com","request_key":"body-rk"}`
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newCreateRequest(body, "header-rk"))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if orders.input.RequestKey != "header-rk" {
			t.Fatalf("request_key=%q, want header value", orders.input.RequestKey)
		}
	})

	t.Run("body fallback", func(t *testing.T) {
		orders := &fakeCheckoutService{}
		router := newContractRouter(orders, fakeSaleGate{}, nil)
		body := `{"sku":"PLUS","contact":"buyer@example.com","request_key":"body-rk"}`
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newCreateRequest(body, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if orders.input.RequestKey != "body-rk" {
			t.Fatalf("request_key=%q, want body fallback", orders.input.RequestKey)
		}
	})
}

// payStartStub 以固定 PaymentStart 应答，用于校验发起支付的线上 JSON 契约。
type payStartStub struct{ start paymentcontract.PaymentStart }

func (f *payStartStub) StartRechargePayment(context.Context, uint, []byte) (paymentcontract.PaymentStart, error) {
	return f.start, nil
}

func (f *payStartStub) RecheckRechargePayment(context.Context, uint) error { return nil }

func (f *payStartStub) RecheckRechargePaymentByOrder(context.Context, uint, []byte) error { return nil }

func newPayRequest(orderNo string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/"+orderNo+"/pay", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	return req
}

// TestReviewPayResponseExposesPayFields 守住缺陷 13：PaymentStart 必须带显式 JSON 标签，
// 前端才能读到跳转链接 / 二维码 / 处理中三种结果；无标签时线上键名会退化成 Go 字段名
// （PayURL / QRCode），前端 `data.pay_url` 恒为空，点"去支付"没有任何反应。
func TestReviewPayResponseExposesPayFields(t *testing.T) {
	order := &orderdomain.Order{ID: 7001, OrderNo: "RG-7001"}
	gate := &fakeSaleGate{}

	cases := []struct {
		name   string
		start  paymentcontract.PaymentStart
		assert func(t *testing.T, data map[string]any)
	}{
		{
			name:  "跳转支付",
			start: paymentcontract.PaymentStart{PaymentID: 11, GatewayOrderNo: "GW-1", Status: "pending", PayURL: "https://pay.example.com/redirect/1"},
			assert: func(t *testing.T, data map[string]any) {
				t.Helper()
				if got, _ := data["pay_url"].(string); got != "https://pay.example.com/redirect/1" {
					t.Fatalf("pay_url = %#v, want redirect link", data["pay_url"])
				}
				if _, ok := data["PayURL"]; ok {
					t.Fatalf("响应仍暴露 Go 字段名 PayURL，前端读不到：%v", data)
				}
				if got, _ := data["qr_code"].(string); got != "" {
					t.Fatalf("qr_code = %#v, want empty", data["qr_code"])
				}
				if got, _ := data["processing"].(bool); got {
					t.Fatalf("processing = true, want false")
				}
			},
		},
		{
			name:  "二维码支付",
			start: paymentcontract.PaymentStart{PaymentID: 12, GatewayOrderNo: "GW-2", Status: "pending", QRCode: "https://pay.example.com/qr/2"},
			assert: func(t *testing.T, data map[string]any) {
				t.Helper()
				if got, _ := data["qr_code"].(string); got != "https://pay.example.com/qr/2" {
					t.Fatalf("qr_code = %#v, want qr content", data["qr_code"])
				}
				if _, ok := data["QRCode"]; ok {
					t.Fatalf("响应仍暴露 Go 字段名 QRCode：%v", data)
				}
				if got, _ := data["pay_url"].(string); got != "" {
					t.Fatalf("pay_url = %#v, want empty", data["pay_url"])
				}
			},
		},
		{
			name:  "网关处理中",
			start: paymentcontract.PaymentStart{PaymentID: 13, Status: "processing", Processing: true},
			assert: func(t *testing.T, data map[string]any) {
				t.Helper()
				if got, _ := data["processing"].(bool); !got {
					t.Fatalf("processing = %#v, want true", data["processing"])
				}
				if _, ok := data["Processing"]; ok {
					t.Fatalf("响应仍暴露 Go 字段名 Processing：%v", data)
				}
				if got, _ := data["pay_url"].(string); got != "" {
					t.Fatalf("pay_url = %#v, want empty", data["pay_url"])
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := newStorefrontRouter(&payStartStub{start: tc.start}, &fakeOrderResolver{order: order}, gate)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, newPayRequest(order.OrderNo))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
			}
			data := decodeContractBody(t, rec)
			if got, _ := data["payment_id"].(float64); got != float64(tc.start.PaymentID) {
				t.Fatalf("payment_id = %#v, want %d", data["payment_id"], tc.start.PaymentID)
			}
			if got, _ := data["gateway_order_no"].(string); got != tc.start.GatewayOrderNo {
				t.Fatalf("gateway_order_no = %#v, want %q", data["gateway_order_no"], tc.start.GatewayOrderNo)
			}
			tc.assert(t, data)
		})
	}
}

// TestReviewCheckoutCatalogSKUIDRoundTrip 守住缺陷 11 的真实 HTTP 往返：先读目录拿到的
// sku_id 原样回传下单，必须被接受（目录给 string、下单要 string，中间不做类型转换）。
func TestReviewCheckoutCatalogSKUIDRoundTrip(t *testing.T) {
	plans := &fakePlanCatalog{items: []PlanItem{
		{SKUID: 21, SKUCode: "PLUS", Name: "PLUS", Price: "100.00", Currency: "CNY", Saleable: true},
	}}
	router := newContractRouter(&fakeCheckoutService{}, &fakeSaleGate{}, plans)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("plans status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var catalog struct {
		Data struct {
			Plans []map[string]any `json:"plans"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &catalog); err != nil {
		t.Fatalf("decode plans: %v body=%s", err, rec.Body.String())
	}
	if len(catalog.Data.Plans) != 1 {
		t.Fatalf("plans = %v, want 1 item", catalog.Data.Plans)
	}
	skuID, ok := catalog.Data.Plans[0]["sku_id"].(string)
	if !ok || skuID != "21" {
		t.Fatalf("catalog sku_id = %#v, want string \"21\"", catalog.Data.Plans[0]["sku_id"])
	}

	// 页面把目录里的 sku_id 原值回传，不做 String()/Number() 转换。
	body := `{"sku_id":"` + skuID + `","contact":"buyer@example.com","request_key":"rk-roundtrip"}`
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, newCreateRequest(body, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("create status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
}

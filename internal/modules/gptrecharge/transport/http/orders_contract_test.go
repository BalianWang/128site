package gpthttp

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/dujiao-next/internal/constants"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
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
	items     []PlanItem
	err       error
	calls     int
	lastQuery string
}

func (f *fakePlanCatalog) Plans(_ context.Context, planQuery string) ([]PlanItem, error) {
	f.calls++
	f.lastQuery = planQuery
	return f.items, f.err
}

func newContractRouter(orders CheckoutOrderService, gate SaleGate, plans PlanCatalog) *gin.Engine {
	gin.SetMode(gin.TestMode)
	handler := NewStorefrontHandler(nil, orders, nil, gate, plans, nil, "test-secret")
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
	// 生产目录会丢弃不可售档（出参里实际只有可售项），这里故意保留一条 Saleable=false，
	// 用来覆盖接口「原样透出 saleable 字段」的契约与前端对不可售档的降级分支。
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

func TestPlansForwardsPlanQuery(t *testing.T) {
	plans := &fakePlanCatalog{items: []PlanItem{{SKUCode: "MOCK001", Price: "0.01"}}}
	router := newContractRouter(nil, fakeSaleGate{}, plans)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans?plan=mock001", nil)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if plans.lastQuery != "mock001" {
		t.Fatalf("catalog must receive raw plan query, got %q", plans.lastQuery)
	}
}

func TestPlansDefaultQueryIsEmptyString(t *testing.T) {
	plans := &fakePlanCatalog{items: []PlanItem{{SKUCode: "PLUS"}}}
	router := newContractRouter(nil, fakeSaleGate{}, plans)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if plans.lastQuery != "" {
		t.Fatalf("default plan query must be empty, got %q", plans.lastQuery)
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

// newRegistryRouter 经真实路由注册表 RegisterStorefrontRoutes 挂载 handler（沿用生产
// 同一 "/api/v1" 前缀与 "/gpt-recharge" 子组），不在测试里手抄路径或自建 mux 冒充注册表。
// csrf / limiter 传直通替身：本组只证明开售门禁的行为拒绝，写保护由既有 CSRF 测试覆盖。
func newRegistryRouter(orders CheckoutOrderService, payments RechargePaymentService, gate SaleGate, plans PlanCatalog, resolver OrderResolver) *gin.Engine {
	gin.SetMode(gin.TestMode)
	handler := NewStorefrontHandler(nil, orders, payments, gate, plans, resolver, "test-secret")
	router := gin.New()
	group := router.Group("/api/v1")
	noop := func(c *gin.Context) { c.Next() }
	RegisterStorefrontRoutes(group, handler, nil, nil, noop, nil, nil)
	return router
}

// newRegistryCreateRequest / newRegistryPayRequest 携带与生产一致的 "/api/v1" 前缀。
func newRegistryCreateRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/orders", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	return req
}

func newRegistryPayRequest(orderNo string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/gpt-recharge/orders/"+orderNo+"/pay", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	return req
}

// TestStorefrontSaleGateClosesAllEntries 守住独立授权门禁（缺陷 02 / 验收矩阵第 12 项）：
// 目录、下单、发起支付三个买家入口在门禁未注入、授权能力缺失、授权契约未就绪三种失败态下
// 必须 fail-closed：目录回 200 空目录且目录服务零调用；下单与发起支付给明确业务拒绝，
// 订单、占卡、支付尝试与网关调用增量全为零。对照组（门禁开放）必须真正到达业务服务，
// 拒绝用 404 / 参数错误 / 中间件拦截冒充门禁生效。
func TestStorefrontSaleGateClosesAllEntries(t *testing.T) {
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}
	seedPlans := []PlanItem{{SKUID: 11, SKUCode: "PLUS", Name: "PLUS", Price: "100.00", Currency: "CNY", Saleable: true}}

	// 对照组：门禁开放时三个入口都必须真正触达业务服务。
	t.Run("control_reaches_business_services_when_gate_open", func(t *testing.T) {
		orders := &fakeCheckoutService{}
		payments := &fakeRechargePayments{}
		plans := &fakePlanCatalog{items: seedPlans}
		router := newRegistryRouter(orders, payments, fakeSaleGate{}, plans, resolver)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/gpt-recharge/plans", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("plans status=%d body=%s", rec.Code, rec.Body.String())
		}
		if plans.calls != 1 {
			t.Fatalf("control plans catalog calls=%d, want 1", plans.calls)
		}
		data := decodeContractBody(t, rec)
		if raw, _ := data["plans"].([]any); len(raw) != 1 {
			t.Fatalf("control plans len=%d, body=%s", len(raw), rec.Body.String())
		}

		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, newRegistryCreateRequest(`{"sku":"PLUS","contact":"buyer@example.com","request_key":"rk-control"}`))
		if got := decodeOrderStatus(t, rec); got != 0 {
			t.Fatalf("control create status=%d body=%s", got, rec.Body.String())
		}
		if !orders.called {
			t.Fatal("control create must reach checkout service")
		}

		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, newRegistryPayRequest("ORD-5001"))
		if rec.Code != http.StatusOK {
			t.Fatalf("control pay status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !payments.called {
			t.Fatal("control pay must reach payment service")
		}
	})

	// 失败态：门禁未注入（gate 为 nil）、授权能力缺失（authCap==nil）、授权契约未就绪
	// （AuthorizationContractReady()==false）。后两种在应用层 ReadyForSale 同为
	// ErrSaleAuthorizationUnavailable（见 application/reconcile_test.go），传输层映射同一哨兵。
	cases := []struct {
		name string
		gate SaleGate
	}{
		{name: "gate_not_injected", gate: nil},
		{name: "auth_capability_missing", gate: fakeSaleGate{err: gptapplication.ErrSaleAuthorizationUnavailable}},
		{name: "auth_contract_not_ready", gate: fakeSaleGate{err: gptapplication.ErrSaleAuthorizationUnavailable}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orders := &fakeCheckoutService{}
			payments := &fakeRechargePayments{}
			plans := &fakePlanCatalog{items: seedPlans}
			router := newRegistryRouter(orders, payments, tc.gate, plans, resolver)

			// 目录：200 + 空目录，目录服务零调用。
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/gpt-recharge/plans", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("plans status=%d body=%s", rec.Code, rec.Body.String())
			}
			data := decodeContractBody(t, rec)
			if raw, _ := data["plans"].([]any); len(raw) != 0 {
				t.Fatalf("closed gate must return empty directory, body=%s", rec.Body.String())
			}
			if plans.calls != 0 {
				t.Fatalf("closed gate must not reach catalog, calls=%d", plans.calls)
			}

			// 下单：明确业务拒绝，订单服务零调用（不建单、不占卡、不发支付尝试）。
			rec = httptest.NewRecorder()
			router.ServeHTTP(rec, newRegistryCreateRequest(`{"sku":"PLUS","contact":"buyer@example.com","request_key":"rk-closed"}`))
			if got := decodeOrderStatus(t, rec); got == 0 {
				t.Fatalf("closed gate must reject create order, body=%s", rec.Body.String())
			}
			if orders.called {
				t.Fatal("closed gate must not reach checkout service")
			}

			// 发起支付：明确业务拒绝，支付服务零调用（不签发链接、不触达网关）。
			rec = httptest.NewRecorder()
			router.ServeHTTP(rec, newRegistryPayRequest("ORD-5001"))
			if got := decodeOrderStatus(t, rec); got == 0 {
				t.Fatalf("closed gate must reject pay, body=%s", rec.Body.String())
			}
			if payments.called {
				t.Fatal("closed gate must not reach payment service")
			}
		})
	}
}

// TestStorefrontRoutesDropLegacyGrantChain 安全回归：旧授权链（challenge / preview-grant /
// confirm-grant / change-account）已整体废弃，路由表中不得再注册任何对应入口；
// 新链（提交会话 / 绑定订单 / 补交 / 销毁）路由必须保留。
func TestStorefrontRoutesDropLegacyGrantChain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("")
	sessionHandler := NewSessionHandler(&fakeSessionService{}, &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}})
	RegisterStorefrontRoutes(group, nil, nil, sessionHandler, nil, nil, nil)

	var routes []string
	for _, r := range router.Routes() {
		routes = append(routes, r.Method+" "+r.Path)
	}

	for _, legacy := range []string{"/challenge", "/preview-grant", "/confirm-grant", "/change-account"} {
		for _, p := range routes {
			if strings.Contains(p, legacy) {
				t.Fatalf("legacy grant-chain endpoint must be unregistered: %s", p)
			}
		}
	}

	want := map[string]bool{
		"POST /gpt-recharge/orders":                   true,
		"POST /gpt-recharge/sessions":                 true,
		"DELETE /gpt-recharge/sessions/:session_ref":  true,
		"POST /gpt-recharge/orders/:order_id/session": true,
	}
	got := map[string]bool{}
	for _, p := range routes {
		got[p] = true
	}
	for route := range want {
		if !got[route] {
			t.Fatalf("retained new-chain route missing: %s; all=%v", route, routes)
		}
	}
}

type payModeStub struct {
	start    paymentcontract.PaymentStart
	called   bool
	mode     string
	forceNew bool
}

func (f *payModeStub) StartRechargePayment(context.Context, uint, []byte) (paymentcontract.PaymentStart, error) {
	return f.start, nil
}

func (f *payModeStub) StartRechargePaymentWithMode(_ context.Context, _ uint, _ []byte, mode string, forceNew bool) (paymentcontract.PaymentStart, error) {
	f.called = true
	f.mode = mode
	f.forceNew = forceNew
	return f.start, nil
}

func (f *payModeStub) RecheckRechargePayment(context.Context, uint) error { return nil }

func (f *payModeStub) RecheckRechargePaymentByOrder(context.Context, uint, []byte) error { return nil }

func TestPayForwardsInteractionModeAndForceNew(t *testing.T) {
	order := &orderdomain.Order{ID: 7002, OrderNo: "RG-7002"}
	createdAt := time.Now().UTC()
	stub := &payModeStub{start: paymentcontract.PaymentStart{
		PaymentID:       21,
		GatewayOrderNo:  "GW-21",
		Status:          "pending",
		PayURL:          "https://epay.example.com/pay/21",
		QRCode:          "https://epay.example.com/qr/21",
		InteractionMode: constants.PaymentInteractionQR,
		CreatedAt:       &createdAt,
	}}
	router := newStorefrontRouter(stub, &fakeOrderResolver{order: order}, &fakeSaleGate{})
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/"+order.OrderNo+"/pay", strings.NewReader(`{"interaction_mode":"qr","force_new":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !stub.called || stub.mode != constants.PaymentInteractionQR || !stub.forceNew {
		t.Fatalf("mode call=%v mode=%q forceNew=%v", stub.called, stub.mode, stub.forceNew)
	}
	data := decodeContractBody(t, rec)
	if got, _ := data["interaction_mode"].(string); got != constants.PaymentInteractionQR {
		t.Fatalf("interaction_mode=%#v", data["interaction_mode"])
	}
	if got, _ := data["created_at"].(string); got == "" {
		t.Fatalf("created_at missing from pay response: %v", data)
	}
}

func TestPayRejectsUnknownInteractionMode(t *testing.T) {
	order := &orderdomain.Order{ID: 7003, OrderNo: "RG-7003"}
	stub := &payModeStub{}
	router := newStorefrontRouter(stub, &fakeOrderResolver{order: order}, &fakeSaleGate{})
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/"+order.OrderNo+"/pay", strings.NewReader(`{"interaction_mode":"bogus"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var body struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v body=%s", err, rec.Body.String())
	}
	if body.StatusCode != 400 {
		t.Fatalf("status_code=%d body=%s, want 400", body.StatusCode, rec.Body.String())
	}
	if stub.called {
		t.Fatal("invalid mode must not reach payment service")
	}
}

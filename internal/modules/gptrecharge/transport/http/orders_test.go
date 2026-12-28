package gpthttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/app/httpserver/middleware"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderapplication "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentrechargeapp "github.com/dujiao-next/internal/modules/payment/application/gptrecharge"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"

	"github.com/gin-gonic/gin"
)

func decodeOrderStatus(t *testing.T, rec *httptest.ResponseRecorder) int {
	t.Helper()
	var body struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode status: %v body=%s", err, rec.Body.String())
	}
	return body.StatusCode
}

type fakeRechargePayments struct {
	orderID    uint
	called     bool
	recheckID  uint
	digest     string
	recheckErr error
	startErr   error
}

func (f *fakeRechargePayments) StartRechargePayment(_ context.Context, orderID uint, browserDigest []byte) (paymentcontract.PaymentStart, error) {
	f.called = true
	f.orderID = orderID
	f.digest = string(browserDigest)
	return paymentcontract.PaymentStart{}, f.startErr
}

func (f *fakeRechargePayments) RecheckRechargePayment(_ context.Context, paymentID uint) error {
	f.recheckID = paymentID
	return nil
}

func (f *fakeRechargePayments) RecheckRechargePaymentByOrder(_ context.Context, orderID uint, browserDigest []byte) error {
	f.digest = string(browserDigest)
	f.called = true
	f.orderID = orderID
	return f.recheckErr
}

type fakeOrderResolver struct {
	order *orderdomain.Order
}

func (r *fakeOrderResolver) GetAnyByOrderNo(orderNo string) (*orderdomain.Order, error) {
	if r.order == nil || r.order.OrderNo != orderNo {
		return nil, nil
	}
	return r.order, nil
}

func (r *fakeOrderResolver) GetAnyByID(id uint) (*orderdomain.Order, error) {
	if r.order == nil || r.order.ID != id {
		return nil, nil
	}
	return r.order, nil
}

type fakeSaleGate struct {
	err error
}

func (g fakeSaleGate) ReadyForSale(_ context.Context) error { return g.err }

func newStorefrontRouter(payments RechargePaymentService, resolver OrderResolver, gate SaleGate) *gin.Engine {
	gin.SetMode(gin.TestMode)
	handler := NewStorefrontHandler(nil, nil, payments, gate, nil, resolver, "test-secret")
	router := gin.New()
	recharge := router.Group("/gpt-recharge")
	recharge.POST("/orders/:order_id/pay", handler.Pay)
	recharge.POST("/orders/:order_id/recheck", handler.Recheck)
	return router
}

func TestStorefrontPayBlockedWhenSaleClosed(t *testing.T) {
	payments := &fakeRechargePayments{}
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}
	gate := fakeSaleGate{err: errors.New("not ready")}

	router := newStorefrontRouter(payments, resolver, gate)
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/pay", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if got := decodeOrderStatus(t, rec); got != http.StatusConflict {
		t.Fatalf("pay closed gate status=%d body=%s, want 409", got, rec.Body.String())
	}
	if payments.called {
		t.Fatal("pay must not reach payment service while sale closed")
	}
}

func TestStorefrontPayPassesGateAndResolvesOrder(t *testing.T) {
	payments := &fakeRechargePayments{}
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}
	gate := fakeSaleGate{}

	router := newStorefrontRouter(payments, resolver, gate)
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/pay", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("pay open gate status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !payments.called || payments.orderID != 5001 {
		t.Fatalf("payment orderID=%d called=%v", payments.orderID, payments.called)
	}
	// 支付归属校验用的是服务端派生摘要，不是 Cookie 原值、也不是任务版本（缺陷 35）。
	if want := gptcontract.DeriveBrowserDigest(defaultSiteID, testBrowserRawA); payments.digest != want {
		t.Fatalf("payment digest=%q, want derived %q", payments.digest, want)
	}
}

// 缺凭据的支付请求在传输层就被拒绝：零值摘要不得进入资金路径。
func TestStorefrontPayWithoutCookieIsForbidden(t *testing.T) {
	payments := &fakeRechargePayments{}
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}

	router := newStorefrontRouter(payments, resolver, fakeSaleGate{})
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/pay", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if got := decodeOrderStatus(t, rec); got != http.StatusForbidden {
		t.Fatalf("pay without cookie status=%d body=%s, want 403", got, rec.Body.String())
	}
	if payments.called {
		t.Fatal("pay without cookie must not reach payment service")
	}
}

func TestStorefrontRecheckResolvesByOrderNo(t *testing.T) {
	payments := &fakeRechargePayments{}
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}

	router := newStorefrontRouter(payments, resolver, fakeSaleGate{})
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/recheck", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("recheck status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !payments.called || payments.orderID != 5001 {
		t.Fatalf("recheck orderID=%d called=%v", payments.orderID, payments.called)
	}
	// 查单与支付同口径：传服务端派生摘要，不传 Cookie 原值（缺陷 35/36）。
	if want := gptcontract.DeriveBrowserDigest(defaultSiteID, testBrowserRawA); payments.digest != want {
		t.Fatalf("recheck digest=%q, want derived %q", payments.digest, want)
	}

	// 不存在的订单号：404，不把路径当支付 ID 解析，也不外呼。
	unknown := &fakeRechargePayments{}
	routerUnknown := newStorefrontRouter(unknown, resolver, fakeSaleGate{})
	req = httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-9999/recheck", nil)
	rec = httptest.NewRecorder()
	routerUnknown.ServeHTTP(rec, req)
	if got := decodeOrderStatus(t, rec); got != http.StatusNotFound {
		t.Fatalf("unknown recheck status=%d body=%s, want 404", got, rec.Body.String())
	}
	if unknown.called {
		t.Fatal("recheck must not reach payment service for unknown order")
	}
}

// 缺凭据的查单请求在传输层就被拒绝：任何浏览器都不能让别人替它触发网关查询。
func TestStorefrontRecheckWithoutCookieIsForbidden(t *testing.T) {
	payments := &fakeRechargePayments{}
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}

	router := newStorefrontRouter(payments, resolver, fakeSaleGate{})
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/recheck", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if got := decodeOrderStatus(t, rec); got != http.StatusForbidden {
		t.Fatalf("recheck without cookie status=%d body=%s, want 403", got, rec.Body.String())
	}
	if payments.called {
		t.Fatal("recheck without cookie must not reach payment service")
	}
}

// 非持有人与不存在必须给出同一个结果：都按查无此单应答（缺陷 36）。
func TestStorefrontRecheckNonOwnerMatchesUnknownOrder(t *testing.T) {
	notOwner := &fakeRechargePayments{recheckErr: paymentrechargeapp.ErrRechargeAccessVersion}
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}
	router := newStorefrontRouter(notOwner, resolver, fakeSaleGate{})

	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/recheck", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawB)})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if got := decodeOrderStatus(t, rec); got != http.StatusNotFound {
		t.Fatalf("non-owner recheck status=%d body=%s, want 404", got, rec.Body.String())
	}
	ownerResp := rec.Body.String()

	unknown := &fakeRechargePayments{}
	routerUnknown := newStorefrontRouter(unknown, resolver, fakeSaleGate{})
	req = httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-9999/recheck", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawB)})
	rec = httptest.NewRecorder()
	routerUnknown.ServeHTTP(rec, req)
	if got := decodeOrderStatus(t, rec); got != http.StatusNotFound {
		t.Fatalf("unknown recheck status=%d body=%s, want 404", got, rec.Body.String())
	}
	// 差异只允许出现在 request_id 上：业务码与文案必须一致，否则可用来探测单号存在性。
	if msg := notFoundMessage(ownerResp); msg != notFoundMessage(rec.Body.String()) {
		t.Fatalf("non-owner msg=%q unknown msg=%q must match", msg, notFoundMessage(rec.Body.String()))
	}
	if unknown.called {
		t.Fatal("unknown order must not reach payment service")
	}
}

func notFoundMessage(body string) string {
	var parsed struct {
		Msg string `json:"msg"`
	}
	_ = json.Unmarshal([]byte(body), &parsed)
	return parsed.Msg
}

// 归属通过但没有待核对的在途尝试：按客户端可识别的业务冲突应答，不再落成
// 500「支付失败」——后者会让持单人误以为渠道出错而重复下单（复审 N5）。
func TestStorefrontRecheckWithoutPendingAttemptIsConflict(t *testing.T) {
	payments := &fakeRechargePayments{recheckErr: paymentrechargeapp.ErrRechargeAttemptNotFound}
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}
	router := newStorefrontRouter(payments, resolver, fakeSaleGate{})

	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/recheck", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if got := decodeOrderStatus(t, rec); got != http.StatusConflict {
		t.Fatalf("recheck without pending attempt status=%d body=%s, want 409", got, rec.Body.String())
	}
	// 与"查无此单"必须能区分：持有人有权知道本单已无待核对支付。
	if msg := notFoundMessage(rec.Body.String()); msg == "" {
		t.Fatalf("409 must carry a business message, body=%s", rec.Body.String())
	}
	if !payments.called {
		t.Fatal("ownership-passed recheck must reach the service")
	}
}

func TestReviewCheckout(t *testing.T) {
	b, _ := json.Marshal(PlanItem{SKUID: 123})
	var r checkoutRequest
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
}

// TestPlansCatalogTightensToSaleableItems 锁定目录路由口径：目录适配器已按库存余量、
// 价格为正、收款资格收紧过滤，路由层原样透传可售条目；收紧后的空目录回空 plans。
func TestPlansCatalogTightensToSaleableItems(t *testing.T) {
	plans := &fakePlanCatalog{items: []PlanItem{
		{SKUID: 11, SKUCode: "PLUS", Name: "PLUS", Price: "199.00", Currency: "CNY", Saleable: true},
	}}
	router := newContractRouter(nil, fakeSaleGate{}, plans)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeContractBody(t, rec)
	raw, _ := data["plans"].([]any)
	if len(raw) != 1 {
		t.Fatalf("plans len=%d, want 1, body=%s", len(raw), rec.Body.String())
	}

	empty := &fakePlanCatalog{items: nil}
	emptyRouter := newContractRouter(nil, fakeSaleGate{}, empty)
	rec2 := httptest.NewRecorder()
	emptyRouter.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
	data2 := decodeContractBody(t, rec2)
	if raw2, _ := data2["plans"].([]any); len(raw2) != 0 {
		t.Fatalf("empty catalog must return no plans, body=%s", rec2.Body.String())
	}
}

// TestBreakerOpenBlocksAllThreeSaleEntries 锁定熔断点亮后三处入口全部拒绝新售：
// 目录回空、下单拒绝、支付 409；均不触达目录 / 订单 / 支付下游。
func TestBreakerOpenBlocksAllThreeSaleEntries(t *testing.T) {
	// 目录入口：熔断拒绝后返回空 plans，不触达目录服务。
	plans := &fakePlanCatalog{items: []PlanItem{
		{SKUID: 11, SKUCode: "PLUS", Name: "PLUS", Price: "199.00", Currency: "CNY", Saleable: true},
	}}
	contractRouter := newContractRouter(nil, fakeSaleGate{err: gptapplication.ErrSaleBreakerOpen}, plans)
	rec := httptest.NewRecorder()
	contractRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("plans status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeContractBody(t, rec)
	if raw, _ := data["plans"].([]any); len(raw) != 0 {
		t.Fatalf("plans must be empty while breaker open: %s", rec.Body.String())
	}
	if plans.calls != 0 {
		t.Fatal("plans catalog must not be reached while breaker open")
	}

	// 下单入口：熔断拒绝（业务码非成功），不触达订单服务。
	checkout := &fakeCheckoutService{}
	orderRouter := newContractRouter(checkout, fakeSaleGate{err: gptapplication.ErrSaleBreakerOpen}, plans)
	rec = httptest.NewRecorder()
	orderRouter.ServeHTTP(rec, newCreateRequest(`{"sku":"PLUS"}`, "breaker-order-key"))
	if code := decodeOrderStatus(t, rec); code == 0 {
		t.Fatalf("create order must be rejected while breaker open: %s", rec.Body.String())
	}
	if checkout.called {
		t.Fatal("checkout service must not be reached while breaker open")
	}

	// 支付入口：409 拒绝，不触达支付服务。
	payments := &fakeRechargePayments{}
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}
	storeRouter := newStorefrontRouter(payments, resolver, fakeSaleGate{err: gptapplication.ErrSaleBreakerOpen})
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/pay", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	rec = httptest.NewRecorder()
	storeRouter.ServeHTTP(rec, req)
	if code := decodeOrderStatus(t, rec); code != http.StatusConflict {
		t.Fatalf("pay breaker status=%d body=%s, want 409", code, rec.Body.String())
	}
	if payments.called {
		t.Fatal("payment service must not be reached while breaker open")
	}
}

// TestBreakerUnavailableBlocksSaleEntry 熔断状态不可用同样 fail-closed：下单入口拒绝，
// 不得把损坏态当未熔断放行。
func TestBreakerUnavailableBlocksSaleEntry(t *testing.T) {
	checkout := &fakeCheckoutService{}
	router := newContractRouter(checkout, fakeSaleGate{err: gptapplication.ErrSaleBreakerUnavailable}, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, newCreateRequest(`{"sku":"PLUS"}`, "breaker-unavailable-key"))
	if code := decodeOrderStatus(t, rec); code == 0 {
		t.Fatalf("create order must be rejected while breaker unavailable: %s", rec.Body.String())
	}
	if checkout.called {
		t.Fatal("checkout service must not be reached while breaker unavailable")
	}
}

type fakeCheckoutOrders struct {
	input gptcontract.CheckoutInput
	err   error
}

func (f *fakeCheckoutOrders) CreateRechargeOrder(in gptcontract.CheckoutInput) (*orderdomain.Order, error) {
	f.input = in
	return &orderdomain.Order{ID: 7001, OrderNo: "ORD-7001"}, f.err
}

func newCheckoutRouter(orders CheckoutOrderService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	handler := NewStorefrontHandler(nil, orders, nil, fakeSaleGate{}, nil, nil, "test-secret")
	router := gin.New()
	recharge := router.Group("/gpt-recharge")
	recharge.POST("/orders", handler.CreateOrder)
	return router
}

// 下单闸门三个核验哨兵：已订阅 / 状态未知回 HTTP 200 + status_code 400（全站约定），
// 核验不可用回**真实 HTTP 503**（唯一破例，让调用方与网关看出是依赖不可用），body 仍是统一结构。
func TestCheckoutMapsAccountGateErrors(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantHTTP int
		wantCode int
		wantMsg  string
	}{
		{"active subscription → 400", gptcontract.ErrAccountActiveSubscription, http.StatusOK, http.StatusBadRequest, "未到期"},
		{"status unknown → 400", gptcontract.ErrAccountStatusUnknown, http.StatusOK, http.StatusBadRequest, "无法确认"},
		{"unavailable → 真实 HTTP 503", gptcontract.ErrAccountCheckUnavailable, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "无法核验"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orders := &fakeCheckoutOrders{err: tc.err}
			router := newCheckoutRouter(orders)
			body := `{"sku":"PLUS","contact":"buyer@example.com","request_key":"req-gate-http","session_ref":"ref-1"}`
			req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			var out struct {
				StatusCode int    `json:"status_code"`
				Msg        string `json:"msg"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode: %v body=%s", err, rec.Body.String())
			}
			if rec.Code != tc.wantHTTP {
				t.Fatalf("HTTP status=%d, want %d (body=%s)", rec.Code, tc.wantHTTP, rec.Body.String())
			}
			if out.StatusCode != tc.wantCode {
				t.Fatalf("status_code=%d body=%s, want %d", out.StatusCode, rec.Body.String(), tc.wantCode)
			}
			if !strings.Contains(out.Msg, tc.wantMsg) {
				t.Fatalf("msg=%q, want contains %q", out.Msg, tc.wantMsg)
			}
		})
	}
}

// TestPlansExposesAvailableAndKeepsSoldOut 锁定目录契约：售罄套餐不从目录消失，available=0、
// saleable=false；在库套餐回真实计数；响应键只允许白名单，不带码体 / 批次 / 指纹。
func TestPlansExposesAvailableAndKeepsSoldOut(t *testing.T) {
	plans := &fakePlanCatalog{items: []PlanItem{
		{SKUID: 11, SKUCode: "PLUS", Name: "PLUS", Price: "100.00", Currency: "CNY", Saleable: true, Available: 2},
		{SKUID: 12, SKUCode: "PRO5", Name: "PRO5", Price: "500.00", Currency: "CNY", Saleable: false, Available: 0},
	}}
	router := newContractRouter(nil, fakeSaleGate{}, plans)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeContractBody(t, rec)
	raw, _ := data["plans"].([]any)
	if len(raw) != 2 {
		t.Fatalf("plans len=%d, want 2 (sold-out kept), body=%s", len(raw), rec.Body.String())
	}
	wantKeys := map[string]bool{
		"sku_id": true, "sku_code": true, "name": true, "price": true,
		"currency": true, "saleable": true, "available": true,
	}
	byCode := map[string]map[string]any{}
	for _, item := range raw {
		m := item.(map[string]any)
		for k := range m {
			if !wantKeys[k] {
				t.Fatalf("unexpected plan key %q, body=%s", k, rec.Body.String())
			}
		}
		byCode[m["sku_code"].(string)] = m
	}
	inStock := byCode["PLUS"]
	if got := inStock["available"].(float64); got != 2 || inStock["saleable"] != true {
		t.Fatalf("in-stock plan=%+v", inStock)
	}
	soldOut := byCode["PRO5"]
	if got := soldOut["available"].(float64); got != 0 || soldOut["saleable"] != false {
		t.Fatalf("sold-out plan=%+v", soldOut)
	}
	// 值里不得出现码体 / 批次 / 指纹相关串。
	for _, leak := range []string{"fingerprint", "batch", "secret", "ciphertext"} {
		if strings.Contains(strings.ToLower(rec.Body.String()), leak) {
			t.Fatalf("body leaks %q: %s", leak, rec.Body.String())
		}
	}
}

// TestPlansReadRouteIsRateLimited 目录匿名只读拉取挂只读限流：超规则第二次请求回 429。
func TestPlansReadRouteIsRateLimited(t *testing.T) {
	plans := &fakePlanCatalog{items: []PlanItem{
		{SKUID: 11, SKUCode: "PLUS", Name: "PLUS", Price: "100.00", Currency: "CNY", Saleable: true, Available: 1},
	}}
	gin.SetMode(gin.TestMode)
	handler := NewStorefrontHandler(nil, nil, nil, fakeSaleGate{}, plans, nil, "test-secret")
	router := gin.New()
	group := router.Group("/api/v1")
	readLimiter := middleware.RateLimitMiddleware(nil, middleware.RateLimitRule{WindowSeconds: 60, MaxRequests: 1}, middleware.KeyByIP)
	RegisterStorefrontRoutes(group, handler, nil, nil, nil, readLimiter, nil)

	first := httptest.NewRecorder()
	router.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/api/v1/gpt-recharge/plans", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first plans status=%d body=%s", first.Code, first.Body.String())
	}
	second := httptest.NewRecorder()
	router.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/api/v1/gpt-recharge/plans", nil))
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second plans status=%d, want 429, body=%s", second.Code, second.Body.String())
	}
}

// TestCheckoutMapsInsufficientStockToUnavailable 库存不足与参数无效分开报错：
// 事务回滚后传输层回 400 + 库存不足文案，不落成通用下单参数无效。
func TestCheckoutMapsInsufficientStockToUnavailable(t *testing.T) {
	orders := &fakeCheckoutOrders{err: orderapplication.ErrCardSecretInsufficient}
	router := newCheckoutRouter(orders)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, newCreateRequest(`{"sku":"PLUS","contact":"buyer@example.com","request_key":"req-stock-0"}`, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		StatusCode int    `json:"status_code"`
		Msg        string `json:"msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, rec.Body.String())
	}
	if out.StatusCode != http.StatusBadRequest {
		t.Fatalf("status_code=%d want 400, body=%s", out.StatusCode, rec.Body.String())
	}
	if !strings.Contains(out.Msg, "暂时无库存") {
		t.Fatalf("msg=%q, want stock unavailable text", out.Msg)
	}
}

// TestPayMapsReservedMissingToConflict 预留卡已失效时发起支付回 409 + 预留失效文案；
// 服务侧断言由支付用例盯外呼次数，这里只钉传输层业务码映射。
func TestPayMapsReservedMissingToConflict(t *testing.T) {
	payments := &fakeRechargePayments{startErr: paymentrechargeapp.ErrRechargeReservedMissing}
	resolver := &fakeOrderResolver{order: &orderdomain.Order{ID: 5001, OrderNo: "ORD-5001"}}
	router := newStorefrontRouter(payments, resolver, fakeSaleGate{})
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/ORD-5001/pay", nil)
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: testCookieValue(testBrowserRawA)})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		StatusCode int    `json:"status_code"`
		Msg        string `json:"msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, rec.Body.String())
	}
	if out.StatusCode != http.StatusConflict {
		t.Fatalf("status_code=%d want 409, body=%s", out.StatusCode, rec.Body.String())
	}
	if !strings.Contains(out.Msg, "预留库存已失效") {
		t.Fatalf("msg=%q, want reserved missing text", out.Msg)
	}
	if !payments.called {
		t.Fatal("reserved-missing rejection must still reach the payment service")
	}
}

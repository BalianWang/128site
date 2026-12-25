package gpthttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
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
	orderID   uint
	called    bool
	recheckID uint
	digest    string
}

func (f *fakeRechargePayments) StartRechargePayment(_ context.Context, orderID uint, browserDigest []byte) (paymentcontract.PaymentStart, error) {
	f.called = true
	f.orderID = orderID
	f.digest = string(browserDigest)
	return paymentcontract.PaymentStart{}, nil
}

func (f *fakeRechargePayments) RecheckRechargePayment(_ context.Context, paymentID uint) error {
	f.recheckID = paymentID
	return nil
}

func (f *fakeRechargePayments) RecheckRechargePaymentByOrder(_ context.Context, orderID uint) error {
	f.called = true
	f.orderID = orderID
	return nil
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
	handler := NewStorefrontHandler(nil, nil, payments, nil, nil, gate, nil, resolver, "test-secret")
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
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("recheck status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !payments.called || payments.orderID != 5001 {
		t.Fatalf("recheck orderID=%d called=%v", payments.orderID, payments.called)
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

func TestReviewCheckout(t *testing.T) {
	b, _ := json.Marshal(PlanItem{SKUID: 123})
	var r checkoutRequest
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
}

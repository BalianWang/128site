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
	req.AddCookie(&http.Cookie{Name: AccessCookieName, Value: "digest-A|1"})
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

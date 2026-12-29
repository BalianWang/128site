package integrationtest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	gpthttp "github.com/dujiao-next/internal/modules/gptrecharge/transport/http"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/testkit/memorysettings"
)

// swBrowserCookie 是格式合法的浏览器凭据（前缀 + 64 位小写十六进制），仅用于越过
// 访问主体校验，不构成任何凭据泄露面。
const swBrowserCookie = gptcontract.BrowserCookiePrefix + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// swSwitchStore 把内存 settings 适配成开售开关的窄端口，模拟生产 settings 行。
type swSwitchStore struct{ inner *memorysettings.Store }

func newSWSwitchStore() *swSwitchStore { return &swSwitchStore{inner: memorysettings.New()} }

func (s *swSwitchStore) GetByKey(key string) (jsonmap.JSON, error) {
	value, _, err := s.inner.GetByKey(key)
	return value, err
}

func (s *swSwitchStore) Mutate(key string, fn func(jsonmap.JSON, bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	return s.inner.Mutate(key, fn)
}

// swCheckoutStub / swPayStub / swPlansStub / swResolverStub 记录下游是否被触达：
// 停售时三入口都必须在闸门处被拦下，不得触达订单、支付与目录。
type swCheckoutStub struct{ createN int }

func (s *swCheckoutStub) CreateRechargeOrder(_ gptcontract.CheckoutInput) (*orderdomain.Order, error) {
	s.createN++
	return &orderdomain.Order{ID: 9001, OrderNo: "DJRGP-SW-9001"}, nil
}

type swPayStub struct{ startN int }

func (s *swPayStub) StartRechargePayment(_ context.Context, _ uint, _ []byte) (paymentcontract.PaymentStart, error) {
	s.startN++
	return paymentcontract.PaymentStart{PaymentID: 1}, nil
}

func (s *swPayStub) RecheckRechargePayment(_ context.Context, _ uint) error { return nil }

func (s *swPayStub) RecheckRechargePaymentByOrder(_ context.Context, _ uint, _ []byte) error {
	return nil
}

type swPlansStub struct{ plansN int }

func (s *swPlansStub) Plans(_ context.Context, _ string) ([]gpthttp.PlanItem, error) {
	s.plansN++
	return []gpthttp.PlanItem{
		{SKUID: 1, SKUCode: "plus", Name: "Plus", Price: "128", Currency: "CNY", Saleable: true},
		{SKUID: 2, SKUCode: "pro5", Name: "Pro100", Price: "658", Currency: "CNY", Saleable: true},
		{SKUID: 3, SKUCode: "pro20", Name: "Pro200", Price: "1088", Currency: "CNY", Saleable: true},
		{SKUID: 4, SKUCode: "pro50", Name: "Pro500", Price: "3088", Currency: "CNY", Saleable: true},
	}, nil
}

type swResolverStub struct{ resolveN int }

func (s *swResolverStub) GetAnyByOrderNo(string) (*orderdomain.Order, error) {
	s.resolveN++
	return &orderdomain.Order{ID: 9002, OrderNo: "DJRGP-SW-9002"}, nil
}

func (s *swResolverStub) GetAnyByID(uint) (*orderdomain.Order, error) {
	s.resolveN++
	return &orderdomain.Order{ID: 9002, OrderNo: "DJRGP-SW-9002"}, nil
}

// swCoordinator 可注入运行条件故障的协调器替身（队列 / 限流 / 心跳）。
type swCoordinator struct {
	queueEnabled bool
	limiterOK    bool
	aliveAt      time.Time
	aliveErr     error
}

func (c *swCoordinator) EnqueueSubmit(uint, int, time.Duration) error { return nil }
func (c *swCoordinator) EnqueueQuery(uint, int, time.Duration) error  { return nil }
func (c *swCoordinator) EnqueueReconcile() error                      { return nil }
func (c *swCoordinator) SubmissionAllowed() bool                      { return true }
func (c *swCoordinator) TakeMerchantSlot(context.Context, string) (bool, error) {
	return true, nil
}
func (c *swCoordinator) ReleaseMerchantSlot(context.Context) {}
func (c *swCoordinator) MarkAlive(context.Context) error {
	c.aliveAt = time.Now().UTC()
	return nil
}
func (c *swCoordinator) LastAlive(context.Context) (time.Time, error) { return c.aliveAt, c.aliveErr }
func (c *swCoordinator) QueueEnabled() bool                           { return c.queueEnabled }
func (c *swCoordinator) RateLimiterAvailable(context.Context) (bool, error) {
	return c.limiterOK, nil
}

// swBreakerGate 熔断闸门替身：返回固定错误（nil 表示未熔断）。
type swBreakerGate struct{ err error }

func (b swBreakerGate) Open(context.Context) error { return b.err }

// swRouter 构造只挂三入口的真实 gin 路由，闸门为真实 ReconcileService。
func swRouter(t *testing.T, gate gpthttp.SaleGate) (*gin.Engine, *swCheckoutStub, *swPayStub, *swPlansStub) {
	t.Helper()
	checkout := &swCheckoutStub{}
	pay := &swPayStub{}
	plans := &swPlansStub{}
	resolver := &swResolverStub{}
	handler := gpthttp.NewStorefrontHandler(nil, checkout, pay, gate, plans, resolver, "sw-test-csrf-secret")
	gin.SetMode(gin.TestMode)
	router := gin.New()
	recharge := router.Group("/gpt-recharge")
	recharge.GET("/plans", handler.Plans)
	recharge.POST("/orders", handler.CreateOrder)
	recharge.POST("/orders/:order_id/pay", handler.Pay)
	return router, checkout, pay, plans
}

// swCallPlans 请求目录并返回条目数与业务码。
func swCallPlans(t *testing.T, router *gin.Engine) (int, int) {
	t.Helper()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		StatusCode int `json:"status_code"`
		Data       struct {
			Plans []gpthttp.PlanItem `json:"plans"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return len(body.Data.Plans), body.StatusCode
}

// swCallCreateOrder 请求下单并返回业务码。
func swCallCreateOrder(t *testing.T, router *gin.Engine, key string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders",
		strings.NewReader(`{"sku":"plus","contact":"buyer@example.com","request_key":"`+key+`"}`))
	req.Header.Set("Content-Type", "application/json")
	// 带合法浏览器凭据：放行用例要越过访问主体校验，验证闸门放行后确实触达订单下游。
	req.AddCookie(&http.Cookie{Name: gptcontract.AccessCookieName, Value: swBrowserCookie})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var body struct {
		StatusCode int `json:"status_code"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return body.StatusCode
}

// swCallPay 请求发起支付并返回业务码。
func swCallPay(t *testing.T, router *gin.Engine) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/DJRGP-SW-9002/pay", nil)
	req.AddCookie(&http.Cookie{Name: gptcontract.AccessCookieName, Value: swBrowserCookie})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var body struct {
		StatusCode int `json:"status_code"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return body.StatusCode
}

// TestSaleSwitchDefaultsClosedOnAllEntrypoints 开售开关默认关闭：目录为空，下单与发起
// 支付被拒，且三入口都不触达下游（订单 / 支付 / 目录零调用）。
func TestSaleSwitchDefaultsClosedOnAllEntrypoints(t *testing.T) {
	store := newSWSwitchStore()
	switchGate := gptapplication.NewSaleSwitch(store, noopAlert{}, nil)
	coord := &swCoordinator{queueEnabled: true, limiterOK: true}
	require.NoError(t, coord.MarkAlive(context.Background()))
	reconcile := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		Store:          gptgormstore.New(nil, "sw-test-secret"),
		Coordinator:    coord,
		AuthCapability: readyAuthContract{},
		Breaker:        swBreakerGate{},
		SaleSwitch:     switchGate,
	})
	require.ErrorIs(t, reconcile.ReadyForSale(context.Background()), gptapplication.ErrSaleSwitchOff)

	router, checkout, pay, plans := swRouter(t, reconcile)
	n, code := swCallPlans(t, router)
	require.Zero(t, n, "默认关闭时目录必须为空")
	require.Zero(t, code)
	require.NotZero(t, swCallCreateOrder(t, router, "sw-default-off"))
	require.NotZero(t, swCallPay(t, router))

	require.Zero(t, checkout.createN, "停售不得创建订单")
	require.Zero(t, pay.startN, "停售不得发起支付")
	require.Zero(t, plans.plansN, "停售不得读取目录下游")
}

// TestSaleSwitchOpenedAllowsSaleAndClosingTakesEffectImmediately 显式开启且其余条件满足
// 才放行；关闭后下一次判定立即停售（不再是缓存态）。
func TestSaleSwitchOpenedAllowsSaleAndClosingTakesEffectImmediately(t *testing.T) {
	store := newSWSwitchStore()
	switchGate := gptapplication.NewSaleSwitch(store, noopAlert{}, nil)
	coord := &swCoordinator{queueEnabled: true, limiterOK: true}
	require.NoError(t, coord.MarkAlive(context.Background()))
	reconcile := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		Store:          gptgormstore.New(nil, "sw-test-secret"),
		Coordinator:    coord,
		AuthCapability: readyAuthContract{},
		Breaker:        swBreakerGate{},
		SaleSwitch:     switchGate,
	})

	view, err := switchGate.Set(7, true, "真付联调开售")
	require.NoError(t, err)
	require.True(t, view.Enabled)
	require.NoError(t, reconcile.ReadyForSale(context.Background()))

	router, checkout, _, plans := swRouter(t, reconcile)
	n, code := swCallPlans(t, router)
	require.Equal(t, 4, n, "开启后目录应返回四档套餐")
	require.Zero(t, code)
	require.Zero(t, swCallCreateOrder(t, router, "sw-open-1"), "开启后下单不得被闸门拒绝")
	require.NotZero(t, checkout.createN, "开启后下单应触达订单下游")
	require.Zero(t, swCallPay(t, router), "开启后发起支付不得被闸门拒绝")
	require.NotZero(t, plans.plansN)

	// 关闭立即生效：同一次运行内下一次判定即停售。
	_, err = switchGate.Set(7, false, "联调结束停售")
	require.NoError(t, err)
	require.ErrorIs(t, reconcile.ReadyForSale(context.Background()), gptapplication.ErrSaleSwitchOff)
	beforeCreate := checkout.createN
	require.NotZero(t, swCallCreateOrder(t, router, "sw-closed-1"))
	require.Equal(t, beforeCreate, checkout.createN, "关闭后不得再触达订单下游")
}

// TestSaleSwitchOnStillBlocksOnBreakerHeartbeatAndRedis 开关开启后，熔断打开 / 心跳过期 /
// 共享限流不可用各自仍必须停售三入口。
func TestSaleSwitchOnStillBlocksOnBreakerHeartbeatAndRedis(t *testing.T) {
	ctx := context.Background()
	build := func(t *testing.T, coord *swCoordinator, breaker gptcontract.BreakerGate) *gptapplication.ReconcileService {
		t.Helper()
		store := newSWSwitchStore()
		switchGate := gptapplication.NewSaleSwitch(store, noopAlert{}, nil)
		_, err := switchGate.Set(1, true, "开售")
		require.NoError(t, err)
		return gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			Store:          gptgormstore.New(nil, "sw-test-secret"),
			Coordinator:    coord,
			AuthCapability: readyAuthContract{},
			Breaker:        breaker,
			SaleSwitch:     switchGate,
		})
	}

	t.Run("breaker_open", func(t *testing.T) {
		coord := &swCoordinator{queueEnabled: true, limiterOK: true}
		require.NoError(t, coord.MarkAlive(ctx))
		reconcile := build(t, coord, swBreakerGate{err: gptapplication.ErrSaleBreakerOpen})
		require.ErrorIs(t, reconcile.ReadyForSale(ctx), gptapplication.ErrSaleBreakerOpen)
		router, checkout, pay, plans := swRouter(t, reconcile)
		n, _ := swCallPlans(t, router)
		require.Zero(t, n)
		require.NotZero(t, swCallCreateOrder(t, router, "sw-breaker-open"))
		require.NotZero(t, swCallPay(t, router))
		require.Zero(t, checkout.createN)
		require.Zero(t, pay.startN)
		require.Zero(t, plans.plansN)
	})

	t.Run("heartbeat_stale", func(t *testing.T) {
		coord := &swCoordinator{queueEnabled: true, limiterOK: true, aliveAt: time.Now().UTC().Add(-10 * time.Minute)}
		reconcile := build(t, coord, swBreakerGate{})
		require.ErrorIs(t, reconcile.ReadyForSale(ctx), gptapplication.ErrSaleStale)
	})

	t.Run("redis_unavailable", func(t *testing.T) {
		coord := &swCoordinator{queueEnabled: true, limiterOK: false}
		require.NoError(t, coord.MarkAlive(ctx))
		reconcile := build(t, coord, swBreakerGate{})
		require.ErrorIs(t, reconcile.ReadyForSale(ctx), gptapplication.ErrSaleNotReady)

		// Redis 读取直接失败（心跳不可读）同样停售。
		coord.aliveErr = errors.New("redis unavailable")
		require.ErrorIs(t, reconcile.ReadyForSale(ctx), gptapplication.ErrSaleNotReady)
	})
}

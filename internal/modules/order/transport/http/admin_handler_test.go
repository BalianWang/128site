package orderhttp

import (
	"net/http"
	"net/http/httptest"
	"testing"

	coupondomain "github.com/dujiao-next/internal/modules/coupon/domain"
	userdomain "github.com/dujiao-next/internal/modules/identity/user/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	promotiondomain "github.com/dujiao-next/internal/modules/promotion/domain"

	"github.com/gin-gonic/gin"
)

type adminOrderQueryStub struct {
	lastFilter OrderListFilter
	orders     []orderdomain.Order
	total      int64
}

func (s *adminOrderQueryStub) ListOrdersForAdmin(filter OrderListFilter) ([]orderdomain.Order, int64, error) {
	s.lastFilter = filter
	return s.orders, s.total, nil
}

func (s *adminOrderQueryStub) GetOrderForAdmin(uint) (*orderdomain.Order, error) {
	return nil, nil
}

func (s *adminOrderQueryStub) UpdateOrderStatus(uint, string) (*orderdomain.Order, error) {
	return nil, nil
}

type adminUserDirectoryStub struct{}

func (adminUserDirectoryStub) ListByIDs([]uint) ([]userdomain.User, error) { return nil, nil }
func (adminUserDirectoryStub) GetByID(uint) (*userdomain.User, error)      { return nil, nil }

type adminCouponLookupStub struct{}

func (adminCouponLookupStub) GetByID(uint) (*coupondomain.Coupon, error) { return nil, nil }

type adminPromotionLookupStub struct{}

func (adminPromotionLookupStub) GetByID(uint) (*promotiondomain.Promotion, error) {
	return nil, nil
}

type adminPaymentDirectoryStub struct{}

func (adminPaymentDirectoryStub) ListByOrderID(uint) ([]paymentdomain.Payment, error) {
	return nil, nil
}

type adminChannelDirectoryStub struct{}

func (adminChannelDirectoryStub) ListByIDs([]uint) ([]paymentdomain.PaymentChannel, error) {
	return nil, nil
}

type adminAccountingPolicyStub struct{}

func (adminAccountingPolicyStub) RefundReversesCost() bool { return false }

func newTestAdminHandler(t *testing.T) (*AdminHandler, *adminOrderQueryStub) {
	t.Helper()
	query := &adminOrderQueryStub{}
	handler := NewAdminHandler(
		query,
		adminUserDirectoryStub{},
		adminCouponLookupStub{},
		adminPromotionLookupStub{},
		adminPaymentDirectoryStub{},
		adminChannelDirectoryStub{},
		adminAccountingPolicyStub{},
	)
	return handler, query
}

func performAdminListRequest(t *testing.T, handler *AdminHandler, rawQuery string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(http.MethodGet, "/api/admin/orders?"+rawQuery, nil)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = req
	handler.AdminListOrders(ctx)
	return recorder
}

func TestAdminListOrdersPassesSKUAndPlanFilters(t *testing.T) {
	handler, query := newTestAdminHandler(t)

	recorder := performAdminListRequest(t, handler, "sku_code=MOCK001&plan_type=mock001")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if query.lastFilter.SKUCode != "MOCK001" {
		t.Fatalf("SKUCode = %q, want MOCK001", query.lastFilter.SKUCode)
	}
	if query.lastFilter.PlanType != "mock001" {
		t.Fatalf("PlanType = %q, want mock001", query.lastFilter.PlanType)
	}

	recorder = performAdminListRequest(t, handler, "plan_type=%20mock001%20")
	if recorder.Code != http.StatusOK {
		t.Fatalf("trimmed plan status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if query.lastFilter.PlanType != "mock001" {
		t.Fatalf("trimmed PlanType = %q, want mock001", query.lastFilter.PlanType)
	}
	if query.lastFilter.SKUCode != "" {
		t.Fatalf("SKUCode must stay empty when only plan_type provided, got %q", query.lastFilter.SKUCode)
	}

	recorder = performAdminListRequest(t, handler, "sku_code=PLUS")
	if recorder.Code != http.StatusOK {
		t.Fatalf("sku-only status = %d", recorder.Code)
	}
	if query.lastFilter.SKUCode != "PLUS" || query.lastFilter.PlanType != "" {
		t.Fatalf("unexpected filter sku=%q plan=%q", query.lastFilter.SKUCode, query.lastFilter.PlanType)
	}
}

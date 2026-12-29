package orderwiring

import (
	"fmt"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	ordertransport "github.com/dujiao-next/internal/modules/order/transport/http"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// TestOrderAdminQueryAdapterForwardsSKUAndPlanFilters 防止 bootstrap 适配层
// 在 transport.OrderListFilter -> ordercontract.ListFilter 时丢弃新增的
// sku_code/plan_type 字段（真实 HTTP 装配经 wiring.go 注入该适配器）。
func TestOrderAdminQueryAdapterForwardsSKUAndPlanFilters(t *testing.T) {
	dsn := fmt.Sprintf("file:adapter_sku_filter_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&orderdomain.Order{}, &orderdomain.OrderItem{}, &fulfillmentdomain.Fulfillment{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}

	now := time.Now().UTC()
	paidAt := now
	createOrder := func(no, sku string) {
		order := &orderdomain.Order{
			OrderNo:     no,
			Status:      constants.OrderStatusPaid,
			Currency:    "CNY",
			TotalAmount: money.FromDecimal(decimal.NewFromInt(100)),
			PaidAt:      &paidAt,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := db.Create(order).Error; err != nil {
			t.Fatalf("create order %s: %v", no, err)
		}
		item := &orderdomain.OrderItem{
			OrderID:         order.ID,
			TitleJSON:       jsonmap.JSON{"zh-CN": sku},
			SKUSnapshotJSON: jsonmap.JSON{"sku_code": sku},
			TotalPrice:      money.FromDecimal(decimal.NewFromInt(100)),
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := db.Create(item).Error; err != nil {
			t.Fatalf("create item %s: %v", no, err)
		}
	}
	createOrder("ADAPTER-REAL", "PLUS")
	createOrder("ADAPTER-MOCK", "MOCK001")

	svc := orderapp.NewOrderService(orderapp.OrderServiceOptions{
		OrderStore: ordergormstore.New(db, "test-guest-credential-secret-with-32-bytes"),
	})
	adapter := orderAdminQueryAdapter{orders: svc}

	// plan_type 经应用层映射后必须在适配层保留到仓储查询。
	orders, total, err := adapter.ListOrdersForAdmin(ordertransport.OrderListFilter{
		Page: 1, PageSize: 20, PlanType: "mock001",
	})
	if err != nil {
		t.Fatalf("ListOrdersForAdmin plan_type: %v", err)
	}
	if total != 1 || len(orders) != 1 || orders[0].OrderNo != "ADAPTER-MOCK" {
		t.Fatalf("plan_type mock001 want only ADAPTER-MOCK, total=%d orders=%+v", total, orders)
	}

	// 显式 sku_code 同样不能在适配层丢失。
	orders, total, err = adapter.ListOrdersForAdmin(ordertransport.OrderListFilter{
		Page: 1, PageSize: 20, SKUCode: "PLUS",
	})
	if err != nil {
		t.Fatalf("ListOrdersForAdmin sku_code: %v", err)
	}
	if total != 1 || len(orders) != 1 || orders[0].OrderNo != "ADAPTER-REAL" {
		t.Fatalf("sku_code PLUS want only ADAPTER-REAL, total=%d orders=%+v", total, orders)
	}

	// 无筛选时两单都在（管理列表默认不排除测试单）。
	orders, total, err = adapter.ListOrdersForAdmin(ordertransport.OrderListFilter{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListOrdersForAdmin no filter: %v", err)
	}
	if total != 2 || len(orders) != 2 {
		t.Fatalf("default list want 2 orders, total=%d len=%d", total, len(orders))
	}
}

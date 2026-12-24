package application_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/dujiao-next/internal/modules/fulfillment/application"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	fulfillmentgormstore "github.com/dujiao-next/internal/modules/fulfillment/infrastructure/gormstore"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"

	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func setupFulfillmentServiceTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:fulfillment_service_test_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&fulfillmentdomain.Fulfillment{},
		&cardsecretdomain.Secret{},
		&cardsecretdomain.Batch{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	gormdb.DB = db
	return db
}

func TestCreateAutoFulfillmentRespectsSKUBoundary(t *testing.T) {
	db := setupFulfillmentServiceTestDB(t)
	now := time.Now()

	order := &orderdomain.Order{
		OrderNo:                 "FULFILL-SKU-001",
		UserID:                  1,
		Status:                  constants.OrderStatusPaid,
		Currency:                "CNY",
		OriginalAmount:          money.FromDecimal(decimal.NewFromInt(10)),
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		TotalAmount:             money.FromDecimal(decimal.NewFromInt(10)),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(decimal.NewFromInt(10)),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	orderItem := &orderdomain.OrderItem{
		OrderID:         order.ID,
		ProductID:       100,
		SKUID:           1001,
		TitleJSON:       jsonmap.JSON{"zh-CN": "测试商品"},
		UnitPrice:       money.FromDecimal(decimal.NewFromInt(10)),
		Quantity:        1,
		TotalPrice:      money.FromDecimal(decimal.NewFromInt(10)),
		FulfillmentType: constants.FulfillmentTypeAuto,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(orderItem).Error; err != nil {
		t.Fatalf("create order item failed: %v", err)
	}

	secretTarget := &cardsecretdomain.Secret{
		ProductID: 100,
		SKUID:     1001,
		Secret:    "SECRET-SKU-1001",
		Status:    cardsecretdomain.StatusAvailable,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(secretTarget).Error; err != nil {
		t.Fatalf("create target secret failed: %v", err)
	}
	secretOther := &cardsecretdomain.Secret{
		ProductID: 100,
		SKUID:     1002,
		Secret:    "SECRET-SKU-1002",
		Status:    cardsecretdomain.StatusAvailable,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(secretOther).Error; err != nil {
		t.Fatalf("create other secret failed: %v", err)
	}

	svc := New(Options{
		OrderStore:       ordergormstore.New(db, "test-guest-credential-secret-with-32-bytes"),
		FulfillmentStore: fulfillmentgormstore.New(db),
	})

	result, err := svc.CreateAuto(order.ID)
	if err != nil {
		t.Fatalf("create auto fulfillment failed: %v", err)
	}
	if result == nil {
		t.Fatalf("fulfillment should not be nil")
	}
	if !strings.Contains(result.Payload, "SECRET-SKU-1001") {
		t.Fatalf("payload should contain target sku secret, got: %s", result.Payload)
	}
	if strings.Contains(result.Payload, "SECRET-SKU-1002") {
		t.Fatalf("payload should not contain other sku secret, got: %s", result.Payload)
	}

	var targetAfter cardsecretdomain.Secret
	if err := db.First(&targetAfter, secretTarget.ID).Error; err != nil {
		t.Fatalf("query target secret failed: %v", err)
	}
	if targetAfter.Status != cardsecretdomain.StatusUsed {
		t.Fatalf("target secret status want used got %s", targetAfter.Status)
	}

	var otherAfter cardsecretdomain.Secret
	if err := db.First(&otherAfter, secretOther.ID).Error; err != nil {
		t.Fatalf("query other secret failed: %v", err)
	}
	if otherAfter.Status != cardsecretdomain.StatusAvailable {
		t.Fatalf("other secret status should stay available got %s", otherAfter.Status)
	}

	var orderAfter orderdomain.Order
	if err := db.First(&orderAfter, order.ID).Error; err != nil {
		t.Fatalf("query order failed: %v", err)
	}
	if orderAfter.Status != constants.OrderStatusCompleted {
		t.Fatalf("order status want completed got %s", orderAfter.Status)
	}
}

// refundBeforeTxStore 在发货事务开始前把订单改成已全额退款，
// 模拟「事务外状态检查通过之后、发货事务之前退款先提交」的并发时序。
type refundBeforeTxStore struct {
	ordercontract.Store
	db      *gorm.DB
	orderID uint
}

func (s refundBeforeTxStore) WithinTransaction(fn func(ordercontract.Transaction) error) error {
	if err := s.db.Model(&orderdomain.Order{}).Where("id = ?", s.orderID).
		Update("status", constants.OrderStatusRefunded).Error; err != nil {
		return err
	}
	return s.Store.WithinTransaction(fn)
}

func TestFulfillmentRejectedWhenRefundCommitsBeforeDeliveryTransaction(t *testing.T) {
	for _, mode := range []string{"auto", "manual"} {
		t.Run(mode, func(t *testing.T) {
			db := setupFulfillmentServiceTestDB(t)
			now := time.Now()
			ten := money.FromDecimal(decimal.NewFromInt(10))
			order := &orderdomain.Order{
				OrderNo: "FULFILL-RACE-" + mode, UserID: 1, Status: constants.OrderStatusPaid, Currency: "CNY",
				OriginalAmount: ten, TotalAmount: ten, OnlinePaidAmount: ten, CreatedAt: now, UpdatedAt: now,
			}
			if err := db.Create(order).Error; err != nil {
				t.Fatalf("create order failed: %v", err)
			}
			if err := db.Create(&orderdomain.OrderItem{
				OrderID: order.ID, ProductID: 100, SKUID: 1001, TitleJSON: jsonmap.JSON{"zh-CN": "测试商品"},
				UnitPrice: ten, Quantity: 1, TotalPrice: ten, FulfillmentType: mode, CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				t.Fatalf("create order item failed: %v", err)
			}
			secret := &cardsecretdomain.Secret{
				ProductID: 100, SKUID: 1001, Secret: "SECRET-RACE", Status: cardsecretdomain.StatusAvailable,
				CreatedAt: now, UpdatedAt: now,
			}
			if err := db.Create(secret).Error; err != nil {
				t.Fatalf("create secret failed: %v", err)
			}

			svc := New(Options{
				OrderStore: refundBeforeTxStore{
					Store: ordergormstore.New(db, "test-guest-credential-secret-with-32-bytes"), db: db, orderID: order.ID,
				},
				FulfillmentStore: fulfillmentgormstore.New(db),
			})

			var err error
			if mode == "auto" {
				_, err = svc.CreateAuto(order.ID)
			} else {
				_, err = svc.CreateManual(CreateManualInput{OrderID: order.ID, AdminID: 1, Payload: "manual content"})
			}
			if !errors.Is(err, ErrOrderStatusInvalid) {
				t.Fatalf("want ErrOrderStatusInvalid, got %v", err)
			}

			var after orderdomain.Order
			if err := db.First(&after, order.ID).Error; err != nil {
				t.Fatalf("query order failed: %v", err)
			}
			if after.Status != constants.OrderStatusRefunded {
				t.Fatalf("order status want refunded got %s", after.Status)
			}
			var count int64
			if err := db.Model(&fulfillmentdomain.Fulfillment{}).Where("order_id = ?", order.ID).Count(&count).Error; err != nil {
				t.Fatalf("count fulfillments failed: %v", err)
			}
			if count != 0 {
				t.Fatalf("expected no fulfillment, got %d", count)
			}
			var secretAfter cardsecretdomain.Secret
			if err := db.First(&secretAfter, secret.ID).Error; err != nil {
				t.Fatalf("query secret failed: %v", err)
			}
			if secretAfter.Status != cardsecretdomain.StatusAvailable {
				t.Fatalf("secret status want available got %s", secretAfter.Status)
			}
		})
	}
}

// TestRechargeOrderRejectedByGenericFulfillment 充值专用订单不得经过通用人工 /
// 自动交付路径：拒绝零交付、卡不变、父单不变；落账只走 gpt 专用结算事务。
func TestRechargeOrderRejectedByGenericFulfillment(t *testing.T) {
	db := setupFulfillmentServiceTestDB(t)
	now := time.Now()
	ten := money.FromDecimal(decimal.NewFromInt(100))

	parent := &orderdomain.Order{
		OrderNo: "RECHARGE-P", UserID: 1, Status: constants.OrderStatusPaid, Currency: "CNY",
		OriginalAmount: ten, TotalAmount: ten, OnlinePaidAmount: ten,
		BizType: constants.FulfillmentTypeGPTRecharge, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(parent).Error; err != nil {
		t.Fatalf("create parent order failed: %v", err)
	}
	child := &orderdomain.Order{
		OrderNo: "RECHARGE-C", ParentID: &parent.ID, UserID: 1, Status: constants.OrderStatusPaid, Currency: "CNY",
		OriginalAmount: ten, TotalAmount: ten, OnlinePaidAmount: ten,
		BizType: constants.FulfillmentTypeGPTRecharge, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(child).Error; err != nil {
		t.Fatalf("create child order failed: %v", err)
	}
	if err := db.Create(&orderdomain.OrderItem{
		OrderID: child.ID, ProductID: 100, SKUID: 1001, TitleJSON: jsonmap.JSON{"zh-CN": "PLUS"},
		UnitPrice: ten, Quantity: 1, TotalPrice: ten, FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create order item failed: %v", err)
	}
	card := &cardsecretdomain.Secret{
		ProductID: 100, SKUID: 1001, Secret: "RECHARGE-SECRET", Status: cardsecretdomain.StatusReserved,
		OrderID: &child.ID, Purpose: cardsecretdomain.PurposeRecharge, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(card).Error; err != nil {
		t.Fatalf("create secret failed: %v", err)
	}

	// fulfilling 子单同样走专用订单，普通人工 / 自动发货必须被拦截。
	childFulfilling := &orderdomain.Order{
		OrderNo: "RECHARGE-C-F", ParentID: &parent.ID, UserID: 1, Status: constants.OrderStatusFulfilling, Currency: "CNY",
		OriginalAmount: ten, TotalAmount: ten, OnlinePaidAmount: ten,
		BizType: constants.FulfillmentTypeGPTRecharge, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(childFulfilling).Error; err != nil {
		t.Fatalf("create fulfilling child order failed: %v", err)
	}
	if err := db.Create(&orderdomain.OrderItem{
		OrderID: childFulfilling.ID, ProductID: 100, SKUID: 1002, TitleJSON: jsonmap.JSON{"zh-CN": "PLUS"},
		UnitPrice: ten, Quantity: 1, TotalPrice: ten, FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create fulfilling child order item failed: %v", err)
	}
	cardFulfilling := &cardsecretdomain.Secret{
		ProductID: 100, SKUID: 1002, Secret: "RECHARGE-SECRET-F", Status: cardsecretdomain.StatusReserved,
		OrderID: &childFulfilling.ID, Purpose: cardsecretdomain.PurposeRecharge, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(cardFulfilling).Error; err != nil {
		t.Fatalf("create fulfilling child secret failed: %v", err)
	}

	svc := New(Options{
		OrderStore:       ordergormstore.New(db, "test-guest-credential-secret-with-32-bytes"),
		FulfillmentStore: fulfillmentgormstore.New(db),
	})

	// paid 子单：人工发货必须失败。
	if _, err := svc.CreateManual(CreateManualInput{OrderID: child.ID, AdminID: 1, Payload: "manual content"}); !errors.Is(err, ErrOrderStatusInvalid) {
		t.Fatalf("manual fulfill want ErrOrderStatusInvalid, got %v", err)
	}
	// paid 子单：自动发货同样必须失败。
	if _, err := svc.CreateAuto(child.ID); !errors.Is(err, ErrOrderStatusInvalid) {
		t.Fatalf("auto fulfill on paid child want ErrOrderStatusInvalid, got %v", err)
	}
	// fulfilling 子单：人工发货必须失败。
	if _, err := svc.CreateManual(CreateManualInput{OrderID: childFulfilling.ID, AdminID: 1, Payload: "manual content"}); !errors.Is(err, ErrOrderStatusInvalid) {
		t.Fatalf("manual fulfill on fulfilling child want ErrOrderStatusInvalid, got %v", err)
	}
	// fulfilling 子单：自动发货同样必须失败。
	if _, err := svc.CreateAuto(childFulfilling.ID); !errors.Is(err, ErrOrderStatusInvalid) {
		t.Fatalf("auto fulfill on fulfilling child want ErrOrderStatusInvalid, got %v", err)
	}

	for _, pair := range []struct {
		child *orderdomain.Order
		card  *cardsecretdomain.Secret
	}{{child, card}, {childFulfilling, cardFulfilling}} {
		var fulfillmentCount int64
		if err := db.Model(&fulfillmentdomain.Fulfillment{}).Where("order_id = ?", pair.child.ID).Count(&fulfillmentCount).Error; err != nil {
			t.Fatalf("count fulfillments failed: %v", err)
		}
		if fulfillmentCount != 0 {
			t.Fatalf("expected no fulfillment for order %d, got %d", pair.child.ID, fulfillmentCount)
		}
		var cardAfter cardsecretdomain.Secret
		if err := db.First(&cardAfter, pair.card.ID).Error; err != nil {
			t.Fatalf("query secret failed: %v", err)
		}
		if cardAfter.Status != cardsecretdomain.StatusReserved {
			t.Fatalf("card status want reserved got %s", cardAfter.Status)
		}
		var childAfter orderdomain.Order
		if err := db.First(&childAfter, pair.child.ID).Error; err != nil {
			t.Fatalf("query child failed: %v", err)
		}
		if childAfter.Status != pair.child.Status {
			t.Fatalf("child status mutated: want %s got %s", pair.child.Status, childAfter.Status)
		}
	}
	var parentAfter orderdomain.Order
	if err := db.First(&parentAfter, parent.ID).Error; err != nil {
		t.Fatalf("query parent failed: %v", err)
	}
	if parentAfter.Status != constants.OrderStatusPaid {
		t.Fatalf("parent status want paid got %s", parentAfter.Status)
	}
}

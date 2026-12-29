package integrationtest

import (
	"errors"
	"strconv"
	"testing"

	productwrite "github.com/dujiao-next/internal/modules/catalog/product/application/write"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"

	categorydomain "github.com/dujiao-next/internal/modules/catalog/category/domain"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func TestProductServiceUpdateKeepsMappedProductFulfillmentUpstream(t *testing.T) {
	svc, db := newProductServiceForTest(t)

	category := categorydomain.Category{
		Slug:     "mapped-category",
		NameJSON: jsonmap.JSON{"zh-CN": "mapped-category"},
	}
	if err := db.Create(&category).Error; err != nil {
		t.Fatalf("create category failed: %v", err)
	}

	product := productdomain.Product{
		CategoryID:       category.ID,
		Slug:             "mapped-product",
		TitleJSON:        jsonmap.JSON{"zh-CN": "mapped-product"},
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(10)),
		PurchaseType:     constants.ProductPurchaseMember,
		FulfillmentType:  constants.FulfillmentTypeUpstream,
		ManualStockTotal: 0,
		IsMapped:         true,
		IsActive:         true,
	}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create mapped product failed: %v", err)
	}

	sku := productdomain.ProductSKU{
		ProductID:      product.ID,
		SKUCode:        productdomain.DefaultSKUCode,
		SpecValuesJSON: jsonmap.JSON{},
		PriceAmount:    money.FromDecimal(decimal.NewFromInt(10)),
		IsActive:       true,
	}
	if err := db.Create(&sku).Error; err != nil {
		t.Fatalf("create mapped product sku failed: %v", err)
	}

	updated, err := svc.Write.Update(strconv.FormatUint(uint64(product.ID), 10), productwrite.CreateProductInput{
		CategoryID:      category.ID,
		Slug:            "mapped-product-updated",
		TitleJSON:       map[string]interface{}{"zh-CN": "mapped-product-updated"},
		PriceAmount:     decimal.NewFromInt(20),
		PurchaseType:    constants.ProductPurchaseMember,
		FulfillmentType: constants.FulfillmentTypeAuto,
		ManualStockTotal: func() *int {
			value := 0
			return &value
		}(),
		IsActive: func() *bool {
			value := true
			return &value
		}(),
	})
	if err != nil {
		t.Fatalf("update mapped product failed: %v", err)
	}
	if updated.FulfillmentType != constants.FulfillmentTypeUpstream {
		t.Fatalf("expected mapped product fulfillment type to remain upstream, got %s", updated.FulfillmentType)
	}

	reloaded, err := svc.Read.GetAdminByID(strconv.FormatUint(uint64(product.ID), 10))
	if err != nil {
		t.Fatalf("reload mapped product failed: %v", err)
	}
	if reloaded.FulfillmentType != constants.FulfillmentTypeUpstream {
		t.Fatalf("expected persisted fulfillment type upstream, got %s", reloaded.FulfillmentType)
	}
}

func TestProductServiceUpdateFiltersUnavailablePaymentChannels(t *testing.T) {
	svc, db := newProductServiceForTest(t)

	category := categorydomain.Category{
		Slug:     "payment-channel-update-category",
		NameJSON: jsonmap.JSON{"zh-CN": "payment-channel-update-category"},
	}
	if err := db.Create(&category).Error; err != nil {
		t.Fatalf("create category failed: %v", err)
	}

	deletedChannel := createProductTestPaymentChannel(t, db, "Deleted", true, true)
	product := productdomain.Product{
		CategoryID:        category.ID,
		Slug:              "payment-channel-update",
		TitleJSON:         jsonmap.JSON{"zh-CN": "payment-channel-update"},
		PriceAmount:       money.FromDecimal(decimal.NewFromInt(10)),
		PurchaseType:      constants.ProductPurchaseMember,
		FulfillmentType:   constants.FulfillmentTypeAuto,
		PaymentChannelIDs: productdomain.EncodePaymentChannelIDs([]uint{deletedChannel.ID}),
		IsActive:          true,
	}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create product failed: %v", err)
	}

	updated, err := svc.Write.Update(strconv.FormatUint(uint64(product.ID), 10), productwrite.CreateProductInput{
		CategoryID:        category.ID,
		Slug:              product.Slug,
		TitleJSON:         map[string]interface{}{"zh-CN": "payment-channel-update"},
		PriceAmount:       decimal.NewFromInt(10),
		PurchaseType:      constants.ProductPurchaseMember,
		FulfillmentType:   constants.FulfillmentTypeAuto,
		PaymentChannelIDs: []uint{deletedChannel.ID},
		IsActive: func() *bool {
			value := true
			return &value
		}(),
	})
	if err != nil {
		t.Fatalf("update product failed: %v", err)
	}
	if got := productdomain.DecodePaymentChannelIDs(updated.PaymentChannelIDs); len(got) != 0 {
		t.Fatalf("expected stale-only payment channels to be cleared, got %v", got)
	}
}

func TestProductServiceUpdateRejectsInvalidPurchaseLimits(t *testing.T) {
	svc, db := newProductServiceForTest(t)

	cat := categorydomain.Category{Slug: "test-purchase-limit-update", NameJSON: jsonmap.JSON{"zh-CN": "test"}}
	if err := db.Create(&cat).Error; err != nil {
		t.Fatalf("create category: %v", err)
	}

	intPtr := func(v int) *int { return &v }

	created, err := svc.Write.Create(productwrite.CreateProductInput{
		CategoryID:          cat.ID,
		Slug:                "valid-limit-product",
		TitleJSON:           map[string]interface{}{"zh-CN": "valid"},
		PriceAmount:         decimal.NewFromInt(10),
		PurchaseType:        constants.ProductPurchaseMember,
		FulfillmentType:     constants.FulfillmentTypeManual,
		ManualStockTotal:    intPtr(1),
		MinPurchaseQuantity: intPtr(2),
		MaxPurchaseQuantity: intPtr(5),
	})
	if err != nil {
		t.Fatalf("create product failed: %v", err)
	}

	_, err = svc.Write.Update(strconv.FormatUint(uint64(created.ID), 10), productwrite.CreateProductInput{
		CategoryID:          cat.ID,
		Slug:                "valid-limit-product",
		TitleJSON:           map[string]interface{}{"zh-CN": "valid"},
		PriceAmount:         decimal.NewFromInt(10),
		PurchaseType:        constants.ProductPurchaseMember,
		FulfillmentType:     constants.FulfillmentTypeManual,
		ManualStockTotal:    intPtr(1),
		MaxPurchaseQuantity: intPtr(1), // 已存在 min=2，新设 max=1 应触发校验
	})
	if !errors.Is(err, productcontract.ErrProductPurchaseLimitInvalid) {
		t.Fatalf("expected productcontract.ErrProductPurchaseLimitInvalid on update, got %v", err)
	}
}

func testRechargeSKUInput(id uint, code string, price, cost float64, active bool) productwrite.ProductSKUInput {
	return productwrite.ProductSKUInput{
		ID:              id,
		SKUCode:         code,
		PriceAmount:     decimal.NewFromFloat(price),
		CostPriceAmount: decimal.NewFromFloat(cost),
		IsActive:        boolPtr(active),
		SortOrder:       1,
	}
}

func reloadProductSKUByCode(t *testing.T, db *gorm.DB, productID uint, code string) productdomain.ProductSKU {
	t.Helper()
	var sku productdomain.ProductSKU
	if err := db.First(&sku, "product_id = ? AND sku_code = ?", productID, code).Error; err != nil {
		t.Fatalf("load sku %s failed: %v", code, err)
	}
	return sku
}

// 新建充值商品时禁止携带内部测试编码 MOCK001；后台只能在已存在的充值商品上维护它。
func TestRechargeCreateRejectsInternalTestSKU(t *testing.T) {
	svc, db := newProductServiceForTest(t)
	category := categorydomain.Category{
		Slug:     "recharge-mock-create",
		NameJSON: jsonmap.JSON{"zh-CN": "recharge-mock-create"},
	}
	if err := db.Create(&category).Error; err != nil {
		t.Fatalf("create category: %v", err)
	}

	_, err := svc.Write.Create(productwrite.CreateProductInput{
		CategoryID:      category.ID,
		Slug:            "recharge-mock-create-product",
		TitleJSON:       map[string]interface{}{"zh-CN": "recharge-mock-create-product"},
		PriceAmount:     decimal.RequireFromString("0.01"),
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        boolPtr(true),
		SKUs: []productwrite.ProductSKUInput{
			testRechargeSKUInput(0, "PLUS", 199, 100, true),
			testRechargeSKUInput(0, gptcontract.TestSKUCode, 0.01, 0.01, true),
		},
	})
	if err != productcontract.ErrProductSKUInvalid {
		t.Fatalf("create with MOCK001 must be rejected, got %v", err)
	}
}

// 已存在的充值商品可以显式新增/保留 MOCK001；但规范价与成本价只聚合真实活跃档，
// 保存其它真实档价格时 MOCK001 完整保留，且 0.01 不会写入商品规范价。
func TestRechargeUpdateKeepsTestSKUButCanonicalPriceStaysReal(t *testing.T) {
	svc, db := newProductServiceForTest(t)
	product := createRechargeTestProduct(t, db, "recharge-mock-update", "PLUS")

	plus := reloadProductSKUByCode(t, db, product.ID, "PLUS")

	// 首次编辑：真实档改价 199/成本 100，并显式新增 MOCK001（0.01/成本 0.01）。
	updated, err := svc.Write.Update(strconv.FormatUint(uint64(product.ID), 10), productwrite.CreateProductInput{
		CategoryID:      product.CategoryID,
		Slug:            product.Slug,
		TitleJSON:       map[string]interface{}{"zh-CN": product.Slug},
		PriceAmount:     decimal.RequireFromString("0.01"), // 旧表单可能仍带测试价；聚合结果应覆盖。
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        boolPtr(true),
		SKUs: []productwrite.ProductSKUInput{
			testRechargeSKUInput(plus.ID, "PLUS", 199, 100, true),
			testRechargeSKUInput(0, gptcontract.TestSKUCode, 0.01, 0.01, true),
		},
	})
	if err != nil {
		t.Fatalf("add MOCK001 to existing recharge product failed: %v", err)
	}
	if !updated.PriceAmount.Decimal.Equal(decimal.RequireFromString("199.00")) {
		t.Fatalf("canonical price must be real min 199.00, got %s", updated.PriceAmount.String())
	}
	if !updated.CostPriceAmount.Decimal.Equal(decimal.RequireFromString("100.00")) {
		t.Fatalf("canonical cost must be real min 100.00, got %s", updated.CostPriceAmount.String())
	}
	mock := reloadProductSKUByCode(t, db, product.ID, gptcontract.TestSKUCode)
	if mock.PriceAmount.Decimal.Equal(decimal.Zero) || !mock.IsActive {
		t.Fatalf("MOCK001 row must be persisted active with its own price: %+v", mock)
	}

	// 第二次编辑：只改 PLUS 价格（299），MOCK001 按原 ID/价格/启用状态完整保留。
	plus = reloadProductSKUByCode(t, db, product.ID, "PLUS")
	updated, err = svc.Write.Update(strconv.FormatUint(uint64(product.ID), 10), productwrite.CreateProductInput{
		CategoryID:      product.CategoryID,
		Slug:            product.Slug,
		TitleJSON:       map[string]interface{}{"zh-CN": product.Slug},
		PriceAmount:     decimal.RequireFromString("299"),
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        boolPtr(true),
		SKUs: []productwrite.ProductSKUInput{
			testRechargeSKUInput(plus.ID, "PLUS", 299, 120, true),
			testRechargeSKUInput(mock.ID, gptcontract.TestSKUCode, 0.01, 0.01, true),
		},
	})
	if err != nil {
		t.Fatalf("second update failed: %v", err)
	}
	if !updated.PriceAmount.Decimal.Equal(decimal.RequireFromString("299.00")) {
		t.Fatalf("canonical price after PLUS change must be 299.00, got %s", updated.PriceAmount.String())
	}
	reloadMock := reloadProductSKUByCode(t, db, product.ID, gptcontract.TestSKUCode)
	if reloadMock.ID != mock.ID || !reloadMock.PriceAmount.Decimal.Equal(decimal.RequireFromString("0.01")) || !reloadMock.IsActive {
		t.Fatalf("MOCK001 must be fully preserved on full save, got %+v (want id=%d)", reloadMock, mock.ID)
	}

	// 后台详情仍能看到全部规格（含 MOCK001），不能在写入侧误删。
	admin, err := svc.Read.GetAdminByID(strconv.FormatUint(uint64(product.ID), 10))
	if err != nil {
		t.Fatalf("admin detail failed: %v", err)
	}
	if len(admin.SKUs) != 2 {
		t.Fatalf("admin save must keep both SKUs, got %d: %+v", len(admin.SKUs), admin.SKUs)
	}
}

// 停用唯一真实档、仅保留 MOCK001 活跃时：没有可见活跃 SKU，规范价保留上一次真实价，
// 不被 0.01 覆盖；公开读模型也不再返回该 SKU。
func TestRechargeDisabledRealSKUDoesNotAggregateOrOverrideCanonical(t *testing.T) {
	svc, db := newProductServiceForTest(t)
	product := createRechargeTestProduct(t, db, "recharge-mock-disabled", "PLUS")
	plus := reloadProductSKUByCode(t, db, product.ID, "PLUS")
	mockInputID := uint(0)

	updated, err := svc.Write.Update(strconv.FormatUint(uint64(product.ID), 10), productwrite.CreateProductInput{
		CategoryID:      product.CategoryID,
		Slug:            product.Slug,
		TitleJSON:       map[string]interface{}{"zh-CN": product.Slug},
		PriceAmount:     decimal.RequireFromString("199"),
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        boolPtr(true),
		SKUs: []productwrite.ProductSKUInput{
			testRechargeSKUInput(plus.ID, "PLUS", 199, 100, true),
			testRechargeSKUInput(0, gptcontract.TestSKUCode, 0.01, 0.01, true),
		},
	})
	if err != nil {
		t.Fatalf("seed update failed: %v", err)
	}
	mock := reloadProductSKUByCode(t, db, product.ID, gptcontract.TestSKUCode)
	mockInputID = mock.ID

	// 停用 PLUS；请求顶层价故意传 0.01，模拟旧表单/异常输入。
	updated, err = svc.Write.Update(strconv.FormatUint(uint64(product.ID), 10), productwrite.CreateProductInput{
		CategoryID:      product.CategoryID,
		Slug:            product.Slug,
		TitleJSON:       map[string]interface{}{"zh-CN": product.Slug},
		PriceAmount:     decimal.RequireFromString("0.01"),
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        boolPtr(true),
		SKUs: []productwrite.ProductSKUInput{
			testRechargeSKUInput(plus.ID, "PLUS", 199, 100, false),
			testRechargeSKUInput(mockInputID, gptcontract.TestSKUCode, 0.01, 0.01, true),
		},
	})
	if err != nil {
		t.Fatalf("disable real SKU update failed: %v", err)
	}
	if !updated.PriceAmount.Decimal.Equal(decimal.RequireFromString("199.00")) {
		t.Fatalf("canonical price must be preserved when no visible active SKU, got %s", updated.PriceAmount.String())
	}
	if !updated.CostPriceAmount.Decimal.Equal(decimal.RequireFromString("100.00")) {
		t.Fatalf("canonical cost must be preserved when only internal MOCK001 remains active, got %s", updated.CostPriceAmount.String())
	}

	// 公开列表/详情的活跃 SKU 预载都不含 MOCK001 或停用的 PLUS。
	list, total, err := svc.Read.ListPublic("", "", 1, 20)
	if err != nil {
		t.Fatalf("public list failed: %v", err)
	}
	if total != 1 || len(list) != 1 {
		t.Fatalf("expected one public product, total=%d len=%d", total, len(list))
	}
	if len(list[0].SKUs) != 0 {
		t.Fatalf("public list must not expose test/disabled SKUs, got %+v", list[0].SKUs)
	}
	detail, err := svc.Read.GetPublicBySlug(product.Slug)
	if err != nil {
		t.Fatalf("public detail failed: %v", err)
	}
	if len(detail.SKUs) != 0 {
		t.Fatalf("public detail must not expose test/disabled SKUs, got %+v", detail.SKUs)
	}
}

// 搜索 MOCK001 不得命中充值商品；按真实 SKU 编码搜索仍然命中。
func TestRechargeSearchExcludesTestSKUButMatchesRealSKU(t *testing.T) {
	svc, db := newProductServiceForTest(t)
	product := createRechargeTestProduct(t, db, "recharge-search-mock", "PLUS")
	plus := reloadProductSKUByCode(t, db, product.ID, "PLUS")
	if _, err := svc.Write.Update(strconv.FormatUint(uint64(product.ID), 10), productwrite.CreateProductInput{
		CategoryID:      product.CategoryID,
		Slug:            product.Slug,
		TitleJSON:       map[string]interface{}{"zh-CN": product.Slug},
		PriceAmount:     decimal.NewFromInt(199),
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        boolPtr(true),
		SKUs: []productwrite.ProductSKUInput{
			testRechargeSKUInput(plus.ID, "PLUS", 199, 100, true),
			testRechargeSKUInput(0, gptcontract.TestSKUCode, 0.01, 0.01, true),
		},
	}); err != nil {
		t.Fatalf("seed mock sku failed: %v", err)
	}

	mockRows, mockTotal, err := svc.Read.ListPublic("", gptcontract.TestSKUCode, 1, 20)
	if err != nil {
		t.Fatalf("search MOCK001 failed: %v", err)
	}
	if mockTotal != 0 || len(mockRows) != 0 {
		t.Fatalf("search by internal test code must return no product, total=%d rows=%d", mockTotal, len(mockRows))
	}

	realRows, realTotal, err := svc.Read.ListPublic("", "PLUS", 1, 20)
	if err != nil {
		t.Fatalf("search PLUS failed: %v", err)
	}
	if realTotal != 1 || len(realRows) != 1 || realRows[0].ID != product.ID {
		t.Fatalf("search by real SKU must still match, total=%d rows=%+v", realTotal, realRows)
	}
}

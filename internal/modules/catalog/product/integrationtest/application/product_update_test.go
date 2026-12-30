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

	// 真实档全部停用、仅剩内部 MOCK001 活跃时，该商品存在未删除 SKU 行却没有公开可见
	// SKU，按设计 §4.6 整体不可见：公开列表为空、slug 详情返回 not-found（404 口径）。
	list, total, err := svc.Read.ListPublic("", "", 1, 20)
	if err != nil {
		t.Fatalf("public list failed: %v", err)
	}
	if total != 0 || len(list) != 0 {
		t.Fatalf("expected no publicly sellable product when only test SKU is active, total=%d len=%d", total, len(list))
	}
	detail, err := svc.Read.GetPublicBySlug(product.Slug)
	if !errors.Is(err, productcontract.ErrNotFound) {
		t.Fatalf("expected not-found for hidden product, got detail=%+v err=%v", detail, err)
	}
	if detail != nil && len(detail.SKUs) != 0 {
		t.Fatalf("hidden product must not expose SKUs, got %+v", detail.SKUs)
	}

	// 后台管理列表仍应能看到该商品（仅公开读过滤，不影响运营编辑与在途保护）。
	adminList, adminTotal, err := svc.Read.ListAdmin("", "", "", "", nil, nil, 0, 1, 20)
	if err != nil {
		t.Fatalf("admin list failed: %v", err)
	}
	if adminTotal != 1 || len(adminList) != 1 || adminList[0].ID != product.ID {
		t.Fatalf("admin list must still contain the product, total=%d len=%d", adminTotal, len(adminList))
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

// visibilitySeed 描述一个公开可见性矩阵中的商品。
type visibilitySeed struct {
	slug        string
	withReal    bool
	realActive  bool
	withMock    bool
	mockActive  bool
	withAnyRows bool // false = legacy：不创建任何 SKU 行
}

func seedVisibilityProduct(t *testing.T, db *gorm.DB, seed visibilitySeed) productdomain.Product {
	t.Helper()
	category := categorydomain.Category{
		Slug:     seed.slug + "-cat",
		NameJSON: jsonmap.JSON{"zh-CN": seed.slug + "分类"},
		IsActive: true,
	}
	if err := db.Create(&category).Error; err != nil {
		t.Fatalf("create category: %v", err)
	}
	product := productdomain.Product{
		CategoryID:      category.ID,
		Slug:            seed.slug,
		TitleJSON:       jsonmap.JSON{"zh-CN": seed.slug + "独特标题词"},
		PriceAmount:     money.FromDecimal(decimal.RequireFromString("199.00")),
		CostPriceAmount: money.FromDecimal(decimal.RequireFromString("100.00")),
		PurchaseType:    constants.ProductPurchaseGuest,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
	}
	if err := db.Create(&product).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}

	createSKU := func(code string, price float64, active bool) {
		sku := productdomain.ProductSKU{
			ProductID:       product.ID,
			SKUCode:         code,
			PriceAmount:     money.FromDecimal(decimal.NewFromFloat(price)),
			CostPriceAmount: money.FromDecimal(decimal.NewFromFloat(price * 0.5)),
			IsActive:        active,
			SortOrder:       1,
		}
		if err := db.Create(&sku).Error; err != nil {
			t.Fatalf("create sku %s: %v", code, err)
		}
		// is_active 带 default:true，GORM 会忽略 false 零值，停用必须显式更新。
		if !active {
			if err := db.Model(&productdomain.ProductSKU{}).
				Where("id = ?", sku.ID).
				Update("is_active", false).Error; err != nil {
				t.Fatalf("deactivate sku %s: %v", code, err)
			}
		}
	}

	if seed.withAnyRows {
		if seed.withReal {
			createSKU("PLUS", 199, seed.realActive)
		}
		if seed.withMock {
			createSKU(gptcontract.TestSKUCode, 0.01, seed.mockActive)
		}
	}
	return product
}

func listPublicIDs(t *testing.T, svc interface {
	ListPublic(categoryID, search string, page, pageSize int) ([]productdomain.Product, int64, error)
}, search string) []uint {
	t.Helper()
	products, total, err := svc.ListPublic("", search, 1, 50)
	if err != nil {
		t.Fatalf("public list search=%q failed: %v", search, err)
	}
	if int64(len(products)) != total {
		t.Fatalf("total %d != len %d", total, len(products))
	}
	ids := make([]uint, 0, len(products))
	for _, p := range products {
		ids = append(ids, p.ID)
	}
	return ids
}

func containsID(ids []uint, id uint) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// TestPublicVisibilitySQLPushdown 用真实 SQLite/GORM 验证“存在公开可见活跃 SKU”
// 被下推到列表/搜索/slug 详情 SQL，并覆盖 legacy 无 SKU 行与混合场景。
func TestPublicVisibilitySQLPushdown(t *testing.T) {
	svc, db := newProductServiceForTest(t)

	hiddenMockOnly := seedVisibilityProduct(t, db, visibilitySeed{
		slug: "vis-hidden-mock-only", withAnyRows: true,
		withReal: true, realActive: false, withMock: true, mockActive: true,
	})
	mixed := seedVisibilityProduct(t, db, visibilitySeed{
		slug: "vis-mixed-real-mock", withAnyRows: true,
		withReal: true, realActive: true, withMock: true, mockActive: true,
	})
	legacy := seedVisibilityProduct(t, db, visibilitySeed{
		slug: "vis-legacy-no-sku-rows", withAnyRows: false,
	})
	disabledProduct := seedVisibilityProduct(t, db, visibilitySeed{
		slug: "vis-all-disabled", withAnyRows: true,
		withReal: true, realActive: false, withMock: false, mockActive: false,
	})

	// 无搜索：仅混合商品与 legacy 可见；MOCK 单独活跃/全部停用的多规格商品被排除。
	ids := listPublicIDs(t, svc.Read, "")
	if containsID(ids, hiddenMockOnly.ID) || containsID(ids, disabledProduct.ID) {
		t.Fatalf("hidden products must not appear in public list: %v", ids)
	}
	if !containsID(ids, mixed.ID) || !containsID(ids, legacy.ID) {
		t.Fatalf("mixed and legacy products must be visible: %v", ids)
	}

	// 数字 id 搜索：被隐藏商品按主键精确搜索也不得命中（可见性是顶层 AND 条件）。
	for _, hidden := range []productdomain.Product{hiddenMockOnly, disabledProduct} {
		if got := listPublicIDs(t, svc.Read, strconv.FormatUint(uint64(hidden.ID), 10)); containsID(got, hidden.ID) {
			t.Fatalf("numeric id search leaked hidden product %d", hidden.ID)
		}
	}
	// 标题搜索同样不得命中隐藏商品。
	if got := listPublicIDs(t, svc.Read, "独特标题词"); len(got) != 2 {
		t.Fatalf("title search should match two visible products, got %v", got)
	}
	// 标题唯一片段按 slug 对应商品分别校验。
	if got := listPublicIDs(t, svc.Read, "vis-hidden-mock-only独特"); containsID(got, hiddenMockOnly.ID) {
		t.Fatal("title search leaked mock-only product")
	}
	if got := listPublicIDs(t, svc.Read, "vis-legacy-no-sku-rows独特"); !containsID(got, legacy.ID) {
		t.Fatal("legacy product should be found by title")
	}
	// 按真实 SKU 编码搜索：停用真实档 + MOCK 的隐藏商品仍不得出现。
	if got := listPublicIDs(t, svc.Read, "PLUS"); containsID(got, hiddenMockOnly.ID) || containsID(got, disabledProduct.ID) {
		t.Fatalf("real sku search leaked hidden product: %v", got)
	}
	if got := listPublicIDs(t, svc.Read, "PLUS"); !containsID(got, mixed.ID) {
		t.Fatal("active real SKU search should match mixed product")
	}
	// 内部编码搜索在任何情况下都不命中。
	if got := listPublicIDs(t, svc.Read, gptcontract.TestSKUCode); len(got) != 0 {
		t.Fatalf("MOCK001 search must return no products, got %v", got)
	}

	// slug 详情：隐藏商品 404；混合与 legacy 正常。
	if _, err := svc.Read.GetPublicBySlug(hiddenMockOnly.Slug); err != productcontract.ErrNotFound {
		t.Fatalf("mock-only detail expected ErrNotFound, got %v", err)
	}
	if _, err := svc.Read.GetPublicBySlug(disabledProduct.Slug); err != productcontract.ErrNotFound {
		t.Fatalf("all-disabled detail expected ErrNotFound, got %v", err)
	}
	mixedDetail, err := svc.Read.GetPublicBySlug(mixed.Slug)
	if err != nil {
		t.Fatalf("mixed detail failed: %v", err)
	}
	if len(mixedDetail.SKUs) != 1 || mixedDetail.SKUs[0].SKUCode != "PLUS" {
		t.Fatalf("mixed detail must expose only active real SKU, got %+v", mixedDetail.SKUs)
	}
	legacyDetail, err := svc.Read.GetPublicBySlug(legacy.Slug)
	if err != nil {
		t.Fatalf("legacy detail failed: %v", err)
	}
	if len(legacyDetail.SKUs) != 0 {
		t.Fatalf("legacy product has no SKU rows, got %+v", legacyDetail.SKUs)
	}

	// SKU 行存在性标记：多规格可见商品为 true，legacy 为 false。
	mixedList, _, err := svc.Read.ListPublic("", "", 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	markerByID := map[uint]bool{}
	for _, p := range mixedList {
		if p.HasUndeletedSKURows == nil {
			t.Fatalf("presence marker not populated for product %d", p.ID)
		}
		markerByID[p.ID] = *p.HasUndeletedSKURows
	}
	if !markerByID[mixed.ID] {
		t.Fatal("mixed product must be marked as having SKU rows")
	}
	if markerByID[legacy.ID] {
		t.Fatalf("legacy marker should be explicitly false, got true")
	}

	// 后台管理列表不受公开可见性影响：四个商品（含 MOCK-only/全停用）仍可见。
	adminList, adminTotal, err := svc.Read.ListAdmin("", "", "", "", nil, nil, 0, 1, 50)
	if err != nil {
		t.Fatalf("admin list failed: %v", err)
	}
	if adminTotal != 4 || len(adminList) != 4 {
		t.Fatalf("admin must list all 4 products, total=%d len=%d", adminTotal, len(adminList))
	}
}

package producthttp

import (
	"errors"
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	memberleveldomain "github.com/dujiao-next/internal/modules/memberlevel/domain"

	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"

	reseller "github.com/dujiao-next/internal/modules/reseller/contract"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
)

type stubResellerDisplayPricer struct {
	result *reseller.DisplayPriceResult
	err    error
}

func (s stubResellerDisplayPricer) LoadDisplayPricingBatch(tenant reseller.TenantContext, products []productdomain.Product) (*reseller.DisplayPricingBatch, error) {
	return &reseller.DisplayPricingBatch{Tenant: tenant}, nil
}

func (s stubResellerDisplayPricer) ResolveDisplayPrices(tenant reseller.TenantContext, product *productdomain.Product, batch *reseller.DisplayPricingBatch) (*reseller.DisplayPriceResult, error) {
	return s.result, s.err
}

func TestDecoratePublicProductDisplayPricePrefersFirstActiveSKU(t *testing.T) {
	h := &PublicHandler{}
	product := &productdomain.Product{
		ID:          1,
		PriceAmount: money.FromDecimal(decimal.RequireFromString("59.90")),
		SKUs: []productdomain.ProductSKU{
			{
				ID:          11,
				IsActive:    true,
				SortOrder:   100,
				PriceAmount: money.FromDecimal(decimal.RequireFromString("89.90")),
			},
			{
				ID:          12,
				IsActive:    true,
				SortOrder:   10,
				PriceAmount: money.FromDecimal(decimal.RequireFromString("49.90")),
			},
		},
	}

	item, err := h.decoratePublicProduct(product, nil)
	if err != nil {
		t.Fatalf("decoratePublicProduct failed: %v", err)
	}
	expected := decimal.RequireFromString("89.90")
	if !item.PriceAmount.Decimal.Equal(expected) {
		t.Fatalf("expected display price %s, got: %s", expected.String(), item.PriceAmount.String())
	}
}

func TestDecoratePublicProductForTenantUsesResellerPricesAndHidesMainDiscounts(t *testing.T) {
	product := &productdomain.Product{
		ID:          1,
		Slug:        "reseller-display",
		PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
		WholesalePrices: productdomain.WholesalePriceTiers{
			{MinQuantity: 5, UnitPrice: money.FromDecimal(decimal.NewFromInt(80))},
		},
		SKUs: []productdomain.ProductSKU{
			{
				ID:          11,
				ProductID:   1,
				SKUCode:     "VISIBLE",
				IsActive:    true,
				SortOrder:   100,
				PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
			},
			{
				ID:          12,
				ProductID:   1,
				SKUCode:     "HIDDEN",
				IsActive:    true,
				SortOrder:   10,
				PriceAmount: money.FromDecimal(decimal.NewFromInt(90)),
			},
		},
	}
	h := &PublicHandler{pricer: stubResellerDisplayPricer{result: &reseller.DisplayPriceResult{
		Visible:      true,
		ProductID:    1,
		DisplaySKUID: 11,
		DisplayPrice: money.FromDecimal(decimal.NewFromInt(130)),
		SKUPrices: map[uint]money.Amount{
			11: money.FromDecimal(decimal.NewFromInt(130)),
		},
		HiddenSKUIDs: map[uint]bool{12: true},
	}}}
	tenant := reseller.ResellerTenantContext("shop.example.test", 10, 99, "shop.example.test")

	item, err := h.decoratePublicProductForTenant(product, nil, tenant, &reseller.DisplayPricingBatch{})
	if err != nil {
		t.Fatalf("decoratePublicProductForTenant failed: %v", err)
	}
	if !item.PriceAmount.Decimal.Equal(decimal.NewFromInt(130)) {
		t.Fatalf("expected reseller product price 130, got %s", item.PriceAmount.String())
	}
	if len(item.SKUs) != 1 || item.SKUs[0].ID != 11 {
		t.Fatalf("expected only visible sku 11, got %+v", item.SKUs)
	}
	if !item.SKUs[0].PriceAmount.Decimal.Equal(decimal.NewFromInt(130)) {
		t.Fatalf("expected reseller sku price 130, got %s", item.SKUs[0].PriceAmount.String())
	}
	if item.PromotionPriceAmount != nil || item.PromotionID != nil || len(item.PromotionRules) > 0 {
		t.Fatalf("reseller display must not expose main promotion fields: %+v", item)
	}
	if len(item.WholesalePrices) > 0 {
		t.Fatalf("reseller display must not expose main wholesale prices: %+v", item.WholesalePrices)
	}
}

func TestDecoratePublicProductForTenantHiddenProduct(t *testing.T) {
	h := &PublicHandler{pricer: stubResellerDisplayPricer{result: &reseller.DisplayPriceResult{Visible: false}}}
	tenant := reseller.ResellerTenantContext("shop.example.test", 10, 99, "shop.example.test")
	product := &productdomain.Product{
		ID:          1,
		PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
		SKUs: []productdomain.ProductSKU{
			{ID: 11, ProductID: 1, IsActive: true, PriceAmount: money.FromDecimal(decimal.NewFromInt(100))},
		},
	}

	_, err := h.decoratePublicProductForTenant(product, nil, tenant, &reseller.DisplayPricingBatch{})
	if !errors.Is(err, productcontract.ErrResellerProductNotListed) {
		t.Fatalf("expected ErrResellerProductNotListed, got %v", err)
	}
}

func TestDecoratePublicProductForTenantAllHiddenSKUsReturnsNotListed(t *testing.T) {
	h := &PublicHandler{pricer: stubResellerDisplayPricer{result: &reseller.DisplayPriceResult{
		Visible:      true,
		DisplayPrice: money.FromDecimal(decimal.NewFromInt(100)),
		HiddenSKUIDs: map[uint]bool{11: true, 12: true},
	}}}
	tenant := reseller.ResellerTenantContext("shop.example.test", 10, 99, "shop.example.test")
	product := &productdomain.Product{
		ID:          1,
		PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
		SKUs: []productdomain.ProductSKU{
			{ID: 11, ProductID: 1, IsActive: true, PriceAmount: money.FromDecimal(decimal.NewFromInt(100))},
			{ID: 12, ProductID: 1, IsActive: true, PriceAmount: money.FromDecimal(decimal.NewFromInt(120))},
		},
	}

	_, err := h.decoratePublicProductForTenant(product, nil, tenant, &reseller.DisplayPricingBatch{})
	if !errors.Is(err, productcontract.ErrResellerProductNotListed) {
		t.Fatalf("expected ErrResellerProductNotListed, got %v", err)
	}
}

func TestDecoratePublicProductForTenantInvalidDisplayPricingIsHidden(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "below base", err: reseller.ErrPriceBelowBase},
		{name: "markup exceeds max", err: reseller.ErrMarkupExceeded},
		{name: "unknown pricing mode", err: reseller.ErrPricingModeInvalid},
		{name: "already not listed", err: productcontract.ErrResellerProductNotListed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &PublicHandler{pricer: stubResellerDisplayPricer{err: tt.err}}
			tenant := reseller.ResellerTenantContext("shop.example.test", 10, 99, "shop.example.test")
			product := &productdomain.Product{
				ID:          1,
				PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
				SKUs: []productdomain.ProductSKU{
					{ID: 11, ProductID: 1, IsActive: true, PriceAmount: money.FromDecimal(decimal.NewFromInt(100))},
				},
			}
			_, err := h.decoratePublicProductForTenant(product, nil, tenant, &reseller.DisplayPricingBatch{})
			if !errors.Is(err, productcontract.ErrResellerProductNotListed) {
				t.Fatalf("expected ErrResellerProductNotListed, got %v", err)
			}
		})
	}
}

// memberLevelPricingStub 记录被解析的 SKU，供会员价过滤断言使用。
type memberLevelPricingStub struct {
	prices       []memberleveldomain.MemberLevelPrice
	resolveSKUs  []uint
	resolvePrice decimal.Decimal
}

func (s *memberLevelPricingStub) GetLevelPricesByProduct(_ uint) ([]memberleveldomain.MemberLevelPrice, error) {
	return s.prices, nil
}

func (s *memberLevelPricingStub) ResolveMemberPrice(_ uint, _ uint, skuID uint, _ decimal.Decimal) (decimal.Decimal, decimal.Decimal) {
	s.resolveSKUs = append(s.resolveSKUs, skuID)
	return s.resolvePrice, decimal.Zero
}

func TestDecoratePublicProductHidesInternalTestSKUFromDisplayPriceAndSKUs(t *testing.T) {
	h := &PublicHandler{}
	product := &productdomain.Product{
		ID:          1,
		PriceAmount: money.FromDecimal(decimal.NewFromInt(199)),
		SKUs: []productdomain.ProductSKU{
			{
				ID:          99,
				SKUCode:     gptcontract.TestSKUCode,
				IsActive:    true,
				SortOrder:   100,
				PriceAmount: money.FromDecimal(decimal.RequireFromString("0.01")),
			},
			{
				ID:          11,
				SKUCode:     "PLUS",
				IsActive:    true,
				SortOrder:   10,
				PriceAmount: money.FromDecimal(decimal.RequireFromString("199.00")),
			},
		},
	}

	resp, err := h.decoratePublicProduct(product, nil)
	if err != nil {
		t.Fatalf("decoratePublicProduct failed: %v", err)
	}
	if !resp.PriceAmount.Decimal.Equal(decimal.RequireFromString("199.00")) {
		t.Fatalf("display price must ignore internal test SKU 0.01, got %s", resp.PriceAmount.String())
	}
	if len(resp.SKUs) != 1 || resp.SKUs[0].ID != 11 {
		t.Fatalf("public SKU list must contain only real SKU 11, got %+v", resp.SKUs)
	}
	for _, sku := range resp.SKUs {
		if sku.SKUCode == gptcontract.TestSKUCode {
			t.Fatalf("internal test SKU leaked into public SKUs: %+v", sku)
		}
	}
}

func TestDecoratePublicProductFiltersMemberPricesToVisibleSKUs(t *testing.T) {
	member := &memberLevelPricingStub{
		prices: []memberleveldomain.MemberLevelPrice{
			{MemberLevelID: 1, SKUID: 11, PriceAmount: money.FromDecimal(decimal.NewFromInt(180))},
			{MemberLevelID: 1, SKUID: 99, PriceAmount: money.FromDecimal(decimal.RequireFromString("0.01"))},
		},
		// 会员价低于基准价时才挂到 SKU 视图。
		resolvePrice: decimal.RequireFromString("0.01"),
	}
	h := &PublicHandler{memberLevels: member}
	product := &productdomain.Product{
		ID: 1,
		SKUs: []productdomain.ProductSKU{
			{
				ID: 99, SKUCode: gptcontract.TestSKUCode, IsActive: true,
				PriceAmount: money.FromDecimal(decimal.RequireFromString("0.01")),
			},
			{
				ID: 11, SKUCode: "PLUS", IsActive: true,
				PriceAmount: money.FromDecimal(decimal.NewFromInt(199)),
			},
		},
	}

	resp, err := h.decoratePublicProduct(product, nil, 1)
	if err != nil {
		t.Fatalf("decoratePublicProduct failed: %v", err)
	}
	if len(resp.MemberPrices) != 1 || resp.MemberPrices[0].SKUID != 11 {
		t.Fatalf("member prices must only keep visible SKU 11, got %+v", resp.MemberPrices)
	}
	for _, sku := range resp.SKUs {
		if sku.ID == 99 {
			t.Fatalf("internal test SKU must not be resolved for member pricing")
		}
	}
	if len(member.resolveSKUs) != 1 || member.resolveSKUs[0] != 11 {
		t.Fatalf("member price resolver must only be called for visible SKU 11, got %v", member.resolveSKUs)
	}
}

func TestDecoratePublicProductKeepsProductLevelMemberPriceSKUZero(t *testing.T) {
	// SKUID=0 是商品级会员价覆盖（domain 语义：0=商品级，>0=SKU 级）。
	// 它与 SKU 级价格、内部测试档价格并存时必须保留 0 行，仅剔除 SKUID>0 且不可见的行。
	member := &memberLevelPricingStub{
		prices: []memberleveldomain.MemberLevelPrice{
			{MemberLevelID: 1, SKUID: 0, PriceAmount: money.FromDecimal(decimal.NewFromInt(160))},
			{MemberLevelID: 1, SKUID: 11, PriceAmount: money.FromDecimal(decimal.NewFromInt(180))},
			{MemberLevelID: 1, SKUID: 99, PriceAmount: money.FromDecimal(decimal.RequireFromString("0.01"))},
		},
		resolvePrice: decimal.NewFromInt(199),
	}
	h := &PublicHandler{memberLevels: member}
	product := &productdomain.Product{
		ID: 1,
		SKUs: []productdomain.ProductSKU{
			{
				ID: 99, SKUCode: gptcontract.TestSKUCode, IsActive: true,
				PriceAmount: money.FromDecimal(decimal.RequireFromString("0.01")),
			},
			{
				ID: 11, SKUCode: "PLUS", IsActive: true,
				PriceAmount: money.FromDecimal(decimal.NewFromInt(199)),
			},
		},
	}

	resp, err := h.decoratePublicProduct(product, nil, 1)
	if err != nil {
		t.Fatalf("decoratePublicProduct failed: %v", err)
	}

	bySKUID := make(map[uint]money.Amount, len(resp.MemberPrices))
	for _, mp := range resp.MemberPrices {
		bySKUID[mp.SKUID] = mp.PriceAmount
	}
	if len(resp.MemberPrices) != 2 {
		t.Fatalf("expected product-level(0) and visible SKU-level(11) prices, got %+v", resp.MemberPrices)
	}
	productLevel, ok := bySKUID[0]
	if !ok || !productLevel.Decimal.Equal(decimal.NewFromInt(160)) {
		t.Fatalf("product-level member price SKUID=0 must be preserved at 160, got %+v", productLevel)
	}
	skuLevel, ok := bySKUID[11]
	if !ok || !skuLevel.Decimal.Equal(decimal.NewFromInt(180)) {
		t.Fatalf("visible SKU-level member price SKUID=11 must be preserved at 180, got %+v", skuLevel)
	}
	if _, leaked := bySKUID[99]; leaked {
		t.Fatalf("internal test SKU member price must be removed, got %+v", resp.MemberPrices)
	}
}

func TestDecoratePublicProductOnlyInternalTestSKUActiveIsInvisible(t *testing.T) {
	h := &PublicHandler{}
	product := &productdomain.Product{
		ID:          1,
		PriceAmount: money.FromDecimal(decimal.RequireFromString("0.01")),
		SKUs: []productdomain.ProductSKU{
			{
				ID: 99, SKUCode: gptcontract.TestSKUCode, IsActive: true,
				PriceAmount: money.FromDecimal(decimal.RequireFromString("0.01")),
			},
		},
	}

	_, err := h.decoratePublicProduct(product, nil)
	if !errors.Is(err, productcontract.ErrResellerProductNotListed) {
		t.Fatalf("expected ErrResellerProductNotListed for test-only active product, got %v", err)
	}
}

func TestDecoratePublicProductInactiveRealSKUDoesNotSetDisplayPrice(t *testing.T) {
	h := &PublicHandler{}
	product := &productdomain.Product{
		ID:          1,
		PriceAmount: money.FromDecimal(decimal.NewFromInt(199)),
		SKUs: []productdomain.ProductSKU{
			{
				ID: 11, SKUCode: "PLUS", IsActive: false,
				PriceAmount: money.FromDecimal(decimal.NewFromInt(299)),
			},
		},
	}

	// 仅停用真实 SKU 且没有其它可见行时，商品对公开详情不可见（保留既有 canonical 兜底
	// 仅适用于根本没有 SKU 行的单规格商品）。
	_, err := h.decoratePublicProduct(product, nil)
	if !errors.Is(err, productcontract.ErrResellerProductNotListed) {
		t.Fatalf("expected not-listed when no active visible SKU, got %v", err)
	}
}

// 公开读预载会过滤停用/内部 SKU。当多规格商品的可见集合为空、但存在性标记为 true
// （真实档停用、仅剩 MOCK001）时，装饰器必须 fail-closed，不能因为 SKU 切片为空而
// 回落商品级 canonical 价。
func TestDecoratePublicProductManagedEmptyVisibleSKUsWithRowsMarkerHidden(t *testing.T) {
	h := &PublicHandler{memberLevels: &memberLevelPricingStub{
		prices: []memberleveldomain.MemberLevelPrice{
			{MemberLevelID: 1, SKUID: 0, PriceAmount: money.FromDecimal(decimal.RequireFromString("0.01"))},
		},
	}}
	hasRows := true
	product := &productdomain.Product{
		ID:                  1,
		PriceAmount:         money.FromDecimal(decimal.RequireFromString("199.00")),
		HasUndeletedSKURows: &hasRows,
		SKUs:                nil,
	}
	_, err := h.decoratePublicProduct(product, nil, 1)
	if !errors.Is(err, productcontract.ErrResellerProductNotListed) {
		t.Fatalf("managed product with empty visible SKUs must be hidden, got %v", err)
	}
}

// 无未删除 SKU 行的 legacy 单规格商品：存在性标记显式为 false，商品级会员价
// （SKUID=0）与 canonical 价仍应保留。
func TestDecoratePublicProductLegacyNoSKURowsKeepsProductPriceAndMemberOverride(t *testing.T) {
	member := &memberLevelPricingStub{
		prices: []memberleveldomain.MemberLevelPrice{
			{MemberLevelID: 1, SKUID: 0, PriceAmount: money.FromDecimal(decimal.NewFromInt(160))},
		},
	}
	h := &PublicHandler{memberLevels: member}
	noRows := false
	product := &productdomain.Product{
		ID:                  1,
		PriceAmount:         money.FromDecimal(decimal.NewFromInt(199)),
		HasUndeletedSKURows: &noRows,
		SKUs:                nil,
	}
	resp, err := h.decoratePublicProduct(product, nil, 1)
	if err != nil {
		t.Fatalf("legacy single-spec product should decorate, got %v", err)
	}
	if !resp.PriceAmount.Decimal.Equal(decimal.NewFromInt(199)) {
		t.Fatalf("legacy canonical display price mismatch: %s", resp.PriceAmount.String())
	}
	if len(resp.MemberPrices) != 1 || resp.MemberPrices[0].SKUID != 0 {
		t.Fatalf("product-level member price must be retained, got %+v", resp.MemberPrices)
	}
}

package producthttp

import (
	"testing"

	mappingdomain "github.com/dujiao-next/internal/modules/catalog/mapping/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"

	"github.com/dujiao-next/internal/constants"
)

type visibilityMappingReader struct {
	mapping *mappingdomain.Mapping
}

func (r *visibilityMappingReader) GetByLocalProductID(uint) (*mappingdomain.Mapping, error) {
	return r.mapping, nil
}

type visibilitySKUMappingReader struct {
	mappings []mappingdomain.SKUMapping
}

func (r *visibilitySKUMappingReader) ListByProductMapping(uint) ([]mappingdomain.SKUMapping, error) {
	return r.mappings, nil
}

func TestDecorateProductStock_AutoSkipsInactiveSKUs(t *testing.T) {
	h := &PublicHandler{}
	product := &productdomain.Product{
		ID:              1,
		FulfillmentType: constants.FulfillmentTypeAuto,
		SKUs: []productdomain.ProductSKU{
			{
				ID:                 11,
				SKUCode:            productdomain.DefaultSKUCode,
				IsActive:           true,
				AutoStockAvailable: 2,
				AutoStockTotal:     3,
				AutoStockLocked:    1,
				AutoStockSold:      4,
			},
			{
				ID:                 12,
				SKUCode:            "DISABLED",
				IsActive:           false,
				AutoStockAvailable: 100,
				AutoStockTotal:     120,
				AutoStockLocked:    20,
				AutoStockSold:      50,
			},
		},
	}

	item := publicProductView{Product: *product}
	h.decorateProductStock(product, &item)

	if item.AutoStockAvailable != 2 {
		t.Fatalf("expected auto_stock_available=2, got %d", item.AutoStockAvailable)
	}
	if item.AutoStockTotal != 3 {
		t.Fatalf("expected auto_stock_total=3, got %d", item.AutoStockTotal)
	}
	if item.AutoStockLocked != 1 {
		t.Fatalf("expected auto_stock_locked=1, got %d", item.AutoStockLocked)
	}
	if item.AutoStockSold != 4 {
		t.Fatalf("expected auto_stock_sold=4, got %d", item.AutoStockSold)
	}
	if item.IsSoldOut {
		t.Fatalf("expected product not sold out when active sku has stock")
	}
}

func TestPublicProductResponseStatusModeMasksExactStock(t *testing.T) {
	h := &PublicHandler{}
	product := &productdomain.Product{
		ID:               1,
		FulfillmentType:  constants.FulfillmentTypeManual,
		StockDisplayMode: constants.ProductStockDisplayStatus,
		SKUs: []productdomain.ProductSKU{
			{
				ID:               11,
				SKUCode:          productdomain.DefaultSKUCode,
				IsActive:         true,
				ManualStockTotal: 37,
			},
		},
	}

	resp, err := h.decoratePublicProduct(product, nil)
	if err != nil {
		t.Fatalf("decoratePublicProduct failed: %v", err)
	}

	if resp.StockDisplayMode != constants.ProductStockDisplayStatus {
		t.Fatalf("expected stock_display_mode=status, got %q", resp.StockDisplayMode)
	}
	if !resp.StockQuantityHidden {
		t.Fatalf("expected product stock quantity to be hidden")
	}
	if resp.ManualStockAvailable == 37 {
		t.Fatalf("expected product manual stock to be masked, got exact value %d", resp.ManualStockAvailable)
	}
	if resp.StockDisplay != constants.ProductStockStatusInStock {
		t.Fatalf("expected product stock display in_stock, got %q", resp.StockDisplay)
	}
	if len(resp.SKUs) != 1 {
		t.Fatalf("expected one sku, got %d", len(resp.SKUs))
	}
	sku := resp.SKUs[0]
	if !sku.StockQuantityHidden {
		t.Fatalf("expected sku stock quantity to be hidden")
	}
	if sku.ManualStockTotal == 37 {
		t.Fatalf("expected sku manual stock to be masked, got exact value %d", sku.ManualStockTotal)
	}
	if sku.StockStatus != constants.ProductStockStatusInStock {
		t.Fatalf("expected sku stock status in_stock, got %q", sku.StockStatus)
	}
	if sku.IsSoldOut {
		t.Fatalf("expected sku to remain purchasable")
	}
}

func TestDecorateProductStockExcludesInternalTestSKU(t *testing.T) {
	tests := []struct {
		name          string
		fulfillment   string
		realStock     int64
		mockStock     int64
		wantAvailable int64
		wantTotal     int64
	}{
		{
			name:          "auto counts only real sku",
			fulfillment:   constants.FulfillmentTypeAuto,
			realStock:     2,
			mockStock:     999,
			wantAvailable: 2,
			wantTotal:     3,
		},
		{
			name:          "manual counts only real sku",
			fulfillment:   constants.FulfillmentTypeManual,
			realStock:     3,
			mockStock:     999,
			wantAvailable: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &PublicHandler{}
			product := &productdomain.Product{
				ID:              1,
				FulfillmentType: tt.fulfillment,
				SKUs: []productdomain.ProductSKU{
					{
						ID:                 11,
						SKUCode:            productdomain.DefaultSKUCode,
						IsActive:           true,
						ManualStockTotal:   int(tt.realStock),
						AutoStockAvailable: tt.realStock,
						AutoStockTotal:     3,
					},
					{
						ID:                 99,
						SKUCode:            gptcontract.TestSKUCode,
						IsActive:           true,
						ManualStockTotal:   int(tt.mockStock),
						AutoStockAvailable: tt.mockStock,
						AutoStockTotal:     1000,
					},
				},
			}
			item := publicProductView{Product: *product}
			h.decorateProductStock(product, &item)
			if tt.fulfillment == constants.FulfillmentTypeAuto {
				if item.AutoStockAvailable != tt.wantAvailable {
					t.Fatalf("auto available=%d want %d", item.AutoStockAvailable, tt.wantAvailable)
				}
			} else if int64(item.ManualStockAvailable) != tt.wantAvailable {
				t.Fatalf("manual available=%d want %d", item.ManualStockAvailable, tt.wantAvailable)
			}
			if tt.fulfillment == constants.FulfillmentTypeAuto && item.AutoStockTotal != tt.wantTotal {
				t.Fatalf("auto total=%d want %d", item.AutoStockTotal, tt.wantTotal)
			}
		})
	}
}

func TestDecorateUpstreamStockExcludesInternalTestSKU(t *testing.T) {
	// 上游映射库存只应汇总可见真实 SKU；MOCK001 的映射库存不得计入。
	h := &PublicHandler{
		mappings: &visibilityMappingReader{
			mapping: &mappingdomain.Mapping{ID: 5, LocalProductID: 1, UpstreamFulfillmentType: constants.FulfillmentTypeAuto},
		},
		skuMappings: &visibilitySKUMappingReader{
			mappings: []mappingdomain.SKUMapping{
				{ID: 1, ProductMappingID: 5, LocalSKUID: 11, UpstreamIsActive: true, UpstreamStock: 4},
				{ID: 2, ProductMappingID: 5, LocalSKUID: 99, UpstreamIsActive: true, UpstreamStock: 999},
			},
		},
	}
	product := &productdomain.Product{
		ID:              1,
		FulfillmentType: constants.FulfillmentTypeUpstream,
		SKUs: []productdomain.ProductSKU{
			{ID: 11, SKUCode: "PLUS", IsActive: true},
			{ID: 99, SKUCode: gptcontract.TestSKUCode, IsActive: true},
		},
	}
	item := publicProductView{Product: *product}
	h.decorateUpstreamStock(product, &item)
	if item.AutoStockAvailable != 4 {
		t.Fatalf("upstream auto available=%d want 4 (test SKU stock excluded)", item.AutoStockAvailable)
	}
	for _, sku := range item.Product.SKUs {
		if sku.ID == 99 && sku.UpstreamStock != 0 {
			t.Fatalf("test SKU upstream stock must not be decorated, got %d", sku.UpstreamStock)
		}
	}
}

func TestPublicProductResponseRangeModeReturnsBucketOnly(t *testing.T) {
	h := &PublicHandler{}
	product := &productdomain.Product{
		ID:               1,
		FulfillmentType:  constants.FulfillmentTypeManual,
		StockDisplayMode: constants.ProductStockDisplayRange,
		SKUs: []productdomain.ProductSKU{
			{
				ID:               11,
				SKUCode:          productdomain.DefaultSKUCode,
				IsActive:         true,
				ManualStockTotal: 42,
			},
		},
	}

	resp, err := h.decoratePublicProduct(product, nil)
	if err != nil {
		t.Fatalf("decoratePublicProduct failed: %v", err)
	}

	if resp.StockDisplay != constants.ProductStockDisplayRange21To50 {
		t.Fatalf("expected product stock range 21-50, got %q", resp.StockDisplay)
	}
	if resp.StockRangeMin == nil || *resp.StockRangeMin != 21 {
		t.Fatalf("expected range min 21, got %+v", resp.StockRangeMin)
	}
	if resp.StockRangeMax == nil || *resp.StockRangeMax != 50 {
		t.Fatalf("expected range max 50, got %+v", resp.StockRangeMax)
	}
	if resp.ManualStockAvailable == 42 {
		t.Fatalf("expected product manual stock to be masked, got exact value %d", resp.ManualStockAvailable)
	}
	if len(resp.SKUs) != 1 {
		t.Fatalf("expected one sku, got %d", len(resp.SKUs))
	}
	sku := resp.SKUs[0]
	if sku.StockDisplay != constants.ProductStockDisplayRange21To50 {
		t.Fatalf("expected sku stock range 21-50, got %q", sku.StockDisplay)
	}
	if sku.StockRangeMin == nil || *sku.StockRangeMin != 21 {
		t.Fatalf("expected sku range min 21, got %+v", sku.StockRangeMin)
	}
	if sku.StockRangeMax == nil || *sku.StockRangeMax != 50 {
		t.Fatalf("expected sku range max 50, got %+v", sku.StockRangeMax)
	}
	if sku.ManualStockTotal == 42 {
		t.Fatalf("expected sku manual stock to be masked, got exact value %d", sku.ManualStockTotal)
	}
}

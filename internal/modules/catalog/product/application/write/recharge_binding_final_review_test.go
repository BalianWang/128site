package productwrite

import (
	"errors"
	"testing"

	"github.com/dujiao-next/internal/constants"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
)

type rechargeOrderRepoStub struct {
	activeItems int64
	calls       int
}

func (r *rechargeOrderRepoStub) CountActiveOrderItemsByProduct(uint) (int64, error) {
	r.calls++
	return r.activeItems, nil
}

func rechargeBindingSKU(id uint, code string, price string) productdomain.ProductSKU {
	return productdomain.ProductSKU{
		ID:          id,
		ProductID:   1001,
		SKUCode:     code,
		PriceAmount: money.FromDecimal(decimal.RequireFromString(price)),
		IsActive:    true,
	}
}

func normalizedRechargeBindingRow(id uint, code string, price string) normalizedProductSKU {
	return normalizedProductSKU{
		ID:              id,
		SKUCode:         code,
		PriceAmount:     money.FromDecimal(decimal.RequireFromString(price)),
		CostPriceAmount: money.FromDecimal(decimal.RequireFromString("50.00")),
		IsActive:        true,
		SortOrder:       1,
	}
}

func TestEnsureRechargeBindingSafeAllowsOnlyPureAdditiveMockRow(t *testing.T) {
	existing := []productdomain.ProductSKU{
		rechargeBindingSKU(1, "PLUS", "199.00"),
		rechargeBindingSKU(2, "PRO5", "499.00"),
	}
	rows := []normalizedProductSKU{
		normalizedRechargeBindingRow(1, "PLUS", "199.00"),
		normalizedRechargeBindingRow(2, "PRO5", "499.00"),
		normalizedRechargeBindingRow(0, gptcontract.TestSKUCode, "0.01"),
	}

	service := NewWriteService(Options{})
	err := service.ensureRechargeBindingSafe(
		&rechargeOrderRepoStub{activeItems: 1},
		&memoryCardSecretRepo{recharge: 4},
		1001,
		constants.FulfillmentTypeGPTRecharge,
		existing,
		rows,
	)
	if err != nil {
		t.Fatalf("pure MOCK001 addition with real CDK and active orders must be allowed, got %v", err)
	}
}

func TestEnsureRechargeBindingSafeKeepsBindingChangesBlockedUnderInventoryOrOrders(t *testing.T) {
	realRows := []productdomain.ProductSKU{
		rechargeBindingSKU(1, "PLUS", "199.00"),
		rechargeBindingSKU(2, "PRO5", "499.00"),
	}
	withMock := append([]productdomain.ProductSKU{}, realRows...)
	withMock = append(withMock, rechargeBindingSKU(3, gptcontract.TestSKUCode, "0.01"))

	tests := []struct {
		name          string
		existing      []productdomain.ProductSKU
		rows          []normalizedProductSKU
		activeOrders  int64
		rechargeCards int64
	}{
		{
			name:         "delete real SKU",
			existing:     realRows,
			activeOrders: 1,
			rows: []normalizedProductSKU{
				normalizedRechargeBindingRow(1, "PLUS", "199.00"),
			},
		},
		{
			name:          "rename real SKU",
			existing:      realRows,
			rechargeCards: 1,
			rows: []normalizedProductSKU{
				normalizedRechargeBindingRow(1, "PLUS", "199.00"),
				normalizedRechargeBindingRow(2, "PRO20", "999.00"),
			},
		},
		{
			name:         "delete existing mock SKU",
			existing:     withMock,
			activeOrders: 1,
			rows: []normalizedProductSKU{
				normalizedRechargeBindingRow(1, "PLUS", "199.00"),
				normalizedRechargeBindingRow(2, "PRO5", "499.00"),
			},
		},
		{
			name:          "rename existing mock SKU",
			existing:      withMock,
			rechargeCards: 1,
			rows: []normalizedProductSKU{
				normalizedRechargeBindingRow(1, "PLUS", "199.00"),
				normalizedRechargeBindingRow(2, "PRO5", "499.00"),
				normalizedRechargeBindingRow(3, "OTHER", "0.01"),
			},
		},
		{
			name:         "add a second new SKU",
			existing:     realRows,
			activeOrders: 1,
			rows: []normalizedProductSKU{
				normalizedRechargeBindingRow(1, "PLUS", "199.00"),
				normalizedRechargeBindingRow(2, "PRO5", "499.00"),
				normalizedRechargeBindingRow(0, gptcontract.TestSKUCode, "0.01"),
				normalizedRechargeBindingRow(0, "PRO20", "999.00"),
			},
		},
		{
			name:          "add a non-mock SKU",
			existing:      realRows,
			rechargeCards: 1,
			rows: []normalizedProductSKU{
				normalizedRechargeBindingRow(1, "PLUS", "199.00"),
				normalizedRechargeBindingRow(2, "PRO5", "499.00"),
				normalizedRechargeBindingRow(0, "PRO20", "999.00"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := NewWriteService(Options{})
			err := service.ensureRechargeBindingSafe(
				&rechargeOrderRepoStub{activeItems: tt.activeOrders},
				&memoryCardSecretRepo{recharge: tt.rechargeCards},
				1001,
				constants.FulfillmentTypeGPTRecharge,
				tt.existing,
				tt.rows,
			)
			if !errors.Is(err, productcontract.ErrProductRechargeBindingLocked) {
				t.Fatalf("expected ErrProductRechargeBindingLocked, got %v", err)
			}
		})
	}
}

func TestApplyRechargeSKUsAllowsReorderingExistingRowsUnderLock(t *testing.T) {
	first := rechargeBindingSKU(1, "PLUS", "199.00")
	second := rechargeBindingSKU(2, "PRO5", "499.00")
	first.SortOrder = 10
	second.SortOrder = 20
	first.ProductID = 1001
	second.ProductID = 1001

	repo := &lockingSKURepository{
		memorySKURepository: &memorySKURepository{
			rows:   []productdomain.ProductSKU{first, second},
			nextID: 2,
		},
		lockRows: []productdomain.ProductSKU{first, second},
	}
	orders := &rechargeOrderRepoStub{activeItems: 1}
	cards := &memoryCardSecretRepo{recharge: 1}

	reorderedFirst := normalizedRechargeBindingRow(2, "PRO5", "499.00")
	reorderedFirst.SortOrder = 10
	reorderedSecond := normalizedRechargeBindingRow(1, "PLUS", "199.00")
	reorderedSecond.SortOrder = 20

	service := NewWriteService(Options{})
	if err := service.applyProductSKUsWithStockGuard(
		repo,
		cards,
		orders,
		1001,
		constants.FulfillmentTypeGPTRecharge,
		[]normalizedProductSKU{reorderedFirst, reorderedSecond},
	); err != nil {
		t.Fatalf("reordering existing bound SKUs must remain allowed, got %v", err)
	}

	updated, err := repo.ListByProduct(1001, false)
	if err != nil {
		t.Fatalf("list reordered SKUs failed: %v", err)
	}
	byID := map[uint]productdomain.ProductSKU{}
	for _, sku := range updated {
		byID[sku.ID] = sku
	}
	if byID[2].SortOrder != 10 || byID[1].SortOrder != 20 {
		t.Fatalf("expected submitted sort orders to persist (id1=20 id2=10), got id1=%d id2=%d",
			byID[1].SortOrder, byID[2].SortOrder)
	}
}

func TestApplyRechargeSKUsAllowsPriceEditForExistingMockAndRealRowsUnderLock(t *testing.T) {
	existingReal := rechargeBindingSKU(1, "PLUS", "199.00")
	existingMock := rechargeBindingSKU(2, gptcontract.TestSKUCode, "0.01")
	existingReal.ProductID = 1001
	existingMock.ProductID = 1001

	repo := &lockingSKURepository{
		memorySKURepository: &memorySKURepository{
			rows:   []productdomain.ProductSKU{existingReal, existingMock},
			nextID: 2,
		},
		lockRows: []productdomain.ProductSKU{existingReal, existingMock},
	}
	orders := &rechargeOrderRepoStub{activeItems: 2}
	cards := &memoryCardSecretRepo{recharge: 3}
	realRow := normalizedRechargeBindingRow(1, "PLUS", "209.00")
	realRow.SpecValuesJSON = jsonmap.JSON{"tier": "plus-edited"}
	mockRow := normalizedRechargeBindingRow(2, gptcontract.TestSKUCode, "0.02")
	mockRow.SpecValuesJSON = jsonmap.JSON{"tier": "internal-test"}
	rows := []normalizedProductSKU{realRow, mockRow}

	service := NewWriteService(Options{})
	if err := service.applyProductSKUsWithStockGuard(
		repo,
		cards,
		orders,
		1001,
		constants.FulfillmentTypeGPTRecharge,
		rows,
	); err != nil {
		t.Fatalf("editing prices of existing real and MOCK rows must be allowed under lock, got %v", err)
	}

	updated, err := repo.ListByProduct(1001, false)
	if err != nil {
		t.Fatalf("list updated SKUs failed: %v", err)
	}
	if len(updated) != 2 {
		t.Fatalf("expected two rows, got %d: %+v", len(updated), updated)
	}
	byID := map[uint]productdomain.ProductSKU{}
	for _, sku := range updated {
		byID[sku.ID] = sku
	}
	if !byID[1].PriceAmount.Decimal.Equal(decimal.RequireFromString("209.00")) {
		t.Fatalf("real SKU price was not updated: %+v", byID[1])
	}
	if !byID[2].PriceAmount.Decimal.Equal(decimal.RequireFromString("0.02")) {
		t.Fatalf("MOCK001 price was not updated: %+v", byID[2])
	}
	if got := byID[1].SpecValuesJSON["tier"]; got != "plus-edited" {
		t.Fatalf("real SKU editable spec was not preserved, got %#v", byID[1].SpecValuesJSON)
	}
	if got := byID[2].SpecValuesJSON["tier"]; got != "internal-test" {
		t.Fatalf("MOCK001 editable spec was not preserved, got %#v", byID[2].SpecValuesJSON)
	}
	if orders.calls != 1 {
		t.Fatalf("expected one active-order count, got %d", orders.calls)
	}
}

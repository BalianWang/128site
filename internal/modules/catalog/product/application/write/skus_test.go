package productwrite

import (
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"

	"github.com/dujiao-next/internal/constants"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

func TestSyncSingleProductSKUMultipleRowsKeepsSingleActive(t *testing.T) {
	service := NewWriteService(Options{})
	repo := newSyncSingleSKURepo(t)
	productID := uint(2001)

	inactiveDefault := productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          productdomain.DefaultSKUCode,
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(10)),
		ManualStockTotal: 9,
		IsActive:         false,
		SortOrder:        0,
	}
	firstActive := productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          "A",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(20)),
		ManualStockTotal: 2,
		IsActive:         true,
		SortOrder:        2,
	}
	secondActive := productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          "B",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(30)),
		ManualStockTotal: 4,
		IsActive:         true,
		SortOrder:        1,
	}
	if err := repo.Create(&inactiveDefault); err != nil {
		t.Fatalf("create inactive default sku failed: %v", err)
	}
	inactiveDefault.IsActive = false
	if err := repo.Update(&inactiveDefault); err != nil {
		t.Fatalf("update inactive default sku failed: %v", err)
	}
	if err := repo.Create(&firstActive); err != nil {
		t.Fatalf("create first active sku failed: %v", err)
	}
	if err := repo.Create(&secondActive); err != nil {
		t.Fatalf("create second active sku failed: %v", err)
	}

	targetPrice := decimal.RequireFromString("88.88")
	if err := service.syncSingleProductSKU(repo, nil, nil, productID, "", targetPrice, decimal.Zero, stockPtr(5)); err != nil {
		t.Fatalf("sync single sku failed: %v", err)
	}

	skus, err := repo.ListByProduct(productID, false)
	if err != nil {
		t.Fatalf("list sku failed: %v", err)
	}
	if len(skus) != 1 {
		t.Fatalf("expected exactly one sku row after collapsing to single spec, got %d: %+v", len(skus), skus)
	}
	// 存续的必须是 DEFAULT 行：单规格模式的唯一表示，且承载价格与库存。
	if skus[0].ID != inactiveDefault.ID {
		t.Fatalf("expected surviving row to be the DEFAULT sku id=%d, got id=%d", inactiveDefault.ID, skus[0].ID)
	}
	if !strings.EqualFold(skus[0].SKUCode, productdomain.DefaultSKUCode) {
		t.Fatalf("expected surviving row code DEFAULT, got %q", skus[0].SKUCode)
	}
	if !skus[0].IsActive {
		t.Fatalf("expected surviving DEFAULT row to be active: %+v", skus[0])
	}
	if !skus[0].PriceAmount.Equal(targetPrice) || skus[0].ManualStockTotal != 5 {
		t.Fatalf("unexpected synchronized SKU: %+v", skus[0])
	}
}

func TestSyncSingleProductSKURenamesSurvivorToDefault(t *testing.T) {
	service := NewWriteService(Options{})
	repo := newSyncSingleSKURepo(t)
	productID := uint(2003)

	// 没有任何 DEFAULT 行时，退化挑一行现存规格改名，保证存续行编码为 DEFAULT。
	first := productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          "A",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(20)),
		ManualStockTotal: 2,
		IsActive:         true,
		SortOrder:        2,
	}
	second := productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          "B",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(30)),
		ManualStockTotal: 4,
		IsActive:         true,
		SortOrder:        1,
	}
	if err := repo.Create(&first); err != nil {
		t.Fatalf("create sku A failed: %v", err)
	}
	if err := repo.Create(&second); err != nil {
		t.Fatalf("create sku B failed: %v", err)
	}

	targetPrice := decimal.RequireFromString("12.34")
	if err := service.syncSingleProductSKU(repo, nil, nil, productID, "", targetPrice, decimal.Zero, stockPtr(7)); err != nil {
		t.Fatalf("sync single sku failed: %v", err)
	}

	skus, err := repo.ListByProduct(productID, false)
	if err != nil {
		t.Fatalf("list sku failed: %v", err)
	}
	if len(skus) != 1 {
		t.Fatalf("expected exactly one sku row, got %d: %+v", len(skus), skus)
	}
	if !strings.EqualFold(skus[0].SKUCode, productdomain.DefaultSKUCode) {
		t.Fatalf("expected survivor renamed to DEFAULT, got %q", skus[0].SKUCode)
	}
	if !skus[0].PriceAmount.Equal(targetPrice) || skus[0].ManualStockTotal != 7 {
		t.Fatalf("unexpected synchronized SKU: %+v", skus[0])
	}
}

// 自动发货商品通过单规格路径删规格时，同样不能删掉还压着卡密库存的行。
func TestSyncSingleProductSKURejectsRemovingSKUWithCardSecretStock(t *testing.T) {
	service := NewWriteService(Options{})
	repo := newSyncSingleSKURepo(t)
	productID := uint(2004)

	target := productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          productdomain.DefaultSKUCode,
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(10)),
		ManualStockTotal: 0,
		IsActive:         true,
		SortOrder:        0,
	}
	withStock := productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          "A",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(20)),
		ManualStockTotal: 0,
		IsActive:         true,
		SortOrder:        1,
	}
	if err := repo.Create(&target); err != nil {
		t.Fatalf("create default sku failed: %v", err)
	}
	if err := repo.Create(&withStock); err != nil {
		t.Fatalf("create sku A failed: %v", err)
	}

	cardSecrets := &memoryCardSecretRepo{available: map[uint]int64{withStock.ID: 3}}
	err := service.syncSingleProductSKU(repo, cardSecrets, nil, productID, constants.FulfillmentTypeAuto, decimal.NewFromInt(10), decimal.Zero, stockPtr(0))
	if !errors.Is(err, productcontract.ErrProductSKUHasCardSecretStock) {
		t.Fatalf("expected ErrProductSKUHasCardSecretStock, got %v", err)
	}

	// 拒绝时不应留下半删状态。
	skus, listErr := repo.ListByProduct(productID, false)
	if listErr != nil {
		t.Fatalf("list sku failed: %v", listErr)
	}
	if len(skus) != 2 {
		t.Fatalf("expected both rows to survive rejection, got %d: %+v", len(skus), skus)
	}
}

type memoryCardSecretRepo struct {
	available map[uint]int64
	recharge  int64
}

func (repo *memoryCardSecretRepo) CountByProduct(_ uint, skuID uint) (int64, int64, int64, error) {
	available := repo.available[skuID]
	return available, available, 0, nil
}

func (repo *memoryCardSecretRepo) CountRechargeSecrets(uint) (int64, error) {
	return repo.recharge, nil
}

func TestSyncSingleProductSKUNoActivePrefersDefaultCode(t *testing.T) {
	service := NewWriteService(Options{})
	repo := newSyncSingleSKURepo(t)
	productID := uint(2002)

	inactiveA := productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          "A",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(10)),
		ManualStockTotal: 3,
		IsActive:         false,
		SortOrder:        1,
	}
	inactiveDefault := productdomain.ProductSKU{
		ProductID:        productID,
		SKUCode:          productdomain.DefaultSKUCode,
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(20)),
		ManualStockTotal: 8,
		IsActive:         false,
		SortOrder:        0,
	}
	if err := repo.Create(&inactiveA); err != nil {
		t.Fatalf("create inactive sku A failed: %v", err)
	}
	inactiveA.IsActive = false
	if err := repo.Update(&inactiveA); err != nil {
		t.Fatalf("update inactive sku A failed: %v", err)
	}
	if err := repo.Create(&inactiveDefault); err != nil {
		t.Fatalf("create inactive default sku failed: %v", err)
	}
	inactiveDefault.IsActive = false
	if err := repo.Update(&inactiveDefault); err != nil {
		t.Fatalf("update inactive default sku failed: %v", err)
	}

	targetPrice := decimal.RequireFromString("19.90")
	if err := service.syncSingleProductSKU(repo, nil, nil, productID, "", targetPrice, decimal.Zero, stockPtr(6)); err != nil {
		t.Fatalf("sync single sku failed: %v", err)
	}

	skus, err := repo.ListByProduct(productID, false)
	if err != nil {
		t.Fatalf("list sku failed: %v", err)
	}
	activeCount := 0
	for _, sku := range skus {
		if !sku.IsActive {
			continue
		}
		activeCount++
		if sku.ID != inactiveDefault.ID {
			t.Fatalf("expected default sku id=%d to be active, got id=%d", inactiveDefault.ID, sku.ID)
		}
		if !sku.PriceAmount.Equal(targetPrice) || sku.ManualStockTotal != 6 {
			t.Fatalf("unexpected synchronized DEFAULT SKU: %+v", sku)
		}
	}
	if activeCount != 1 {
		t.Fatalf("expected exactly one active sku, got %d", activeCount)
	}
}

type memorySKURepository struct {
	rows   []productdomain.ProductSKU
	nextID uint
}

func (repo *memorySKURepository) ListByProduct(productID uint, onlyActive bool) ([]productdomain.ProductSKU, error) {
	rows := make([]productdomain.ProductSKU, 0, len(repo.rows))
	for _, row := range repo.rows {
		if row.ProductID == productID && (!onlyActive || row.IsActive) {
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].SortOrder != rows[j].SortOrder {
			return rows[i].SortOrder > rows[j].SortOrder
		}
		return rows[i].ID < rows[j].ID
	})
	return rows, nil
}

func (repo *memorySKURepository) Create(item *productdomain.ProductSKU) error {
	if item.ID == 0 {
		repo.nextID++
		item.ID = repo.nextID
	}
	repo.rows = append(repo.rows, *item)
	return nil
}

func (repo *memorySKURepository) Update(item *productdomain.ProductSKU) error {
	for index := range repo.rows {
		if repo.rows[index].ID == item.ID {
			repo.rows[index] = *item
			return nil
		}
	}
	return nil
}

func (repo *memorySKURepository) Delete(id uint) error {
	for index := range repo.rows {
		if repo.rows[index].ID == id {
			repo.rows = append(repo.rows[:index], repo.rows[index+1:]...)
			break
		}
	}
	return nil
}

func (repo *memorySKURepository) PurgeSoftDeletedByProductAndCode(uint, string) error {
	return nil
}

func newSyncSingleSKURepo(t *testing.T) SKURepository {
	t.Helper()
	return &memorySKURepository{}
}

type formProductRepo struct{ product productdomain.Product }

func (r *formProductRepo) GetByID(string) (*productdomain.Product, error) {
	p := r.product
	return &p, nil
}
func (r *formProductRepo) Create(p *productdomain.Product) error            { r.product = *p; return nil }
func (r *formProductRepo) Update(p *productdomain.Product) error            { r.product = *p; return nil }
func (r *formProductRepo) CountBySlug(string, *string) (int64, error)       { return 0, nil }
func (r *formProductRepo) QuickUpdate(string, map[string]interface{}) error { return nil }

type formUnitOfWork struct{ repos TransactionRepositories }

func (u formUnitOfWork) WithinTransaction(fn func(TransactionRepositories) error) error {
	return fn(u.repos)
}

// 后台编辑对接商品（如仅改价）不得清空上游同步下来的交付表单。
func TestUpdateMappedProductPreservesUpstreamManualForm(t *testing.T) {
	schema := jsonmap.JSON{"fields": []interface{}{map[string]interface{}{
		"key": "x_handle", "type": "text", "required": true,
	}}}
	for _, displayType := range []string{constants.FulfillmentTypeAuto, constants.FulfillmentTypeManual} {
		for _, inputSchema := range []map[string]interface{}{nil, {}, {"fields": []interface{}{}}} {
			repo := &formProductRepo{product: productdomain.Product{
				ID: 101, Slug: "mapped", IsMapped: true,
				FulfillmentType:      constants.FulfillmentTypeUpstream,
				ManualFormSchemaJSON: schema, PriceAmount: money.FromDecimal(decimal.NewFromInt(37)),
			}}
			skus := &memorySKURepository{}
			service := NewWriteService(Options{Products: repo, SKUs: skus, Transactions: formUnitOfWork{
				repos: TransactionRepositories{Products: repo, SKUs: skus},
			}})
			product, err := service.Update("101", CreateProductInput{
				Slug: "mapped", PriceAmount: decimal.NewFromInt(40),
				FulfillmentType: displayType, PurchaseType: constants.ProductPurchaseMember,
				StockDisplayMode: constants.ProductStockDisplayStatus, ManualFormSchemaJSON: inputSchema,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(product.ManualFormSchemaJSON, schema) {
				t.Fatalf("display=%s input=%v: schema erased, got %#v", displayType, inputSchema, product.ManualFormSchemaJSON)
			}
			if product.FulfillmentType != constants.FulfillmentTypeUpstream || !product.PriceAmount.Equal(decimal.NewFromInt(40)) {
				t.Fatalf("unexpected fulfillment type or price: %#v", product)
			}
		}
	}
}

// 多规格带返利比例 → 切单规格：存续行不能残留比例。
// 切回单规格后这行 SKU 在后台编辑框里是隐藏的（只有一行且编码为 DEFAULT），
// 残留比例既看不到也清不掉，却仍会被 ResolveAffiliateRate 优先采用去发佣金。
func TestSyncSingleProductSKUSingleModeClearsSurvivingAffiliateRate(t *testing.T) {
	service := NewWriteService(Options{})
	repo := newSyncSingleSKURepo(t)
	productID := uint(2011)

	rate := money.FromDecimal(decimal.NewFromInt(50))
	withRate := productdomain.ProductSKU{
		ProductID:            productID,
		SKUCode:              "A",
		PriceAmount:          money.FromDecimal(decimal.NewFromInt(20)),
		ManualStockTotal:     2,
		IsActive:             true,
		AffiliateRatePercent: &rate,
	}
	if err := repo.Create(&withRate); err != nil {
		t.Fatalf("create sku with affiliate rate failed: %v", err)
	}

	targetPrice := decimal.NewFromInt(20)
	if err := service.syncSingleProductSKU(repo, nil, nil, productID, "", targetPrice, decimal.Zero, stockPtr(5)); err != nil {
		t.Fatalf("sync single sku failed: %v", err)
	}

	skus, err := repo.ListByProduct(productID, false)
	if err != nil {
		t.Fatalf("list sku failed: %v", err)
	}
	if len(skus) != 1 {
		t.Fatalf("expected exactly one sku after collapsing to single spec, got %d: %+v", len(skus), skus)
	}
	if skus[0].AffiliateRatePercent != nil {
		t.Fatalf("expected surviving sku affiliate rate cleared, got %s", skus[0].AffiliateRatePercent.String())
	}
}

func stockPtr(value int) *int { return &value }

// lockingSKURepository 同时具备普通读与加锁重读，lockRows 表示"对方已提交的改绑结果"。
type lockingSKURepository struct {
	*memorySKURepository
	lockRows   []productdomain.ProductSKU
	lockCalled bool
}

func (repo *lockingSKURepository) LockProductSKUs(productID uint) (productdomain.Product, []productdomain.ProductSKU, error) {
	repo.lockCalled = true
	return productdomain.Product{ID: productID, FulfillmentType: constants.FulfillmentTypeGPTRecharge}, repo.lockRows, nil
}

// TestApplyProductSKUsUsesLockedReread 覆盖缺陷 27：改绑以加锁重读到的 SKU 条码为准，
// 不能凭事务外列表放行"把编码改回旧值"的提交。
func TestApplyProductSKUsUsesLockedReread(t *testing.T) {
	service := NewWriteService(Options{})
	productID := uint(2101)
	base := &memorySKURepository{rows: []productdomain.ProductSKU{{
		ID:          1,
		ProductID:   productID,
		SKUCode:     "PRO5",
		PriceAmount: money.FromDecimal(decimal.NewFromInt(10)),
		IsActive:    true,
	}}, nextID: 1}
	// 加锁重读看到的是对方刚提交的改绑：同一 SKU 已变成 PRO50。
	repo := &lockingSKURepository{
		memorySKURepository: base,
		lockRows: []productdomain.ProductSKU{{
			ID:          1,
			ProductID:   productID,
			SKUCode:     "PRO50",
			PriceAmount: money.FromDecimal(decimal.NewFromInt(10)),
			IsActive:    true,
		}},
	}
	// 仍有内部库存，改绑守卫必须真正生效而不是直接放行。
	cardSecrets := &memoryCardSecretRepo{recharge: 1}

	rows := []normalizedProductSKU{{
		ID:               1,
		SKUCode:          "PRO5",
		PriceAmount:      money.FromDecimal(decimal.NewFromInt(10)),
		ManualStockTotal: 0,
		IsActive:         true,
	}}
	err := service.applyProductSKUsWithStockGuard(repo, cardSecrets, nil, productID, constants.FulfillmentTypeGPTRecharge, rows)
	if !errors.Is(err, productcontract.ErrProductRechargeBindingLocked) {
		t.Fatalf("expected ErrProductRechargeBindingLocked from locked reread, got %v", err)
	}
	if !repo.lockCalled {
		t.Fatal("guard must prefer the locking reread for recharge products")
	}
}

// TestNormalizeProductSKUInputsValidationBranches 覆盖标准化入参的既有校验分支。
// 这些 return 因新增 hasVisibleActive 返回值而被改写，语义保持不变；同时确认
// 校验失败时可见活跃标记为 false，不会误聚合出价格。
func TestNormalizeProductSKUInputsValidationBranches(t *testing.T) {
	service := NewWriteService(Options{})
	active := true
	inactive := false
	negativeStock := -2
	highRate := money.FromDecimal(decimal.NewFromInt(101))

	validSKU := func() ProductSKUInput {
		return ProductSKUInput{
			SKUCode:         "DEFAULT",
			PriceAmount:     decimal.NewFromInt(100),
			CostPriceAmount: decimal.NewFromInt(50),
			IsActive:        &active,
		}
	}

	cases := []struct {
		name      string
		inputs    []ProductSKUInput
		existing  map[uint]productdomain.ProductSKU
		wantError error
	}{
		{
			name:      "empty inputs rejected",
			inputs:    nil,
			wantError: productcontract.ErrProductSKUInvalid,
		},
		{
			name: "blank sku code rejected",
			inputs: []ProductSKUInput{func() ProductSKUInput {
				sku := validSKU()
				sku.SKUCode = "   "
				return sku
			}()},
			wantError: productcontract.ErrProductSKUInvalid,
		},
		{
			name: "duplicate sku code rejected",
			inputs: []ProductSKUInput{
				validSKU(),
				validSKU(),
			},
			wantError: productcontract.ErrProductSKUInvalid,
		},
		{
			name: "non-positive price rejected",
			inputs: []ProductSKUInput{func() ProductSKUInput {
				sku := validSKU()
				sku.PriceAmount = decimal.Zero
				return sku
			}()},
			wantError: productcontract.ErrProductPriceInvalid,
		},
		{
			name: "negative cost rejected",
			inputs: []ProductSKUInput{func() ProductSKUInput {
				sku := validSKU()
				sku.CostPriceAmount = decimal.NewFromInt(-1)
				return sku
			}()},
			wantError: productcontract.ErrProductPriceInvalid,
		},
		{
			name: "unknown existing sku id rejected",
			inputs: []ProductSKUInput{func() ProductSKUInput {
				sku := validSKU()
				sku.ID = 99
				return sku
			}()},
			existing:  map[uint]productdomain.ProductSKU{1: {ID: 1}},
			wantError: productcontract.ErrProductSKUInvalid,
		},
		{
			name: "invalid manual stock rejected",
			inputs: []ProductSKUInput{func() ProductSKUInput {
				sku := validSKU()
				sku.ManualStockTotal = &negativeStock
				return sku
			}()},
			wantError: productcontract.ErrManualStockInvalid,
		},
		{
			name: "invalid affiliate rate rejected",
			inputs: []ProductSKUInput{func() ProductSKUInput {
				sku := validSKU()
				sku.AffiliateRatePercent = &highRate
				return sku
			}()},
			wantError: productcontract.ErrProductAffiliateRateInvalid,
		},
		{
			name: "all inactive rejected by hasAnyActive guard",
			inputs: []ProductSKUInput{func() ProductSKUInput {
				sku := validSKU()
				sku.IsActive = &inactive
				return sku
			}()},
			wantError: productcontract.ErrProductSKUInvalid,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, price, manualStock, hasVisible, err := service.normalizeProductSKUInputs(
				tc.inputs, constants.FulfillmentTypeManual, tc.existing,
			)
			if !errors.Is(err, tc.wantError) {
				t.Fatalf("expected %v, got %v", tc.wantError, err)
			}
			if normalized != nil || !price.IsZero() || manualStock != 0 || hasVisible {
				t.Fatalf("error result must be zero-valued, got normalized=%v price=%s stock=%d visible=%v",
					normalized, price, manualStock, hasVisible)
			}
		})
	}
}

// TestNormalizeProductSKUInputsCanonicalizesRechargeCode 覆盖 R2-I1 写入侧双保险：
// 充值商品的 SKU 编码统一为大写 trim 的 canonical 形式；非充值商品仍只 trim、保留原大小写。
// 小写/带空格的内部测试码在“更新已存在充值商品”场景同样被规范化（新建仍被业务规则拒绝）。
func TestNormalizeProductSKUInputsCanonicalizesRechargeCode(t *testing.T) {
	service := NewWriteService(Options{})
	validInput := func(code string, id uint) ProductSKUInput {
		return ProductSKUInput{
			ID:               id,
			SKUCode:          code,
			PriceAmount:      decimal.NewFromInt(100),
			CostPriceAmount:  decimal.NewFromInt(50),
			ManualStockTotal: stockPtr(constants.ManualStockUnlimited),
		}
	}

	rechargeCases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "lowercase real plan", raw: " pro5 ", want: "PRO5"},
		{name: "already canonical", raw: "PRO5", want: "PRO5"},
	}
	for _, tc := range rechargeCases {
		t.Run(tc.name, func(t *testing.T) {
			rows, _, _, _, err := service.normalizeProductSKUInputs(
				[]ProductSKUInput{validInput(tc.raw, 0)},
				constants.FulfillmentTypeGPTRecharge,
				nil,
			)
			if err != nil {
				t.Fatalf("normalize recharge code failed: %v", err)
			}
			if len(rows) != 1 || rows[0].SKUCode != tc.want {
				t.Fatalf("canonical code = %#v, want %q", rows, tc.want)
			}
		})
	}

	// 更新场景：已存在的 MOCK001 以小写/空格提交，落库编码归一为 MOCK001。
	existing := map[uint]productdomain.ProductSKU{
		1: {ID: 1, ProductID: 1001, SKUCode: gptcontract.TestSKUCode},
	}
	mockRows, _, _, _, err := service.normalizeProductSKUInputs(
		[]ProductSKUInput{validInput(" mock001 ", 1)},
		constants.FulfillmentTypeGPTRecharge,
		existing,
	)
	if err != nil {
		t.Fatalf("normalize existing mock code failed: %v", err)
	}
	if len(mockRows) != 1 || mockRows[0].SKUCode != gptcontract.TestSKUCode {
		t.Fatalf("normalized mock = %#v, want %q", mockRows, gptcontract.TestSKUCode)
	}

	// 非充值商品保持原行为：仅去除首尾空白，不做大写转换。
	manualRows, _, _, _, err := service.normalizeProductSKUInputs(
		[]ProductSKUInput{validInput(" MyCustomSKU ", 0)},
		constants.FulfillmentTypeManual,
		nil,
	)
	if err != nil {
		t.Fatalf("normalize manual code failed: %v", err)
	}
	if len(manualRows) != 1 || manualRows[0].SKUCode != "MyCustomSKU" {
		t.Fatalf("manual code = %q, want trimmed original %q", manualRows[0].SKUCode, "MyCustomSKU")
	}

	// 领域判定本身大小写/空白不敏感，作为 SQL 归一与写入归一的语义基线。
	if !gptcontract.IsInternalTestSKU(" mock001 ") {
		t.Fatal("IsInternalTestSKU must recognize lowercase/whitespace code")
	}
	if gptcontract.IsPublicVisibleSKU(gptcontract.TestSKUCode) {
		t.Fatal("MOCK001 must not be publicly visible")
	}
}

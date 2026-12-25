package productadmin

import (
	"errors"
	"testing"

	categorydomain "github.com/dujiao-next/internal/modules/catalog/category/domain"

	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	"github.com/shopspring/decimal"
)

func TestAdminServiceDeleteStopsBeforeTransactionWhenStockExists(t *testing.T) {
	transactions := &unitOfWorkStub{}
	service := NewAdminService(Options{
		Products:     &productRepositoryStub{product: &productdomain.Product{ID: 7}},
		CardSecrets:  stockRepositoryStub{available: 1},
		Orders:       orderRepositoryStub{},
		Transactions: transactions,
	})

	if err := service.Delete("7"); !errors.Is(err, productcontract.ErrProductHasStock) {
		t.Fatalf("expected product stock error, got %v", err)
	}
	if transactions.called {
		t.Fatal("delete transaction must not start while card-secret stock exists")
	}
}

func TestAdminServiceDeleteStopsWhenRechargeSecretsExist(t *testing.T) {
	transactions := &unitOfWorkStub{}
	service := NewAdminService(Options{
		Products:     &productRepositoryStub{product: &productdomain.Product{ID: 8}},
		CardSecrets:  stockRepositoryStub{rechargeSecrets: 2},
		Orders:       orderRepositoryStub{},
		Transactions: transactions,
	})

	if err := service.Delete("8"); !errors.Is(err, productcontract.ErrProductHasRechargeSecrets) {
		t.Fatalf("expected recharge secrets error, got %v", err)
	}
	if transactions.called {
		t.Fatal("delete transaction must not start while recharge secrets exist")
	}
}

func TestAdminServiceDeleteUsesAllCascadePorts(t *testing.T) {
	deleted := make(map[string]int)
	repositories := DeleteRepositories{
		Products:          productDeleteStub{deleted: deleted},
		CardSecrets:       productRelationDeleteStub{name: "card_secrets", deleted: deleted},
		CardSecretBatches: productRelationDeleteStub{name: "card_secret_batches", deleted: deleted},
		SKUs:              productRelationDeleteStub{name: "skus", deleted: deleted},
		MemberLevelPrices: productRelationDeleteStub{name: "member_level_prices", deleted: deleted},
		UserPrices:        productRelationDeleteStub{name: "user_prices", deleted: deleted},
		Carts:             productRelationDeleteStub{name: "carts", deleted: deleted},
		ProductMappings:   productMappingDeleteStub{deleted: deleted},
		StockLock:         stockLockStub{},
		Stock:             stockRepositoryStub{},
	}
	transactions := &unitOfWorkStub{repositories: repositories}
	service := NewAdminService(Options{
		Products:     &productRepositoryStub{product: &productdomain.Product{ID: 9}},
		CardSecrets:  stockRepositoryStub{},
		Orders:       orderRepositoryStub{},
		Transactions: transactions,
	})

	if err := service.Delete("9"); err != nil {
		t.Fatalf("delete product failed: %v", err)
	}
	if !transactions.called {
		t.Fatal("expected cascade to run inside the unit of work")
	}
	for _, name := range []string{"product", "card_secrets", "card_secret_batches", "skus", "member_level_prices", "user_prices", "carts", "product_mappings"} {
		if deleted[name] != 1 {
			t.Errorf("expected %s delete once, got %d", name, deleted[name])
		}
	}
}

func TestAdminServiceQuickUpdateValidatesActivationCategory(t *testing.T) {
	products := &productRepositoryStub{product: &productdomain.Product{ID: 11, CategoryID: 3}}
	service := NewAdminService(Options{
		Products:   products,
		Categories: categoryRepositoryStub{categories: map[string]*categorydomain.Category{"5": {ID: 5, IsActive: true}}},
	})

	updated, err := service.QuickUpdate("11", map[string]interface{}{
		"category_id": float64(5),
		"is_active":   true,
	})
	if err != nil {
		t.Fatalf("quick update failed: %v", err)
	}
	if updated == nil || products.quickUpdates != 1 {
		t.Fatalf("expected one persisted quick update, got product=%+v updates=%d", updated, products.quickUpdates)
	}

	_, err = service.QuickUpdate("11", map[string]interface{}{
		"category_id": 5.5,
		"is_active":   true,
	})
	if !errors.Is(err, productcontract.ErrProductCategoryInvalid) {
		t.Fatalf("expected invalid category error, got %v", err)
	}
	if products.quickUpdates != 1 {
		t.Fatalf("invalid category must not be persisted, got %d updates", products.quickUpdates)
	}
}

func TestAdminServiceUpdateWholesalePricesCanonicalizesSKU(t *testing.T) {
	products := &productRepositoryStub{adminProduct: &productdomain.Product{
		ID: 13,
		SKUs: []productdomain.ProductSKU{{
			ID:       21,
			SKUCode:  "SKU-A",
			IsActive: true,
		}},
	}}
	service := NewAdminService(Options{Products: products})

	updated, err := service.UpdateWholesalePrices("13", []productdomain.WholesalePriceInput{{
		SKUCode:     "SKU-A",
		MinQuantity: 5,
		UnitPrice:   decimal.NewFromInt(80),
	}})
	if err != nil {
		t.Fatalf("update wholesale prices failed: %v", err)
	}
	if updated == nil || products.quickUpdates != 1 {
		t.Fatalf("expected one persisted wholesale update, got product=%+v updates=%d", updated, products.quickUpdates)
	}
	tiers, ok := products.lastFields["wholesale_prices"].(productdomain.WholesalePriceTiers)
	if !ok || len(tiers) != 1 {
		t.Fatalf("expected one normalized wholesale tier, got %#v", products.lastFields["wholesale_prices"])
	}
	if tiers[0].SKUID != 21 || tiers[0].SKUCode != "SKU-A" {
		t.Fatalf("expected canonical SKU identity, got %+v", tiers[0])
	}
	if len(products.lastFields) != 1 {
		t.Fatalf("wholesale update must only touch one field, got %+v", products.lastFields)
	}
}

type productRepositoryStub struct {
	product      *productdomain.Product
	adminProduct *productdomain.Product
	quickUpdates int
	lastFields   map[string]interface{}
}

func (repository *productRepositoryStub) GetByID(string) (*productdomain.Product, error) {
	return repository.product, nil
}

func (repository *productRepositoryStub) GetAdminByID(string) (*productdomain.Product, error) {
	return repository.adminProduct, nil
}

func (repository *productRepositoryStub) QuickUpdate(_ string, fields map[string]interface{}) error {
	repository.quickUpdates++
	repository.lastFields = fields
	if tiers, ok := fields["wholesale_prices"].(productdomain.WholesalePriceTiers); ok && repository.adminProduct != nil {
		repository.adminProduct.WholesalePrices = tiers
	}
	return nil
}

type categoryRepositoryStub struct {
	categories map[string]*categorydomain.Category
	children   map[string]int64
}

func (repository categoryRepositoryStub) GetByID(id string) (*categorydomain.Category, error) {
	return repository.categories[id], nil
}

func (repository categoryRepositoryStub) CountChildren(id string) (int64, error) {
	return repository.children[id], nil
}

// stockLockStub 提供删除事务内的行锁端口；计数器全零，等价于"锁定后确认无库存"。
type stockLockStub struct{}

func (stockLockStub) LockProductSKUs(productID uint) (productdomain.Product, []productdomain.ProductSKU, error) {
	return productdomain.Product{ID: productID}, nil, nil
}

type stockRepositoryStub struct {
	available       int64
	reserved        int64
	rechargeSecrets int64
}

func (repository stockRepositoryStub) CountAvailable(uint, uint) (int64, error) {
	return repository.available, nil
}

func (repository stockRepositoryStub) CountReserved(uint, uint) (int64, error) {
	return repository.reserved, nil
}

func (repository stockRepositoryStub) CountRechargeSecrets(uint) (int64, error) {
	return repository.rechargeSecrets, nil
}

type orderRepositoryStub struct {
	count int64
}

func (repository orderRepositoryStub) CountOrderItemsByProduct(uint) (int64, error) {
	return repository.count, nil
}

type unitOfWorkStub struct {
	repositories DeleteRepositories
	called       bool
}

func (unit *unitOfWorkStub) WithinTransaction(fn func(DeleteRepositories) error) error {
	unit.called = true
	return fn(unit.repositories)
}

type productDeleteStub struct {
	deleted map[string]int
}

func (repository productDeleteStub) Delete(string) error {
	repository.deleted["product"]++
	return nil
}

type productRelationDeleteStub struct {
	name    string
	deleted map[string]int
}

func (repository productRelationDeleteStub) DeleteByProduct(uint) error {
	repository.deleted[repository.name]++
	return nil
}

type productMappingDeleteStub struct {
	deleted map[string]int
}

func (repository productMappingDeleteStub) DeleteByLocalProduct(uint) error {
	repository.deleted["product_mappings"]++
	return nil
}

// 事务外快照干净、锁内重算发现库存时必须拒绝删除：这是"首批入库刚在检查与删除之间提交"
// 的等价时序，也是删除侧参加商品库存互斥的唯一可观测证据（缺陷 N13）。
func TestAdminServiceDeleteRechecksStockInsideLock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stock  stockRepositoryStub
		expect error
	}{
		{name: "available", stock: stockRepositoryStub{available: 1}, expect: productcontract.ErrProductHasStock},
		{name: "reserved", stock: stockRepositoryStub{reserved: 1}, expect: productcontract.ErrProductHasStock},
		{name: "recharge", stock: stockRepositoryStub{rechargeSecrets: 1}, expect: productcontract.ErrProductHasRechargeSecrets},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deleted := make(map[string]int)
			locker := &recordingStockLock{}
			repositories := DeleteRepositories{
				Products:          productDeleteStub{deleted: deleted},
				CardSecrets:       productRelationDeleteStub{name: "card_secrets", deleted: deleted},
				CardSecretBatches: productRelationDeleteStub{name: "card_secret_batches", deleted: deleted},
				SKUs:              productRelationDeleteStub{name: "skus", deleted: deleted},
				MemberLevelPrices: productRelationDeleteStub{name: "member_level_prices", deleted: deleted},
				UserPrices:        productRelationDeleteStub{name: "user_prices", deleted: deleted},
				Carts:             productRelationDeleteStub{name: "carts", deleted: deleted},
				ProductMappings:   productMappingDeleteStub{deleted: deleted},
				StockLock:         locker,
				Stock:             tc.stock,
			}
			service := NewAdminService(Options{
				Products: &productRepositoryStub{product: &productdomain.Product{ID: 11}},
				// 事务外快照全部为 0，只有锁内重算能看到库存。
				CardSecrets:  stockRepositoryStub{},
				Orders:       orderRepositoryStub{},
				Transactions: &unitOfWorkStub{repositories: repositories},
			})

			if err := service.Delete("11"); !errors.Is(err, tc.expect) {
				t.Fatalf("expected %v from locked recount, got %v", tc.expect, err)
			}
			if len(locker.locked) != 1 || locker.locked[0] != 11 {
				t.Fatalf("expected product 11 locked once, got %v", locker.locked)
			}
			if len(deleted) != 0 {
				t.Fatalf("locked recount must block every cascade delete, got %v", deleted)
			}
		})
	}
}

// 锁/库存端口缺失属装配缺口：必须 fail-closed，不得在无锁状态下照常级联删除（缺陷 N13）。
func TestAdminServiceDeleteRejectsMissingStockPorts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lock  ProductSKULocker
		stock ProductStockRepository
	}{
		{name: "no_lock", lock: nil, stock: stockRepositoryStub{}},
		{name: "no_stock", lock: &recordingStockLock{}, stock: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deleted := make(map[string]int)
			service := NewAdminService(Options{
				Products:    &productRepositoryStub{product: &productdomain.Product{ID: 12}},
				CardSecrets: stockRepositoryStub{},
				Orders:      orderRepositoryStub{},
				Transactions: &unitOfWorkStub{repositories: DeleteRepositories{
					Products:          productDeleteStub{deleted: deleted},
					CardSecrets:       productRelationDeleteStub{name: "card_secrets", deleted: deleted},
					CardSecretBatches: productRelationDeleteStub{name: "card_secret_batches", deleted: deleted},
					SKUs:              productRelationDeleteStub{name: "skus", deleted: deleted},
					MemberLevelPrices: productRelationDeleteStub{name: "member_level_prices", deleted: deleted},
					UserPrices:        productRelationDeleteStub{name: "user_prices", deleted: deleted},
					Carts:             productRelationDeleteStub{name: "carts", deleted: deleted},
					ProductMappings:   productMappingDeleteStub{deleted: deleted},
					StockLock:         tc.lock,
					Stock:             tc.stock,
				}},
			})

			if err := service.Delete("12"); !errors.Is(err, productcontract.ErrProductDeletePortMissing) {
				t.Fatalf("expected port-missing error, got %v", err)
			}
			if len(deleted) != 0 {
				t.Fatalf("missing ports must block cascade, got %v", deleted)
			}
		})
	}
}

// recordingStockLock 记录被锁过的商品 ID，用来断言加锁发生在库存重算之前。
type recordingStockLock struct {
	locked []uint
}

func (locker *recordingStockLock) LockProductSKUs(productID uint) (productdomain.Product, []productdomain.ProductSKU, error) {
	locker.locked = append(locker.locked, productID)
	return productdomain.Product{ID: productID}, nil, nil
}

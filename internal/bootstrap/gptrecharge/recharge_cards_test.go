package gptrecharge

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/dujiao-next/internal/constants"
	cardsecretapp "github.com/dujiao-next/internal/modules/cardsecret/application"
	cardsecretrecharge "github.com/dujiao-next/internal/modules/cardsecret/application/recharge"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gpthttp "github.com/dujiao-next/internal/modules/gptrecharge/transport/http"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
)

const (
	testCardEncryptKey     = "internal-card-encrypt-secret-0123456789"
	testCardFingerprintKey = "internal-card-fingerprint-secret-0123456789"
)

var cardTestDBSeq atomic.Uint64

func openCardTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_cards_%d?mode=memory&cache=shared", cardTestDBSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&productdomain.Product{},
		&productdomain.ProductSKU{},
		&cardsecretdomain.Batch{},
		&cardsecretdomain.Secret{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

func testCardPolicy() *cardsecretrecharge.Policy {
	return cardsecretrecharge.NewPolicy(testCardEncryptKey, testCardFingerprintKey, "v1")
}

// importRechargeCards 走真实的批次导入入口，返回落库的内部卡行。
func importRechargeCards(t *testing.T, db *gorm.DB, policy *cardsecretrecharge.Policy, plaintexts []string) (uint, uint, []cardsecretdomain.Secret) {
	t.Helper()
	product := &productdomain.Product{
		CategoryID:      1,
		Slug:            "gpt-recharge-cards",
		TitleJSON:       jsonmap.JSON{"zh-CN": "订阅充值"},
		PriceAmount:     money.FromDecimal(decimal.NewFromInt(100)),
		PurchaseType:    constants.ProductPurchaseMember,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
	}
	if err := db.Create(product).Error; err != nil {
		t.Fatalf("create product failed: %v", err)
	}
	sku := &productdomain.ProductSKU{
		ProductID:   product.ID,
		SKUCode:     "PLUS",
		PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
		IsActive:    true,
	}
	if err := db.Create(sku).Error; err != nil {
		t.Fatalf("create sku failed: %v", err)
	}
	service := cardsecretapp.NewService(cardsecretapp.ServiceOptions{
		Secrets:        cardsecretgormstore.New(db),
		Batches:        cardsecretgormstore.NewBatch(db),
		Transactions:   cardsecretgormstore.New(db),
		Products:       productgormstore.NewProductStore(db),
		ProductSKUs:    productgormstore.NewSKUStore(db),
		RechargePolicy: policy,
	})
	if _, _, err := service.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
		ProductID: product.ID,
		SKUID:     sku.ID,
		Secrets:   plaintexts,
		Source:    constants.CardSecretSourceManual,
	}); err != nil {
		t.Fatalf("import recharge cards failed: %v", err)
	}
	var rows []cardsecretdomain.Secret
	if err := db.Order("id asc").Find(&rows).Error; err != nil {
		t.Fatalf("load cards failed: %v", err)
	}
	return product.ID, sku.ID, rows
}

type stubCardSecrets struct{ rows []cardsecretdomain.Secret }

func (s stubCardSecrets) ListReservedByChildOrderID(uint) ([]cardsecretdomain.Secret, error) {
	return s.rows, nil
}

// ListReleasableReservedByChildOrderID 与真实仓储同语义：隔离卡不可外发（缺陷 08 / N14）。
func (s stubCardSecrets) ListReleasableReservedByChildOrderID(uint) ([]cardsecretdomain.Secret, error) {
	releasable := make([]cardsecretdomain.Secret, 0, len(s.rows))
	for _, row := range s.rows {
		if row.QuarantinedAt == nil {
			releasable = append(releasable, row)
		}
	}
	return releasable, nil
}

func (s stubCardSecrets) QuarantineReserved(uint, uint, time.Time) error { return nil }

type stubChildOrders struct {
	order *orderdomain.Order
	err   error
}

func (s stubChildOrders) GetByID(uint) (*orderdomain.Order, error) { return s.order, s.err }

// childOrderWithSKU 模拟真实的专用下单子单：明细里带订单不可变快照 sku_code
// （下单时写入，见 order/application 的 SKUSnapshotJSON），套餐归属与外发前缀
// 校验都以它为唯一口径（缺陷 N04）。
func childOrderWithSKU(skuID uint) *orderdomain.Order {
	return &orderdomain.Order{Items: []orderdomain.OrderItem{{
		SKUID:           skuID,
		SKUSnapshotJSON: jsonmap.JSON{"sku_code": "PLUS"},
	}}}
}

// TestRechargeCardsSealOnImportAndOpenAtSubmitBoundary 守住缺陷 08：
// 内部卡导入即按策略加密落库，提交边界外发的是解密后的明文卡密钥（不是密文），
// 且唯一预留、密钥版本与套餐归属都成立。
func TestRechargeCardsSealOnImportAndOpenAtSubmitBoundary(t *testing.T) {
	db := openCardTestDB(t)
	policy := testCardPolicy()
	const plaintext = "PLUS-AAAA-BBBB-1111"
	_, skuID, rows := importRechargeCards(t, db, policy, []string{plaintext})
	if len(rows) != 1 {
		t.Fatalf("imported cards = %d, want 1", len(rows))
	}
	stored := rows[0]
	if stored.Secret == plaintext {
		t.Fatal("内部卡必须以密文入库，不得存明文")
	}
	if stored.Purpose != cardsecretrecharge.Purpose {
		t.Fatalf("purpose=%q, want %q", stored.Purpose, cardsecretrecharge.Purpose)
	}
	if stored.KeyVersion == nil || *stored.KeyVersion != policy.KeyVersion() {
		t.Fatalf("key version=%v, want %q", stored.KeyVersion, policy.KeyVersion())
	}
	if stored.Fingerprint == nil || *stored.Fingerprint != policy.Fingerprint(plaintext) {
		t.Fatalf("fingerprint mismatch: %v", stored.Fingerprint)
	}

	cards := &rechargeCards{
		secrets: stubCardSecrets{rows: rows},
		policy:  policy,
		orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
	}
	card, err := cards.ReservedRechargeCard(1)
	if err != nil {
		t.Fatalf("reserved card failed: %v", err)
	}
	if card.CardKey != plaintext {
		t.Fatalf("outbound card key=%q, want decrypted plaintext（不得把密文发给商户）", card.CardKey)
	}
	if card.PlanCode != "plus" {
		t.Fatalf("plan code=%q, want plus（订单快照 sku_code 推导）", card.PlanCode)
	}
	if card.CardID != stored.ID || card.SKUID != skuID {
		t.Fatalf("reserved card identity mismatch: %+v", card)
	}
}

// TestRechargeCardsRefuseUnsafeReservations 守住缺陷 08 的护栏：
// 密钥不对、版本不符、指纹不符、多卡、套餐不符都必须拒发，而不是把可疑内容发出去。
func TestRechargeCardsRefuseUnsafeReservations(t *testing.T) {
	db := openCardTestDB(t)
	policy := testCardPolicy()
	_, skuID, rows := importRechargeCards(t, db, policy, []string{"PLUS-CCCC-DDDD-2222"})
	seeded := rows[0]

	otherVersion := "v0"
	tamperedFingerprint := "deadbeef"
	build := func(mutate func(*cardsecretdomain.Secret)) *rechargeCards {
		row := seeded
		if mutate != nil {
			mutate(&row)
		}
		return &rechargeCards{
			secrets: stubCardSecrets{rows: []cardsecretdomain.Secret{row}},
			policy:  policy,
			orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
		}
	}

	t.Run("wrong_encryption_key", func(t *testing.T) {
		row := seeded
		row.Secret = mustSeal(t, cardsecretrecharge.NewPolicy("another-encrypt-key-0123456789", testCardFingerprintKey, "v1"), "PLUS-CCCC-DDDD-2222")
		cards := &rechargeCards{
			secrets: stubCardSecrets{rows: []cardsecretdomain.Secret{row}},
			policy:  policy,
			orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
		}
		if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, ErrCardKeyUnreadable) {
			t.Fatalf("err=%v, want ErrCardKeyUnreadable", err)
		}
	})

	t.Run("key_version_unsupported", func(t *testing.T) {
		cards := build(func(s *cardsecretdomain.Secret) { s.KeyVersion = &otherVersion })
		if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, ErrCardKeyVersionUnsupported) {
			t.Fatalf("err=%v, want ErrCardKeyVersionUnsupported", err)
		}
	})

	t.Run("fingerprint_mismatch", func(t *testing.T) {
		cards := build(func(s *cardsecretdomain.Secret) { s.Fingerprint = &tamperedFingerprint })
		if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, ErrCardFingerprintMismatch) {
			t.Fatalf("err=%v, want ErrCardFingerprintMismatch", err)
		}
	})

	t.Run("multiple_reservations", func(t *testing.T) {
		cards := &rechargeCards{
			secrets: stubCardSecrets{rows: []cardsecretdomain.Secret{seeded, seeded}},
			policy:  policy,
			orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
		}
		if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, ErrCardReservationAmbiguous) {
			t.Fatalf("err=%v, want ErrCardReservationAmbiguous", err)
		}
	})

	t.Run("plan_mismatch", func(t *testing.T) {
		cards := &rechargeCards{
			secrets: stubCardSecrets{rows: []cardsecretdomain.Secret{seeded}},
			policy:  policy,
			orders:  stubChildOrders{order: childOrderWithSKU(skuID + 99)},
		}
		if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, ErrCardPlanMismatch) {
			t.Fatalf("err=%v, want ErrCardPlanMismatch", err)
		}
	})

	t.Run("card_prefix_not_matching_ordered_plan", func(t *testing.T) {
		// 订单套餐是 PLUS，预留卡却是 PRO5 卡体：跨套餐发卡等于错发，外发前必须拒（N04）。
		pro := mustSeal(t, policy, "PRO5-EEEE-FFFF-3333")
		fingerprint := policy.Fingerprint("PRO5-EEEE-FFFF-3333")
		row := seeded
		row.Secret = pro
		row.Fingerprint = &fingerprint
		cards := &rechargeCards{
			secrets: stubCardSecrets{rows: []cardsecretdomain.Secret{row}},
			policy:  policy,
			orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
		}
		if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, ErrCardPlanMismatch) {
			t.Fatalf("err=%v, want ErrCardPlanMismatch", err)
		}
	})

	t.Run("order_snapshot_without_sku_code", func(t *testing.T) {
		// 订单项缺 sku_code 快照就无法证明本单套餐，宁可拒发转人工也不猜。
		cards := &rechargeCards{
			secrets: stubCardSecrets{rows: []cardsecretdomain.Secret{seeded}},
			policy:  policy,
			orders:  stubChildOrders{order: &orderdomain.Order{Items: []orderdomain.OrderItem{{SKUID: skuID}}}},
		}
		if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, ErrCardPlanMismatch) {
			t.Fatalf("err=%v, want ErrCardPlanMismatch", err)
		}
	})

	t.Run("wrong_purpose", func(t *testing.T) {
		cards := build(func(s *cardsecretdomain.Secret) { s.Purpose = "" })
		if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, ErrCardSourceUnavailable) {
			t.Fatalf("err=%v, want ErrCardSourceUnavailable", err)
		}
	})

	t.Run("policy_missing", func(t *testing.T) {
		cards := &rechargeCards{
			secrets: stubCardSecrets{rows: []cardsecretdomain.Secret{seeded}},
			orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
		}
		if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, ErrCardSourceUnavailable) {
			t.Fatalf("err=%v, want ErrCardSourceUnavailable", err)
		}
	})

	t.Run("no_reservation", func(t *testing.T) {
		cards := &rechargeCards{
			secrets: stubCardSecrets{},
			policy:  policy,
			orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
		}
		card, err := cards.ReservedRechargeCard(1)
		if err != nil || card.CardKey != "" {
			t.Fatalf("card=%+v err=%v, want empty card without error", card, err)
		}
	})
}

// TestImportRechargeCardsRejectedWithoutPolicy 守住缺陷 08 的入库侧：
// 没有密钥策略时导入内部卡必须拒绝，绝不能退化成存明文。
func TestImportRechargeCardsRejectedWithoutPolicy(t *testing.T) {
	db := openCardTestDB(t)
	product := &productdomain.Product{
		CategoryID:      1,
		Slug:            "gpt-recharge-no-policy",
		TitleJSON:       jsonmap.JSON{"zh-CN": "订阅充值"},
		PriceAmount:     money.FromDecimal(decimal.NewFromInt(100)),
		PurchaseType:    constants.ProductPurchaseMember,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
	}
	if err := db.Create(product).Error; err != nil {
		t.Fatalf("create product failed: %v", err)
	}
	sku := &productdomain.ProductSKU{
		ProductID:   product.ID,
		SKUCode:     "PLUS",
		PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
		IsActive:    true,
	}
	if err := db.Create(sku).Error; err != nil {
		t.Fatalf("create sku failed: %v", err)
	}
	service := cardsecretapp.NewService(cardsecretapp.ServiceOptions{
		Secrets:      cardsecretgormstore.New(db),
		Batches:      cardsecretgormstore.NewBatch(db),
		Transactions: cardsecretgormstore.New(db),
		Products:     productgormstore.NewProductStore(db),
		ProductSKUs:  productgormstore.NewSKUStore(db),
	})
	if _, _, err := service.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
		ProductID: product.ID,
		SKUID:     sku.ID,
		Secrets:   []string{"PLUS-EEEE-FFFF-3333"},
	}); err == nil {
		t.Fatal("缺密钥策略时导入内部卡必须拒绝")
	}
	var count int64
	if err := db.Model(&cardsecretdomain.Secret{}).Count(&count).Error; err != nil {
		t.Fatalf("count cards failed: %v", err)
	}
	if count != 0 {
		t.Fatalf("cards persisted=%d, want 0", count)
	}
}

func mustSeal(t *testing.T, policy *cardsecretrecharge.Policy, plain string) string {
	t.Helper()
	ciphertext, err := policy.Seal(plain)
	if err != nil {
		t.Fatalf("seal failed: %v", err)
	}
	return ciphertext
}

type fakeInventoryProducts struct {
	product *productdomain.Product
	err     error
}

func (f *fakeInventoryProducts) GetByID(string) (*productdomain.Product, error) {
	return f.product, f.err
}

type fakeInventorySKUs struct {
	skus []productdomain.ProductSKU
	err  error
}

func (f *fakeInventorySKUs) ListByProduct(uint, bool) ([]productdomain.ProductSKU, error) {
	return f.skus, f.err
}

type fakeInventoryStock struct {
	counts []cardsecretcontract.RechargeStockCount
	err    error
}

func (f *fakeInventoryStock) CountRechargeBySKU(uint) ([]cardsecretcontract.RechargeStockCount, error) {
	return f.counts, f.err
}

func newTestInventory(products *fakeInventoryProducts, skus *fakeInventorySKUs, stock *fakeInventoryStock) *rechargeInventory {
	return newRechargeInventory(products, skus, stock)
}

// 非充值用途商品（自动发货 / 人工发货）一律按非法请求拒绝，避免用普通商品探测内部卡。
func TestRechargeInventoryRejectsNonRechargeProduct(t *testing.T) {
	for _, fulfillment := range []string{constants.FulfillmentTypeAuto, constants.FulfillmentTypeManual, ""} {
		inventory := newTestInventory(
			&fakeInventoryProducts{product: &productdomain.Product{ID: 7, FulfillmentType: fulfillment}},
			&fakeInventorySKUs{},
			&fakeInventoryStock{},
		)
		if _, err := inventory.RechargeInventory(7); !errors.Is(err, gptcontract.ErrInventoryProductInvalid) {
			t.Fatalf("fulfillment %q want ErrInventoryProductInvalid got %v", fulfillment, err)
		}
	}
}

// 商品不存在 / 读库出错同样按非法请求拒绝，不区分"不存在"与"非充值"，不泄露探测结果。
func TestRechargeInventoryRejectsMissingProduct(t *testing.T) {
	missing := newTestInventory(&fakeInventoryProducts{}, &fakeInventorySKUs{}, &fakeInventoryStock{})
	if _, err := missing.RechargeInventory(7); !errors.Is(err, gptcontract.ErrInventoryProductInvalid) {
		t.Fatalf("missing product want ErrInventoryProductInvalid got %v", err)
	}
	broken := newTestInventory(&fakeInventoryProducts{err: errors.New("db down")}, &fakeInventorySKUs{}, &fakeInventoryStock{})
	if _, err := broken.RechargeInventory(7); !errors.Is(err, gptcontract.ErrInventoryProductInvalid) {
		t.Fatalf("store error want ErrInventoryProductInvalid got %v", err)
	}
	if _, err := missing.RechargeInventory(0); !errors.Is(err, gptcontract.ErrInventoryProductInvalid) {
		t.Fatalf("zero product id want ErrInventoryProductInvalid got %v", err)
	}
}

// 正常汇总：四档 SKU 按商品顺序返回，隔离卡计入 quarantined 而不计 available。
func TestRechargeInventoryAggregatesPerSKU(t *testing.T) {
	products := &fakeInventoryProducts{product: &productdomain.Product{ID: 9, FulfillmentType: constants.FulfillmentTypeGPTRecharge}}
	skus := &fakeInventorySKUs{skus: []productdomain.ProductSKU{
		{ID: 31, SKUCode: "PLUS"},
		{ID: 32, SKUCode: "pro5"},
		{ID: 33, SKUCode: "PRO20"},
		{ID: 34, SKUCode: "PRO50"},
	}}
	stock := &fakeInventoryStock{counts: []cardsecretcontract.RechargeStockCount{
		{SKUID: 31, Status: cardsecretdomain.StatusAvailable, Total: 4},
		{SKUID: 31, Status: cardsecretdomain.StatusAvailable, Quarantined: true, Total: 2},
		{SKUID: 32, Status: cardsecretdomain.StatusReserved, Total: 1},
		{SKUID: 33, Status: cardsecretdomain.StatusUsed, Total: 6},
	}}
	rows, err := newTestInventory(products, skus, stock).RechargeInventory(9)
	if err != nil {
		t.Fatalf("inventory failed: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("want 4 rows got %d (%+v)", len(rows), rows)
	}
	if rows[0] != (gptcontract.RechargeInventoryRow{SKUID: 31, SKUCode: "PLUS", Available: 4, Quarantined: 2}) {
		t.Fatalf("PLUS row mismatch: %+v", rows[0])
	}
	if rows[1].SKUCode != "PRO5" || rows[1].Reserved != 1 {
		t.Fatalf("lowercase code must normalize, row=%+v", rows[1])
	}
	if rows[2].Used != 6 {
		t.Fatalf("PRO20 used want 6 got %+v", rows[2])
	}
	if rows[3].Available != 0 || rows[3].Used != 0 {
		t.Fatalf("no stock SKU must stay zero: %+v", rows[3])
	}
}

// 计数里出现不属于该商品的 SKU 视为数据越界，上抛错误而不是静默丢弃。
func TestRechargeInventoryRejectsForeignSKU(t *testing.T) {
	products := &fakeInventoryProducts{product: &productdomain.Product{ID: 9, FulfillmentType: constants.FulfillmentTypeGPTRecharge}}
	skus := &fakeInventorySKUs{skus: []productdomain.ProductSKU{{ID: 31, SKUCode: "PLUS"}}}
	stock := &fakeInventoryStock{counts: []cardsecretcontract.RechargeStockCount{
		{SKUID: 99, Status: cardsecretdomain.StatusAvailable, Total: 1},
	}}
	if _, err := newTestInventory(products, skus, stock).RechargeInventory(9); !errors.Is(err, gptcontract.ErrInventoryProductInvalid) {
		t.Fatalf("foreign sku want ErrInventoryProductInvalid got %v", err)
	}
}

// 端口不全（未注入卡密仓储）时不构造汇总端口，路由层据此不注册入口。
func TestNewRechargeInventoryRequiresAllPorts(t *testing.T) {
	if newRechargeInventory(nil, &fakeInventorySKUs{}, &fakeInventoryStock{}) != nil {
		t.Fatal("missing product reader must not build inventory")
	}
	if newRechargeInventory(&fakeInventoryProducts{}, nil, &fakeInventoryStock{}) != nil {
		t.Fatal("missing sku reader must not build inventory")
	}
	if newRechargeInventory(&fakeInventoryProducts{}, &fakeInventorySKUs{}, nil) != nil {
		t.Fatal("missing stock reader must not build inventory")
	}
}

// fakePlanSKUs 只实现目录读取用得到的 ListByProduct；其余 SKU 仓储方法留空，
// 一旦 Plans 越界调用会立刻 panic，而不是悄悄走到真实库。
type fakePlanSKUs struct {
	productcontract.SKURepository
	skus []productdomain.ProductSKU
	err  error
}

func (f fakePlanSKUs) ListByProduct(uint, bool) ([]productdomain.ProductSKU, error) {
	return f.skus, f.err
}

// newTestPlanCatalog 组一套可售判定场景：products/skus/stock 三个替身 + 可切换币种闭包。
func newTestPlanCatalog(t *testing.T, product *productdomain.Product, skus []productdomain.ProductSKU,
	counts []cardsecretcontract.RechargeStockCount, currency *string) *rechargePlanCatalog {
	t.Helper()
	return &rechargePlanCatalog{
		skus:      fakePlanSKUs{skus: skus},
		products:  &fakeInventoryProducts{product: product},
		stock:     &fakeInventoryStock{counts: counts},
		currency:  func() string { return *currency },
		productID: 7,
		// 默认收款资格成立；资格相关场景在专门用例里覆盖（缺陷 N20）。
		collectable: func(decimal.Decimal) error { return nil },
	}
}

func rechargeProduct(active bool) *productdomain.Product {
	return &productdomain.Product{
		ID:              7,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        active,
	}
}

func rechargeSKU(id uint, code string, price float64, active bool) productdomain.ProductSKU {
	return productdomain.ProductSKU{
		ID:          id,
		ProductID:   7,
		SKUCode:     code,
		IsActive:    active,
		PriceAmount: money.Amount{Decimal: decimal.NewFromFloat(price)},
	}
}

func availableCount(skuID uint, total int64) cardsecretcontract.RechargeStockCount {
	return cardsecretcontract.RechargeStockCount{
		SKUID:  skuID,
		Status: cardsecretdomain.StatusAvailable,
		Total:  total,
	}
}

// 缺陷 31：目录只列出可售套餐——商品下架、缺货、卡全被隔离、价格为非正、收款渠道不达标
// 都直接隐藏；币种要随站点设置即时变化，而不是停在装配那一刻。
func TestRechargePlanCatalogMatchesActualSaleability(t *testing.T) {
	currency := "CNY"
	plansOf := func(t *testing.T, catalog *rechargePlanCatalog) []gpthttp.PlanItem {
		t.Helper()
		items, err := catalog.Plans(context.Background(), "")
		if err != nil {
			t.Fatalf("plans failed: %v", err)
		}
		return items
	}

	t.Run("in_stock_sku_is_saleable", func(t *testing.T) {
		catalog := newTestPlanCatalog(t, rechargeProduct(true),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 3)}, &currency)
		items := plansOf(t, catalog)
		if len(items) != 1 || !items[0].Saleable {
			t.Fatalf("want one saleable plan, got %+v", items)
		}
		if items[0].Currency != "CNY" || items[0].SKUCode != "PLUS" {
			t.Fatalf("want CNY/PLUS, got %+v", items[0])
		}
	})

	t.Run("offline_product_hides_all_plans", func(t *testing.T) {
		catalog := newTestPlanCatalog(t, rechargeProduct(false),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 3)}, &currency)
		if items := plansOf(t, catalog); len(items) != 0 {
			t.Fatalf("offline product must not expose plans, got %+v", items)
		}
	})

	t.Run("foreign_fulfillment_type_hides_all_plans", func(t *testing.T) {
		product := rechargeProduct(true)
		product.FulfillmentType = constants.FulfillmentTypeAuto
		catalog := newTestPlanCatalog(t, product,
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 3)}, &currency)
		if items := plansOf(t, catalog); len(items) != 0 {
			t.Fatalf("non-recharge product must not expose plans, got %+v", items)
		}
	})

	t.Run("out_of_stock_sku_still_listed_unavailable", func(t *testing.T) {
		catalog := newTestPlanCatalog(t, rechargeProduct(true),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true), rechargeSKU(12, "PRO20", 899, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 2)}, &currency)
		items := plansOf(t, catalog)
		if len(items) != 2 {
			t.Fatalf("sold-out SKU must stay listed, got %+v", items)
		}
		byCode := make(map[string]gpthttp.PlanItem, len(items))
		for _, item := range items {
			byCode[item.SKUCode] = item
		}
		plus := byCode["PLUS"]
		if plus.Available != 2 || !plus.Saleable {
			t.Fatalf("PLUS plan=%+v", plus)
		}
		pro := byCode["PRO20"]
		if pro.Available != 0 || pro.Saleable {
			t.Fatalf("PRO20 plan=%+v", pro)
		}
	})

	t.Run("quarantined_stock_listed_unavailable", func(t *testing.T) {
		quarantined := availableCount(11, 5)
		quarantined.Quarantined = true
		catalog := newTestPlanCatalog(t, rechargeProduct(true),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)},
			[]cardsecretcontract.RechargeStockCount{quarantined}, &currency)
		items := plansOf(t, catalog)
		if len(items) != 1 || items[0].Available != 0 || items[0].Saleable {
			t.Fatalf("quarantined-only stock must list plan unavailable, got %+v", items)
		}
	})

	t.Run("reserved_and_used_cards_listed_unavailable", func(t *testing.T) {
		reserved := availableCount(11, 4)
		reserved.Status = cardsecretdomain.StatusReserved
		used := availableCount(11, 6)
		used.Status = cardsecretdomain.StatusUsed
		catalog := newTestPlanCatalog(t, rechargeProduct(true),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)},
			[]cardsecretcontract.RechargeStockCount{reserved, used}, &currency)
		items := plansOf(t, catalog)
		if len(items) != 1 || items[0].Available != 0 || items[0].Saleable {
			t.Fatalf("reserved/used-only stock must list plan unavailable, got %+v", items)
		}
	})

	t.Run("non_positive_price_is_hidden", func(t *testing.T) {
		catalog := newTestPlanCatalog(t, rechargeProduct(true),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 0, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 3)}, &currency)
		items := plansOf(t, catalog)
		if len(items) != 0 {
			t.Fatalf("zero price must hide plan, got %+v", items)
		}
	})

	t.Run("currency_follows_site_setting_per_call", func(t *testing.T) {
		catalog := newTestPlanCatalog(t, rechargeProduct(true),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 3)}, &currency)
		if items := plansOf(t, catalog); len(items) != 1 || items[0].Currency != "CNY" {
			t.Fatalf("want one CNY plan, got %+v", items)
		}
		currency = "USD"
		if items := plansOf(t, catalog); len(items) != 0 {
			t.Fatalf("non-CNY site must hide plans, got %+v", items)
		}
		currency = "CNY"
	})

	t.Run("missing_ports_or_product_hide_plans", func(t *testing.T) {
		if items, err := (&rechargePlanCatalog{skus: fakePlanSKUs{}, productID: 7}).Plans(context.Background(), ""); err != nil || len(items) != 0 {
			t.Fatalf("missing inventory ports must hide plans, got %+v err=%v", items, err)
		}
		missing := newTestPlanCatalog(t, nil, []productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 3)}, &currency)
		if items := plansOf(t, missing); len(items) != 0 {
			t.Fatalf("missing product must hide plans, got %+v", items)
		}
	})

	t.Run("stock_read_failure_surfaces", func(t *testing.T) {
		catalog := &rechargePlanCatalog{
			skus:      fakePlanSKUs{skus: []productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)}},
			products:  &fakeInventoryProducts{product: rechargeProduct(true)},
			stock:     &fakeInventoryStock{err: errors.New("db down")},
			currency:  func() string { return currency },
			productID: 7,
		}
		if _, err := catalog.Plans(context.Background(), ""); err == nil {
			t.Fatalf("stock read failure must surface instead of showing everything unsaleable")
		}
	})

	t.Run("unsupported_sku_code_is_skipped", func(t *testing.T) {
		cny := "CNY"
		catalog := newTestPlanCatalog(t, rechargeProduct(true),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true), rechargeSKU(13, "UNKNOWN", 10, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 1), availableCount(13, 1)}, &cny)
		items := plansOf(t, catalog)
		if len(items) != 1 || items[0].SKUCode != "PLUS" {
			t.Fatalf("want only PLUS, got %+v", items)
		}
	})
}

// 隔离卡不可外发，但"卡被隔离"必须与"没有预留卡"区分：前者是待人工处置的事实，
// 后者才是库存缺失；把隔离误报成缺卡会让重试掩盖真实风险（缺陷 N14）。
func TestRechargeCardsQuarantinedReservationIsNotMissing(t *testing.T) {
	db := openCardTestDB(t)
	policy := testCardPolicy()
	_, skuID, rows := importRechargeCards(t, db, policy, []string{"PLUS-DDDD-EEEE-3333"})
	seeded := rows[0]
	now := time.Now().UTC()
	seeded.QuarantinedAt = &now

	cards := &rechargeCards{
		secrets: stubCardSecrets{rows: []cardsecretdomain.Secret{seeded}},
		policy:  policy,
		orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
	}
	if _, err := cards.ReservedRechargeCard(1); !errors.Is(err, gptcontract.ErrReservedCardQuarantined) {
		t.Fatalf("quarantined reservation must report quarantined, got %v", err)
	}

	// 没有任何预留卡时仍然是零值 + 无错误（保持既有契约）。
	empty := &rechargeCards{
		secrets: stubCardSecrets{},
		policy:  policy,
		orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
	}
	card, err := empty.ReservedRechargeCard(1)
	if err != nil || card.CardID != 0 {
		t.Fatalf("missing reservation must stay empty, got %+v err=%v", card, err)
	}
}

// 缺陷 N20：目录可售必须与下单、发起支付同口径——站点币种不是 CNY、或支付渠道按当前
// 配置收不到钱（停用/带费率/要换算/超限/未装配）时，一律隐藏该套餐。
func TestRechargePlanCatalogRequiresCollectableChannelAndCurrency(t *testing.T) {
	currency := "CNY"
	plansOf := func(t *testing.T, catalog *rechargePlanCatalog) []gpthttp.PlanItem {
		t.Helper()
		items, err := catalog.Plans(context.Background(), "")
		if err != nil {
			t.Fatalf("plans failed: %v", err)
		}
		return items
	}
	newCatalog := func(collectable func(decimal.Decimal) error) *rechargePlanCatalog {
		catalog := newTestPlanCatalog(t, rechargeProduct(true),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 3)}, &currency)
		catalog.collectable = collectable
		return catalog
	}

	t.Run("collectable_channel_keeps_plan_saleable", func(t *testing.T) {
		items := plansOf(t, newCatalog(func(decimal.Decimal) error { return nil }))
		if len(items) != 1 || !items[0].Saleable {
			t.Fatalf("want one saleable plan, got %+v", items)
		}
	})

	t.Run("channel_not_collectable_blocks_sale", func(t *testing.T) {
		items := plansOf(t, newCatalog(func(decimal.Decimal) error { return errors.New("channel disabled") }))
		if len(items) != 0 {
			t.Fatalf("uncollectable channel must hide plan, got %+v", items)
		}
	})

	t.Run("missing_collectable_port_blocks_sale", func(t *testing.T) {
		items := plansOf(t, newCatalog(nil))
		if len(items) != 0 {
			t.Fatalf("missing eligibility port must hide plan, got %+v", items)
		}
	})

	t.Run("foreign_site_currency_blocks_sale", func(t *testing.T) {
		usd := "USD"
		catalog := newTestPlanCatalog(t, rechargeProduct(true),
			[]productdomain.ProductSKU{rechargeSKU(11, "PLUS", 199, true)},
			[]cardsecretcontract.RechargeStockCount{availableCount(11, 3)}, &usd)
		items := plansOf(t, catalog)
		if len(items) != 0 {
			t.Fatalf("non-CNY site must hide plan, got %+v", items)
		}
	})
}

// TestRechargeCardsQuarantinedReservationViaRealRepository 缺陷 N14 复审 O6（M2 补例）：
// 上一条用例走替身，替身的可发视图自己就过滤了隔离卡，所以"真实仓储丢掉隔离过滤"（M2）
// 它不会红。这里用真实 gorm 仓储把子单的预留卡标成隔离：发卡必须报"卡被隔离"，
// 既不能把隔离卡分出去，也不能误报成缺卡。
func TestRechargeCardsQuarantinedReservationViaRealRepository(t *testing.T) {
	db := openCardTestDB(t)
	policy := testCardPolicy()
	_, skuID, rows := importRechargeCards(t, db, policy, []string{"PLUS-DDDD-EEEE-4444"})
	childID := uint(9701)
	now := time.Now().UTC()
	if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", rows[0].ID).Updates(map[string]any{
		"order_id":       childID,
		"status":         cardsecretdomain.StatusReserved,
		"quarantined_at": now,
	}).Error; err != nil {
		t.Fatalf("seed reserved quarantined card failed: %v", err)
	}

	cards := &rechargeCards{
		secrets: cardsecretgormstore.NewRechargeStore(db),
		policy:  policy,
		orders:  stubChildOrders{order: childOrderWithSKU(skuID)},
	}
	if _, err := cards.ReservedRechargeCard(childID); !errors.Is(err, gptcontract.ErrReservedCardQuarantined) {
		t.Fatalf("quarantined reservation from real store must report quarantined, got %v", err)
	}
}

type stubCatalogTestPolicy struct {
	ready     bool
	include   bool
	only      bool
	lastQuery string
}

func (p *stubCatalogTestPolicy) Ready() bool { return p.ready }

func (p *stubCatalogTestPolicy) CatalogFor(planQuery string) (bool, bool) {
	p.lastQuery = planQuery
	return p.include, p.only
}

func mockCatalogWithPolicy(t *testing.T, policy *stubCatalogTestPolicy) *rechargePlanCatalog {
	t.Helper()
	currency := "CNY"
	catalog := newTestPlanCatalog(t, rechargeProduct(true),
		[]productdomain.ProductSKU{
			rechargeSKU(11, "PLUS", 199, true),
			rechargeSKU(99, gptcontract.TestSKUCode, 0.01, true),
		},
		[]cardsecretcontract.RechargeStockCount{
			availableCount(11, 2),
			availableCount(99, 1),
		}, &currency)
	catalog.testPolicy = policy
	return catalog
}

func TestRechargePlanCatalogDefaultAndRealQueriesExcludeTestSKU(t *testing.T) {
	for _, query := range []string{"", "PLUS", "PRO50", "unknown"} {
		t.Run("query="+query, func(t *testing.T) {
			// 默认/真实档查询即使通道就绪也不混合测试 SKU（includeTest 恒为 false）。
			catalog := mockCatalogWithPolicy(t, &stubCatalogTestPolicy{ready: true})
			items, err := catalog.Plans(context.Background(), query)
			if err != nil {
				t.Fatalf("Plans failed: %v", err)
			}
			if len(items) != 1 || items[0].SKUCode != "PLUS" {
				t.Fatalf("want only PLUS for query %q, got %+v", query, items)
			}
		})
	}
}

func TestRechargePlanCatalogMockQueryReadyReturnsOnlyTestSKU(t *testing.T) {
	policy := &stubCatalogTestPolicy{ready: true, only: true}
	catalog := mockCatalogWithPolicy(t, policy)

	items, err := catalog.Plans(context.Background(), " mock001 ")
	if err != nil {
		t.Fatalf("Plans failed: %v", err)
	}
	if policy.lastQuery != " mock001 " {
		t.Fatalf("raw plan query must be forwarded to policy, got %q", policy.lastQuery)
	}
	if len(items) != 1 {
		t.Fatalf("ready mock query must return only MOCK001, got %+v", items)
	}
	item := items[0]
	if item.SKUCode != gptcontract.TestSKUCode || item.Price != "0.01" || !item.Saleable || item.Available != 1 {
		t.Fatalf("unexpected mock plan item: %+v", item)
	}
}

func TestRechargePlanCatalogMockQueryNotReadyReturnsEmpty(t *testing.T) {
	// 通道未就绪：策略返回 (false,false)，显式 mock 查询必须空目录，
	// 不能回落到真实四档（否则测试套餐会在未就绪时泄漏）。
	policy := &stubCatalogTestPolicy{ready: false}
	catalog := mockCatalogWithPolicy(t, policy)

	items, err := catalog.Plans(context.Background(), gptcontract.TestPlanCode)
	if err != nil {
		t.Fatalf("Plans failed: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("not-ready mock query must be empty, got %+v", items)
	}
}

func TestRechargePlanCatalogMockQueryUnsellableReturnsEmpty(t *testing.T) {
	// 测试档在显式查询模式下同样必须通过库存/收款等硬条件；无可用卡时整体为空，
	// 不保留“售罄置灰”条目（内部测试入口不向外暴露不可售规格）。
	currency := "CNY"
	catalog := newTestPlanCatalog(t, rechargeProduct(true),
		[]productdomain.ProductSKU{rechargeSKU(99, gptcontract.TestSKUCode, 0.01, true)},
		nil, &currency)
	catalog.testPolicy = &stubCatalogTestPolicy{ready: true, only: true}

	items, err := catalog.Plans(context.Background(), gptcontract.TestPlanCode)
	if err != nil {
		t.Fatalf("Plans failed: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("unsellable mock query must be empty, got %+v", items)
	}

	// 收款资格不满足时同样为空。
	catalog = mockCatalogWithPolicy(t, &stubCatalogTestPolicy{ready: true, only: true})
	catalog.collectable = func(decimal.Decimal) error { return errors.New("collect unavailable") }
	items, err = catalog.Plans(context.Background(), gptcontract.TestPlanCode)
	if err != nil {
		t.Fatalf("collectable failure must be filtered, got err=%v", err)
	}
	if len(items) != 0 {
		t.Fatalf("uncollectable mock query must be empty, got %+v", items)
	}
}

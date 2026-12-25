package gptrecharge

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/dujiao-next/internal/constants"
	cardsecretapp "github.com/dujiao-next/internal/modules/cardsecret/application"
	cardsecretrecharge "github.com/dujiao-next/internal/modules/cardsecret/application/recharge"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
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

type stubChildOrders struct {
	order *orderdomain.Order
	err   error
}

func (s stubChildOrders) GetByID(uint) (*orderdomain.Order, error) { return s.order, s.err }

func childOrderWithSKU(skuID uint) *orderdomain.Order {
	return &orderdomain.Order{Items: []orderdomain.OrderItem{{SKUID: skuID}}}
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

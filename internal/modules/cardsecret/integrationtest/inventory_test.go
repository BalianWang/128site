package integrationtest

import (
	"fmt"
	"testing"
	"time"

	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupInventoryDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:card_secret_inventory_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&cardsecretdomain.Secret{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

func seedInventoryCard(t *testing.T, db *gorm.DB, productID, skuID uint, status, purpose string, quarantined, deleted bool) {
	t.Helper()
	now := time.Now()
	row := cardsecretdomain.Secret{
		ProductID: productID,
		SKUID:     skuID,
		Secret:    "cipher-" + status,
		Status:    status,
		Purpose:   purpose,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if quarantined {
		row.QuarantinedAt = &now
	}
	if deleted {
		row.DeletedAt = &now
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("seed card failed: %v", err)
	}
}

func findCount(counts []cardsecretcontract.RechargeStockCount, skuID uint, status string, quarantined bool) int64 {
	for _, count := range counts {
		if count.SKUID == skuID && count.Status == status && count.Quarantined == quarantined {
			return count.Total
		}
	}
	return 0
}

// 内部卡库存汇总只统计充值用途、未软删的行：普通卡、其它商品与软删行一律不计入，
// 隔离卡单独成组（不计入可发）。这是后台"只读安全汇总"的唯一数据来源。
func TestCountRechargeBySKUIsolatesInternalCards(t *testing.T) {
	db := setupInventoryDB(t)
	store := cardsecretgormstore.New(db)

	// 充值商品的内部卡：3 张可发（其中 1 张隔离）、1 张占用、1 张已用、1 张软删。
	seedInventoryCard(t, db, 5, 11, cardsecretdomain.StatusAvailable, cardsecretdomain.PurposeRecharge, false, false)
	seedInventoryCard(t, db, 5, 11, cardsecretdomain.StatusAvailable, cardsecretdomain.PurposeRecharge, false, false)
	seedInventoryCard(t, db, 5, 11, cardsecretdomain.StatusAvailable, cardsecretdomain.PurposeRecharge, true, false)
	seedInventoryCard(t, db, 5, 11, cardsecretdomain.StatusReserved, cardsecretdomain.PurposeRecharge, false, false)
	seedInventoryCard(t, db, 5, 11, cardsecretdomain.StatusUsed, cardsecretdomain.PurposeRecharge, false, false)
	seedInventoryCard(t, db, 5, 11, cardsecretdomain.StatusAvailable, cardsecretdomain.PurposeRecharge, false, true)
	// 同商品的普通卡：不得计入内部卡库存。
	seedInventoryCard(t, db, 5, 11, cardsecretdomain.StatusAvailable, "", false, false)
	seedInventoryCard(t, db, 5, 11, cardsecretdomain.StatusUsed, "", false, false)
	// 其它商品的内部卡：跨商品不得串号。
	seedInventoryCard(t, db, 6, 11, cardsecretdomain.StatusAvailable, cardsecretdomain.PurposeRecharge, false, false)

	counts, err := store.CountRechargeBySKU(5)
	if err != nil {
		t.Fatalf("count failed: %v", err)
	}
	if got := findCount(counts, 11, cardsecretdomain.StatusAvailable, false); got != 2 {
		t.Fatalf("available want 2 got %d (%+v)", got, counts)
	}
	if got := findCount(counts, 11, cardsecretdomain.StatusAvailable, true); got != 1 {
		t.Fatalf("quarantined available want 1 got %d (%+v)", got, counts)
	}
	if got := findCount(counts, 11, cardsecretdomain.StatusReserved, false); got != 1 {
		t.Fatalf("reserved want 1 got %d (%+v)", got, counts)
	}
	if got := findCount(counts, 11, cardsecretdomain.StatusUsed, false); got != 1 {
		t.Fatalf("used want 1 got %d (%+v)", got, counts)
	}
	var total int64
	for _, count := range counts {
		total += count.Total
	}
	if total != 5 {
		t.Fatalf("only internal non-deleted cards may be counted, want 5 got %d (%+v)", total, counts)
	}
}

// 商品 ID 缺失必须报错，不能退化成"统计全表"。
func TestCountRechargeBySKURejectsEmptyProduct(t *testing.T) {
	db := setupInventoryDB(t)
	store := cardsecretgormstore.New(db)

	if _, err := store.CountRechargeBySKU(0); err == nil {
		t.Fatal("product id 0 must be rejected")
	}
}

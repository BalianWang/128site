package recharge_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretapp "github.com/dujiao-next/internal/modules/cardsecret/application"
	cardsecretrecharge "github.com/dujiao-next/internal/modules/cardsecret/application/recharge"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func setupRechargeTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:card_secret_recharge_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
	})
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

func newTestPolicy() *cardsecretrecharge.Policy {
	return cardsecretrecharge.NewPolicy(
		"unit-test-recharge-encryption-secret",
		"unit-test-recharge-fingerprint-secret",
		"v1",
	)
}

// loadSecret 绕过普通路径的用途过滤，直接读取内部卡行用于断言。
func loadSecret(t *testing.T, db *gorm.DB, id uint) *cardsecretdomain.Secret {
	t.Helper()
	var row cardsecretdomain.Secret
	if err := db.First(&row, id).Error; err != nil {
		t.Fatalf("load card %d failed: %v", id, err)
	}
	return &row
}

func newTestService(db *gorm.DB, policy *cardsecretrecharge.Policy) *cardsecretapp.Service {
	return cardsecretapp.NewService(cardsecretapp.ServiceOptions{
		Secrets:        cardsecretgormstore.New(db),
		Batches:        cardsecretgormstore.NewBatch(db),
		Transactions:   cardsecretgormstore.New(db),
		Products:       productgormstore.NewProductStore(db),
		ProductSKUs:    productgormstore.NewSKUStore(db),
		RechargePolicy: policy,
	})
}

func createRechargeProduct(t *testing.T, db *gorm.DB) (*productdomain.Product, map[string]*productdomain.ProductSKU) {
	t.Helper()
	product := &productdomain.Product{
		CategoryID:      1,
		Slug:            "gpt-recharge-product",
		TitleJSON:       jsonmap.JSON{"zh-CN": "订阅充值"},
		PriceAmount:     money.FromDecimal(decimal.NewFromInt(100)),
		PurchaseType:    constants.ProductPurchaseMember,
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		IsActive:        true,
	}
	if err := db.Create(product).Error; err != nil {
		t.Fatalf("create recharge product failed: %v", err)
	}

	codes := []string{"PLUS", "PRO5", "PRO20", "PRO50"}
	skus := make(map[string]*productdomain.ProductSKU, len(codes))
	for _, code := range codes {
		sku := &productdomain.ProductSKU{
			ProductID:   product.ID,
			SKUCode:     code,
			PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
			IsActive:    true,
		}
		if err := db.Create(sku).Error; err != nil {
			t.Fatalf("create sku %s failed: %v", code, err)
		}
		skus[code] = sku
	}
	return product, skus
}

func createOrdinaryAutoProduct(t *testing.T, db *gorm.DB) *productdomain.Product {
	t.Helper()
	product := &productdomain.Product{
		CategoryID:      1,
		Slug:            "ordinary-auto-product",
		TitleJSON:       jsonmap.JSON{"zh-CN": "普通卡密商品"},
		PriceAmount:     money.FromDecimal(decimal.NewFromInt(20)),
		PurchaseType:    constants.ProductPurchaseMember,
		FulfillmentType: constants.FulfillmentTypeAuto,
		IsActive:        true,
	}
	if err := db.Create(product).Error; err != nil {
		t.Fatalf("create ordinary product failed: %v", err)
	}
	sku := &productdomain.ProductSKU{
		ProductID:   product.ID,
		SKUCode:     productdomain.DefaultSKUCode,
		PriceAmount: money.FromDecimal(decimal.NewFromInt(20)),
		IsActive:    true,
	}
	if err := db.Create(sku).Error; err != nil {
		t.Fatalf("create ordinary sku failed: %v", err)
	}
	return product
}

func insertRechargeCards(t *testing.T, db *gorm.DB, productID, skuID uint, plaintexts []string) []cardsecretdomain.Secret {
	t.Helper()
	policy := newTestPolicy()
	rows := make([]cardsecretdomain.Secret, 0, len(plaintexts))
	now := time.Now().UTC()
	for _, plain := range plaintexts {
		normalized := cardsecretrecharge.NormalizePlaintext(plain)
		ciphertext, err := policy.Seal(normalized)
		if err != nil {
			t.Fatalf("seal %q failed: %v", plain, err)
		}
		fingerprint := policy.Fingerprint(normalized)
		keyVersion := policy.KeyVersion()
		row := cardsecretdomain.Secret{
			ProductID:   productID,
			SKUID:       skuID,
			Secret:      ciphertext,
			Status:      cardsecretdomain.StatusAvailable,
			Purpose:     cardsecretrecharge.Purpose,
			Fingerprint: &fingerprint,
			KeyVersion:  &keyVersion,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("insert recharge card %q failed: %v", plain, err)
		}
		rows = append(rows, row)
	}
	return rows
}

// TestRechargeInventory 覆盖充值内部卡密的 FIFO 预留、核销/释放、隔离与普通路径隔离。
func TestRechargeInventory(t *testing.T) {
	t.Run("fifo_takes_oldest_first", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		rows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-1001", "PLUS-1002"})
		recharge := cardsecretgormstore.NewRechargeStore(db)

		first, err := recharge.ReserveRecharge(skus["PLUS"].ID, 1001, time.Now().UTC())
		if err != nil {
			t.Fatalf("first reserve failed: %v", err)
		}
		if first != rows[0].ID {
			t.Fatalf("FIFO first reserve want card %d, got %d", rows[0].ID, first)
		}
		second, err := recharge.ReserveRecharge(skus["PLUS"].ID, 1002, time.Now().UTC())
		if err != nil {
			t.Fatalf("second reserve failed: %v", err)
		}
		if second != rows[1].ID {
			t.Fatalf("FIFO second reserve want card %d, got %d", rows[1].ID, second)
		}
	})

	t.Run("concurrent_reserve_last_card_single_winner", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		rows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-2001"})
		recharge := cardsecretgormstore.NewRechargeStore(db)

		winner, err := recharge.ReserveRecharge(skus["PLUS"].ID, 2001, time.Now().UTC())
		if err != nil {
			t.Fatalf("first reserve failed: %v", err)
		}
		if winner != rows[0].ID {
			t.Fatalf("winner want card %d, got %d", rows[0].ID, winner)
		}
		loser, err := recharge.ReserveRecharge(skus["PLUS"].ID, 2002, time.Now().UTC())
		if err != nil {
			t.Fatalf("contended reserve must not return an error: %v", err)
		}
		if loser != 0 {
			t.Fatalf("contended reserve must not allocate a second card, got %d", loser)
		}
	})

	t.Run("release_then_fifo_re_takes", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		rows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-3001", "PLUS-3002"})
		recharge := cardsecretgormstore.NewRechargeStore(db)

		first, err := recharge.ReserveRecharge(skus["PLUS"].ID, 3001, time.Now().UTC())
		if err != nil {
			t.Fatalf("reserve failed: %v", err)
		}
		if err := recharge.FinishRecharge(first, skus["PLUS"].ID, 3001, false, time.Now().UTC()); err != nil {
			t.Fatalf("release reserved card failed: %v", err)
		}
		released := loadSecret(t, db, first)
		if released.Status != cardsecretdomain.StatusAvailable || released.OrderID != nil {
			t.Fatalf("released card want available/unheld, got %+v", released)
		}

		reTake, err := recharge.ReserveRecharge(skus["PLUS"].ID, 3002, time.Now().UTC())
		if err != nil {
			t.Fatalf("re-reserve after release failed: %v", err)
		}
		if reTake != rows[0].ID {
			t.Fatalf("re-take must reuse released oldest card %d, got %d", rows[0].ID, reTake)
		}
	})

	t.Run("quarantined_card_excluded_from_allocation", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		healthy := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-4001"})
		quarantined := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-4002"})
		now := time.Now().UTC()
		if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", quarantined[0].ID).
			Update("quarantined_at", now).Error; err != nil {
			t.Fatalf("quarantine card failed: %v", err)
		}
		recharge := cardsecretgormstore.NewRechargeStore(db)

		got, err := recharge.ReserveRecharge(skus["PLUS"].ID, 4001, now)
		if err != nil {
			t.Fatalf("reserve failed: %v", err)
		}
		if got != healthy[0].ID {
			t.Fatalf("reserve must skip quarantined card, want %d got %d", healthy[0].ID, got)
		}
	})

	t.Run("finish_consume_marks_used", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		rows := insertRechargeCards(t, db, product.ID, skus["PRO5"].ID, []string{"PRO5-5001"})
		recharge := cardsecretgormstore.NewRechargeStore(db)

		cardID, err := recharge.ReserveRecharge(skus["PRO5"].ID, 5001, time.Now().UTC())
		if err != nil {
			t.Fatalf("reserve failed: %v", err)
		}
		if err := recharge.FinishRecharge(cardID, skus["PRO5"].ID, 5001, true, time.Now().UTC()); err != nil {
			t.Fatalf("consume finish failed: %v", err)
		}
		used := loadSecret(t, db, rows[0].ID)
		if used.Status != cardsecretdomain.StatusUsed {
			t.Fatalf("consumed card want used, got %s", used.Status)
		}
	})

	t.Run("finish_wrong_holder_or_sku_rejected", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		rows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-6001"})
		recharge := cardsecretgormstore.NewRechargeStore(db)

		cardID, err := recharge.ReserveRecharge(skus["PLUS"].ID, 6001, time.Now().UTC())
		if err != nil {
			t.Fatalf("reserve failed: %v", err)
		}
		// 错误持有者核销必须拒绝。
		if err := recharge.FinishRecharge(cardID, skus["PLUS"].ID, 6099, true, time.Now().UTC()); err == nil {
			t.Fatal("finish with wrong child order must be rejected")
		}
		// 错误 SKU 核销必须拒绝。
		if err := recharge.FinishRecharge(cardID, skus["PRO5"].ID, 6001, true, time.Now().UTC()); err == nil {
			t.Fatal("finish with mismatched sku must be rejected")
		}
		unchanged := loadSecret(t, db, rows[0].ID)
		if unchanged.Status != cardsecretdomain.StatusReserved || unchanged.OrderID == nil || *unchanged.OrderID != 6001 {
			t.Fatalf("rejected finish must leave card reserved by holder, got %+v", unchanged)
		}
	})

	t.Run("secrets_stored_ciphertext_only_and_decryptable_at_boundary", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		policy := newTestPolicy()
		svc := newTestService(db, policy)

		batch, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     skus["PLUS"].ID,
			Secrets:   []string{"PLUS-7001"},
			Source:    constants.CardSecretSourceManual,
		})
		if err != nil {
			t.Fatalf("import recharge batch failed: %v", err)
		}
		var row cardsecretdomain.Secret
		if err := db.Where("batch_id = ?", batch.ID).First(&row).Error; err != nil {
			t.Fatalf("load imported recharge card failed: %v", err)
		}
		if row.Secret == "PLUS-7001" {
			t.Fatal("internal card secret must not be stored as plaintext")
		}
		if row.Purpose != cardsecretrecharge.Purpose {
			t.Fatalf("purpose want %q, got %q", cardsecretrecharge.Purpose, row.Purpose)
		}
		if row.Fingerprint == nil || *row.Fingerprint == "" {
			t.Fatal("internal card must carry a fingerprint")
		}
		if row.KeyVersion == nil || *row.KeyVersion == "" {
			t.Fatal("internal card must carry a key version")
		}
		plaintext, err := policy.Open(row.Secret)
		if err != nil {
			t.Fatalf("decrypt internal card at boundary failed: %v", err)
		}
		if plaintext != "PLUS-7001" {
			t.Fatalf("decrypted plaintext want PLUS-7001, got %q", plaintext)
		}
	})

	t.Run("cross_batch_duplicate_fingerprint_rejected", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		policy := newTestPolicy()
		svc := newTestService(db, policy)

		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     skus["PLUS"].ID,
			Secrets:   []string{"PLUS-8001"},
			BatchNo:   "RECHARGE-DUP-A",
		}); err != nil {
			t.Fatalf("first recharge batch failed: %v", err)
		}
		// 跨批次重复码体必须整批拒绝，且返回类型化的重复指纹错误。
		_, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     skus["PLUS"].ID,
			Secrets:   []string{"PLUS-8001"},
			BatchNo:   "RECHARGE-DUP-B",
		})
		if !errors.Is(err, cardsecretcontract.ErrDuplicateFingerprint) {
			t.Fatalf("duplicate fingerprint across batches must return ErrDuplicateFingerprint, got %v", err)
		}

		// 指纹唯一覆盖软删行：先软删首行，同码体再次入库仍须冲突。
		firstRepo := cardsecretgormstore.New(db)
		firstIDs, err := firstRepo.ListIDs(cardsecretcontract.ListFilter{ProductID: product.ID})
		if err != nil {
			t.Fatalf("list ids failed: %v", err)
		}
		if _, err := firstRepo.BatchDeleteByIDs(firstIDs); err != nil {
			t.Fatalf("soft delete first batch failed: %v", err)
		}
		_, _, err = svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     skus["PLUS"].ID,
			Secrets:   []string{"PLUS-8001"},
			BatchNo:   "RECHARGE-DUP-C",
		})
		if !errors.Is(err, cardsecretcontract.ErrDuplicateFingerprint) {
			t.Fatalf("fingerprint uniqueness covering soft-deleted rows must return ErrDuplicateFingerprint, got %v", err)
		}
	})

	t.Run("prefix_and_sku_validation", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		otherProduct := createOrdinaryAutoProduct(t, db)
		policy := newTestPolicy()
		svc := newTestService(db, policy)

		// 错前缀：PLUS 码体进 PRO5 SKU。
		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     skus["PRO5"].ID,
			Secrets:   []string{"PLUS-9001"},
		}); err == nil {
			t.Fatal("secret prefix must match its SKU code")
		}
		// 跨商品同名 SKU：ordinary 商品没有 PLUS SKU，显式传入充值 SKU ID 必须拒绝。
		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: otherProduct.ID,
			SKUID:     skus["PLUS"].ID,
			Secrets:   []string{"PLUS-9002"},
		}); err == nil {
			t.Fatal("sku belonging to another product must be rejected")
		}
		// 未识别前缀。
		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     skus["PLUS"].ID,
			Secrets:   []string{"OTHER-9003"},
		}); err == nil {
			t.Fatal("unrecognized prefix must be rejected")
		}
	})

	t.Run("ordinary_import_rejects_reserved_prefixes", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		ordinary := createOrdinaryAutoProduct(t, db)
		svc := newTestService(db, newTestPolicy())

		for _, reserved := range []string{"PLUS-001", "PRO5-001", "PRO20-001", "PRO50-001"} {
			if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
				ProductID: ordinary.ID,
				Secrets:   []string{reserved},
			}); err == nil {
				t.Fatalf("ordinary import must reject reserved prefix %s", reserved)
			}
		}
		// 普通码体正常入库。
		batch, created, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: ordinary.ID,
			Secrets:   []string{"ORDINARY-001"},
		})
		if err != nil {
			t.Fatalf("ordinary import failed: %v", err)
		}
		if created != 1 || batch == nil {
			t.Fatalf("ordinary batch created=%d", created)
		}
	})

	// ---- 十类普通出口回归 ----

	t.Run("list_and_detail_hide_internal_cards", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		ordinary := createOrdinaryAutoProduct(t, db)
		svc := newTestService(db, newTestPolicy())

		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: ordinary.ID,
			Secrets:   []string{"ORD-LIST-001"},
		}); err != nil {
			t.Fatalf("ordinary seed failed: %v", err)
		}
		internalRows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-LIST-001"})

		items, total, err := svc.ListCardSecrets(cardsecretapp.ListCardSecretInput{Page: 1, PageSize: 20})
		if err != nil {
			t.Fatalf("list secrets failed: %v", err)
		}
		if total != 1 {
			t.Fatalf("list must expose only ordinary cards, total=%d", total)
		}
		for _, item := range items {
			if item.Purpose == cardsecretrecharge.Purpose {
				t.Fatal("list must not expose internal cards")
			}
		}

		repo := cardsecretgormstore.New(db)
		detail, err := repo.GetByID(internalRows[0].ID)
		if err != nil {
			t.Fatalf("get by id failed: %v", err)
		}
		if detail != nil {
			t.Fatal("detail read must hide internal card")
		}
		byIDs, err := repo.ListByIDs([]uint{internalRows[0].ID})
		if err != nil {
			t.Fatalf("list by ids failed: %v", err)
		}
		if len(byIDs) != 0 {
			t.Fatal("ListByIDs must hide internal cards")
		}
	})

	t.Run("export_hides_internal_cards", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		ordinary := createOrdinaryAutoProduct(t, db)
		svc := newTestService(db, newTestPolicy())

		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: ordinary.ID,
			Secrets:   []string{"ORD-EXP-001"},
		}); err != nil {
			t.Fatalf("ordinary seed failed: %v", err)
		}
		internalRows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-EXP-001"})

		content, _, err := svc.ExportCardSecrets(nil, 0, cardsecretapp.ListCardSecretInput{}, constants.ExportFormatTXT)
		if err != nil {
			t.Fatalf("export failed: %v", err)
		}
		if strings.Contains(string(content), "PLUS-EXP-001") {
			t.Fatal("export must not leak internal plaintext")
		}
		if !strings.Contains(string(content), "ORD-EXP-001") {
			t.Fatal("export must still include ordinary cards")
		}
		// 直接按内部卡 ID 导出也不得返回密文或明文。
		contentByID, _, err := svc.ExportCardSecrets([]uint{internalRows[0].ID}, 0, cardsecretapp.ListCardSecretInput{}, constants.ExportFormatTXT)
		if err == nil && strings.Contains(string(contentByID), "PLUS-EXP-001") {
			t.Fatal("export by internal id must hide internal card")
		}
	})

	t.Run("batch_status_mixed_batch_rejected_whole", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		ordinary := createOrdinaryAutoProduct(t, db)
		svc := newTestService(db, newTestPolicy())

		ordinaryBatch, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: ordinary.ID,
			Secrets:   []string{"ORD-STATUS-001"},
		})
		if err != nil {
			t.Fatalf("ordinary seed failed: %v", err)
		}
		internalRows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-STATUS-001"})
		ordinaryIDs, err := cardsecretgormstore.New(db).ListIDs(cardsecretcontract.ListFilter{BatchID: ordinaryBatch.ID})
		if err != nil {
			t.Fatalf("list ordinary ids failed: %v", err)
		}

		_, err = svc.BatchUpdateCardSecretStatus(append(ordinaryIDs, internalRows[0].ID), 0, cardsecretapp.ListCardSecretInput{}, cardsecretdomain.StatusUsed)
		if !errors.Is(err, cardsecretcontract.ErrProtectedRechargeSecret) {
			t.Fatalf("mixed batch status update must be rejected as protected, got %v", err)
		}
		ordinaryRow, _ := cardsecretgormstore.New(db).GetByID(ordinaryIDs[0])
		if ordinaryRow.Status != cardsecretdomain.StatusAvailable {
			t.Fatal("whole-batch reject must leave ordinary card untouched")
		}
		internalRow := loadSecret(t, db, internalRows[0].ID)
		if internalRow.Status != cardsecretdomain.StatusAvailable {
			t.Fatal("internal card must remain available after rejected mixed update")
		}
	})

	t.Run("batch_delete_mixed_batch_rejected_whole", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		ordinary := createOrdinaryAutoProduct(t, db)
		svc := newTestService(db, newTestPolicy())

		ordinaryBatch, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: ordinary.ID,
			Secrets:   []string{"ORD-DELETE-001"},
		})
		if err != nil {
			t.Fatalf("ordinary seed failed: %v", err)
		}
		internalRows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-DELETE-001"})
		ordinaryIDs, err := cardsecretgormstore.New(db).ListIDs(cardsecretcontract.ListFilter{BatchID: ordinaryBatch.ID})
		if err != nil {
			t.Fatalf("list ordinary ids failed: %v", err)
		}

		_, err = svc.BatchDeleteCardSecrets(append(ordinaryIDs, internalRows[0].ID), 0, cardsecretapp.ListCardSecretInput{})
		if !errors.Is(err, cardsecretcontract.ErrProtectedRechargeSecret) {
			t.Fatalf("mixed batch delete must be rejected as protected, got %v", err)
		}
		ordinaryRow, _ := cardsecretgormstore.New(db).GetByID(ordinaryIDs[0])
		if ordinaryRow == nil {
			t.Fatal("whole-batch reject must not soft-delete ordinary card")
		}
		internalRow := loadSecret(t, db, internalRows[0].ID)
		if internalRow == nil {
			t.Fatal("internal card must survive rejected mixed delete")
		}
	})

	t.Run("product_delete_leaves_internal_cards", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		internalRows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-PROD-DELETE-001"})

		repo := cardsecretgormstore.New(db)
		if err := repo.DeleteByProduct(product.ID); err != nil {
			t.Fatalf("delete by product failed: %v", err)
		}
		internalRow := loadSecret(t, db, internalRows[0].ID)
		if internalRow == nil {
			t.Fatal("product delete must not remove internal cards")
		}
	})

	t.Run("dashboard_and_public_stock_exclude_internal_cards", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		ordinary := createOrdinaryAutoProduct(t, db)
		svc := newTestService(db, newTestPolicy())

		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: ordinary.ID,
			Secrets:   []string{"ORD-STOCK-001", "ORD-STOCK-002"},
		}); err != nil {
			t.Fatalf("ordinary seed failed: %v", err)
		}
		insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-STOCK-001"})

		repo := cardsecretgormstore.New(db)
		available, err := repo.CountAvailable(ordinary.ID, 0)
		if err != nil {
			t.Fatalf("count available failed: %v", err)
		}
		if available != 2 {
			t.Fatalf("ordinary available stock want 2, got %d", available)
		}
		rechargeAvailable, err := repo.CountAvailable(product.ID, 0)
		if err != nil {
			t.Fatalf("count recharge available failed: %v", err)
		}
		if rechargeAvailable != 0 {
			t.Fatalf("public stock must exclude internal cards, got %d", rechargeAvailable)
		}
		total, avail, used, err := repo.CountByProduct(ordinary.ID, 0)
		if err != nil {
			t.Fatalf("count by product failed: %v", err)
		}
		if total != 2 || avail != 2 || used != 0 {
			t.Fatalf("ordinary counts mismatch total=%d avail=%d used=%d", total, avail, used)
		}
		stockRows, err := repo.CountStockByProductIDs([]uint{ordinary.ID, product.ID})
		if err != nil {
			t.Fatalf("count stock by product ids failed: %v", err)
		}
		for _, row := range stockRows {
			if row.ProductID == product.ID {
				t.Fatal("stock aggregation must not count internal cards")
			}
		}
	})

	t.Run("auto_ship_reserve_excludes_internal_cards", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-AUTO-001"})

		repo := cardsecretgormstore.New(db)
		rows, err := repo.ListAvailableByProductForUpdate(product.ID, skus["PLUS"].ID, 10)
		if err != nil {
			t.Fatalf("list available for update failed: %v", err)
		}
		if len(rows) != 0 {
			t.Fatal("ordinary auto-ship path must not list internal cards")
		}
		// 普通 Reserve 条件更新也不触碰内部卡。
		all, err := repo.ListAvailableByProduct(product.ID, skus["PLUS"].ID, 10)
		if err != nil {
			t.Fatalf("list available failed: %v", err)
		}
		if len(all) != 0 {
			t.Fatal("ordinary available listing must exclude internal cards")
		}
	})

	t.Run("cancel_release_excludes_internal_cards", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		internalRows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-RELEASE-001"})
		// 直接把内部卡挂到普通订单号上，模拟绕行占用。
		if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", internalRows[0].ID).
			Updates(map[string]interface{}{"status": cardsecretdomain.StatusReserved, "order_id": uint(777)}).Error; err != nil {
			t.Fatalf("simulate ordinary hold failed: %v", err)
		}

		repo := cardsecretgormstore.New(db)
		if _, err := repo.ReleaseByOrder(777); err != nil {
			t.Fatalf("release by order failed: %v", err)
		}
		internalRow := loadSecret(t, db, internalRows[0].ID)
		if internalRow.Status != cardsecretdomain.StatusReserved {
			t.Fatal("ordinary release must not release internal card, status=", internalRow.Status)
		}
	})

	t.Run("edit_internal_card_rejected", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		internalRows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-EDIT-001"})
		svc := newTestService(db, newTestPolicy())

		// 服务层口径：内部卡不可见，单卡编辑返回 ErrNotFound，而不是泄露存在性。
		_, err := svc.UpdateCardSecret(internalRows[0].ID, "PLUS-EDIT-002", cardsecretdomain.StatusAvailable)
		if !errors.Is(err, cardsecretapp.ErrNotFound) {
			t.Fatalf("editing internal card must return ErrNotFound, got %v", err)
		}
		internalRow := loadSecret(t, db, internalRows[0].ID)
		if internalRow.Secret != internalRows[0].Secret {
			t.Fatal("internal card secret ciphertext must be unchanged after rejected edit")
		}
		if internalRow.Status != cardsecretdomain.StatusAvailable {
			t.Fatal("internal card status must be unchanged after rejected edit")
		}
		if internalRow.OrderID != nil {
			t.Fatal("internal card holder must be unchanged after rejected edit")
		}
	})

	// 缺陷 26：普通卡的编辑入口必须与导入同口径拒绝内部保留前缀，否则内部前缀会
	// 混进普通库存，被普通导出与普通发货链当成内部卡处理。
	t.Run("edit_ordinary_card_rejects_reserved_prefixes", func(t *testing.T) {
		for _, prefix := range []string{"PLUS-", "PRO5-", "PRO20-", "PRO50-"} {
			db := setupRechargeTestDB(t)
			ordinary := createOrdinaryAutoProduct(t, db)
			svc := newTestService(db, newTestPolicy())

			if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
				ProductID: ordinary.ID,
				Secrets:   []string{"ORD-EDIT-ORIGIN-" + strings.TrimSuffix(prefix, "-")},
				BatchNo:   "ORD-EDIT",
			}); err != nil {
				t.Fatalf("%s: ordinary import failed: %v", prefix, err)
			}
			rows, total, err := svc.ListCardSecrets(cardsecretapp.ListCardSecretInput{ProductID: ordinary.ID, Page: 1, PageSize: 10})
			if err != nil || total != 1 || len(rows) != 1 {
				t.Fatalf("%s: list ordinary cards failed: total=%d err=%v", prefix, total, err)
			}
			before := loadSecret(t, db, rows[0].ID)

			// 用保留前缀写普通卡：必须 ErrRechargeReservedPrefix，且旧值与状态原样保留。
			_, err = svc.UpdateCardSecret(rows[0].ID, prefix+"EDITED-SECRET", cardsecretdomain.StatusUsed)
			if !errors.Is(err, cardsecretapp.ErrRechargeReservedPrefix) {
				t.Fatalf("%s: editing ordinary card with reserved prefix must be rejected, got %v", prefix, err)
			}
			after := loadSecret(t, db, rows[0].ID)
			if after.Secret != before.Secret {
				t.Fatalf("%s: reserverd-prefix edit must not overwrite secret", prefix)
			}
			if after.Status != before.Status {
				t.Fatalf("%s: reserved-prefix edit must not change status: %s -> %s", prefix, before.Status, after.Status)
			}
			if !after.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatalf("%s: reserved-prefix edit must not touch updated_at", prefix)
			}

			// 控制组：同一张卡换成普通码体必须成功，证明拒绝来自前缀而不是编辑链路本身坏了。
			if _, err := svc.UpdateCardSecret(rows[0].ID, "ORD-EDIT-REPLACED", cardsecretdomain.StatusUsed); err != nil {
				t.Fatalf("%s: ordinary secret edit must succeed, got %v", prefix, err)
			}
		}
	})

	// 前缀判定必须在归一化之后：大小写/首尾空白不得成为绕过手段。
	t.Run("edit_ordinary_card_rejects_reserved_prefix_after_normalization", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		ordinary := createOrdinaryAutoProduct(t, db)
		svc := newTestService(db, newTestPolicy())

		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: ordinary.ID,
			Secrets:   []string{"ORD-NORM-001"},
			BatchNo:   "ORD-NORM",
		}); err != nil {
			t.Fatalf("ordinary import failed: %v", err)
		}
		rows, _, err := svc.ListCardSecrets(cardsecretapp.ListCardSecretInput{ProductID: ordinary.ID, Page: 1, PageSize: 10})
		if err != nil || len(rows) != 1 {
			t.Fatalf("list ordinary cards failed: %v", err)
		}
		for _, attempt := range []string{"  PLUS-TRIMMED  ", "PRO20-PADDED"} {
			if _, err := svc.UpdateCardSecret(rows[0].ID, attempt, ""); !errors.Is(err, cardsecretapp.ErrRechargeReservedPrefix) {
				t.Fatalf("attempt %q must be rejected after normalization, got %v", attempt, err)
			}
		}
	})

	t.Run("batch_import_normal_cards_remain_listed", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		ordinary := createOrdinaryAutoProduct(t, db)
		svc := newTestService(db, newTestPolicy())

		batch, created, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: ordinary.ID,
			Secrets:   []string{"ORD-IMPORT-001", "ORD-IMPORT-002"},
			BatchNo:   "ORD-IMPORT",
		})
		if err != nil {
			t.Fatalf("ordinary batch import failed: %v", err)
		}
		if created != 2 {
			t.Fatalf("created want 2, got %d", created)
		}
		items, total, err := svc.ListBatches(ordinary.ID, 0, 1, 20)
		if err != nil {
			t.Fatalf("list batches failed: %v", err)
		}
		if total != 1 || len(items) != 1 || items[0].TotalCount != 2 {
			t.Fatalf("batch summary mismatch: %+v", items)
		}
		_ = batch
	})

	t.Run("batch_list_hides_internal_batches", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		ordinary := createOrdinaryAutoProduct(t, db)
		svc := newTestService(db, newTestPolicy())

		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     skus["PLUS"].ID,
			Secrets:   []string{"PLUS-BATCH-001"},
			BatchNo:   "RECHARGE-BATCH",
		}); err != nil {
			t.Fatalf("internal batch import failed: %v", err)
		}
		if _, _, err := svc.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: ordinary.ID,
			Secrets:   []string{"ORD-BATCH-001"},
			BatchNo:   "ORD-BATCH",
		}); err != nil {
			t.Fatalf("ordinary batch import failed: %v", err)
		}

		rechargeItems, rechargeTotal, err := svc.ListBatches(product.ID, 0, 1, 20)
		if err != nil {
			t.Fatalf("list recharge batches failed: %v", err)
		}
		if rechargeTotal != 0 || len(rechargeItems) != 0 {
			t.Fatalf("batch list must hide internal batches, total=%d items=%+v", rechargeTotal, rechargeItems)
		}
		ordinaryItems, ordinaryTotal, err := svc.ListBatches(ordinary.ID, 0, 1, 20)
		if err != nil {
			t.Fatalf("list ordinary batches failed: %v", err)
		}
		if ordinaryTotal != 1 || len(ordinaryItems) != 1 {
			t.Fatalf("ordinary batch must remain listed, total=%d items=%+v", ordinaryTotal, ordinaryItems)
		}
	})

	t.Run("concurrent_reserve_two_independent_handles_single_winner", func(t *testing.T) {
		dsn := fmt.Sprintf("file:card_secret_recharge_concurrent_%d?mode=memory&cache=shared", time.Now().UnixNano())
		db1, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
		if err != nil {
			t.Fatalf("open db1 failed: %v", err)
		}
		db2, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
		if err != nil {
			t.Fatalf("open db2 failed: %v", err)
		}
		if err := db1.AutoMigrate(
			&productdomain.Product{},
			&productdomain.ProductSKU{},
			&cardsecretdomain.Batch{},
			&cardsecretdomain.Secret{},
		); err != nil {
			t.Fatalf("auto migrate failed: %v", err)
		}
		product, skus := createRechargeProduct(t, db1)
		rows := insertRechargeCards(t, db1, product.ID, skus["PLUS"].ID, []string{"PLUS-CONC-001"})

		reserve := func(r cardsecretcontract.RechargeRepository, childID uint) (uint, error) {
			return r.ReserveRecharge(skus["PLUS"].ID, childID, time.Now().UTC())
		}
		r1 := cardsecretgormstore.NewRechargeStore(db1)
		r2 := cardsecretgormstore.NewRechargeStore(db2)

		var wg sync.WaitGroup
		type reserveResult struct {
			id  uint
			err error
		}
		results := make(chan reserveResult, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			id, err := reserve(r1, 7101)
			results <- reserveResult{id: id, err: err}
		}()
		go func() {
			defer wg.Done()
			id, err := reserve(r2, 7102)
			results <- reserveResult{id: id, err: err}
		}()
		wg.Wait()
		close(results)

		winners := make([]uint, 0, 2)
		for res := range results {
			if res.err != nil {
				t.Fatalf("concurrent reserve returned error: %v", res.err)
			}
			if res.id != 0 {
				winners = append(winners, res.id)
			}
		}
		if len(winners) != 1 {
			t.Fatalf("exactly one winner expected, winners=%v", winners)
		}
		if winners[0] != rows[0].ID {
			t.Fatalf("winner want card %d, got %d", rows[0].ID, winners[0])
		}
		row := loadSecret(t, db1, rows[0].ID)
		if row.OrderID == nil || (*row.OrderID != 7101 && *row.OrderID != 7102) {
			t.Fatalf("holder must belong to the winning child, order_id=%v", row.OrderID)
		}
		if row.Status != cardsecretdomain.StatusReserved {
			t.Fatalf("winner card status want reserved, got %s", row.Status)
		}
	})
}

// staleSKURepository 返回事务外读到的旧快照，模拟"导入已读完 SKU、改绑随后提交"的交错窗口。
// 真实仓储在事务内加锁重读，因此旧快照只能出现在事务之外。
type staleSKURepository struct {
	productID uint
	stale     productdomain.ProductSKU
}

func (r *staleSKURepository) ListByProduct(productID uint, includeInactive bool) ([]productdomain.ProductSKU, error) {
	return []productdomain.ProductSKU{r.stale}, nil
}

func (r *staleSKURepository) GetByID(id uint) (*productdomain.ProductSKU, error) {
	sku := r.stale
	return &sku, nil
}

func (r *staleSKURepository) GetByProductAndCode(productID uint, skuCode string) (*productdomain.ProductSKU, error) {
	sku := r.stale
	return &sku, nil
}

// staleProductRepository 返回事务外读到的旧商品快照，模拟"导入已读完商品用途、切换随后提交"。
type staleProductRepository struct {
	stale productdomain.Product
}

func (r *staleProductRepository) GetByID(id string) (*productdomain.Product, error) {
	product := r.stale
	return &product, nil
}

// TestRechargeImportRebindRace 覆盖缺陷 27：首批入库与套餐改绑必须互斥，交错执行必有一方失败。
func TestRechargeImportRebindRace(t *testing.T) {
	t.Run("import_after_rebind_is_rejected_by_locked_reread", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		// 事务外快照：PRO5 套餐。
		stale := *skus["PRO5"]
		// 无库存期间同一 SKU 被改成 PRO50 编码（改绑守卫在有库存时才拦，此时放行）。
		// 先把同商品下的 PRO50 行彻底删除，避免撞 (product_id, sku_code) 唯一索引。
		if err := db.Unscoped().Delete(&productdomain.ProductSKU{}, skus["PRO50"].ID).Error; err != nil {
			t.Fatalf("drop PRO50 sku failed: %v", err)
		}
		if err := db.Model(&productdomain.ProductSKU{}).
			Where("id = ?", skus["PRO5"].ID).
			Update("sku_code", "PRO50").Error; err != nil {
			t.Fatalf("rebind sku failed: %v", err)
		}

		service := cardsecretapp.NewService(cardsecretapp.ServiceOptions{
			Secrets:        cardsecretgormstore.New(db),
			Batches:        cardsecretgormstore.NewBatch(db),
			Transactions:   cardsecretgormstore.New(db),
			Products:       productgormstore.NewProductStore(db),
			ProductSKUs:    &staleSKURepository{productID: product.ID, stale: stale},
			RechargePolicy: newTestPolicy(),
		})

		_, _, err := service.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     stale.ID,
			Secrets:   []string{"PRO5-RACE-0001"},
		})
		if !errors.Is(err, cardsecretapp.ErrInvalid) {
			t.Fatalf("stale PRO5 import into rebound PRO50 sku must be rejected as invalid input, got %v", err)
		}
		var secrets, batches int64
		db.Model(&cardsecretdomain.Secret{}).Count(&secrets)
		db.Model(&cardsecretdomain.Batch{}).Count(&batches)
		if secrets != 0 || batches != 0 {
			t.Fatalf("rejected import must write nothing, secrets=%d batches=%d", secrets, batches)
		}
		// 编码仍是改绑后的值，证明拒绝发生在写入之前而不是回滚了一半。
		var rebound productdomain.ProductSKU
		if err := db.First(&rebound, skus["PRO5"].ID).Error; err != nil {
			t.Fatalf("reload sku failed: %v", err)
		}
		if rebound.SKUCode != "PRO50" {
			t.Fatalf("sku code must stay rebound to PRO50, got %q", rebound.SKUCode)
		}
		// 控制组：同一 SKU 换成改绑后编码对应的码体必须成功，证明拒绝来自前缀与编码不一致，
		// 而不是链路本身坏了。这里换用真实仓储（事务内外都读库），与生产装配一致。
		control := cardsecretapp.NewService(cardsecretapp.ServiceOptions{
			Secrets:        cardsecretgormstore.New(db),
			Batches:        cardsecretgormstore.NewBatch(db),
			Transactions:   cardsecretgormstore.New(db),
			Products:       productgormstore.NewProductStore(db),
			ProductSKUs:    productgormstore.NewSKUStore(db),
			RechargePolicy: newTestPolicy(),
		})
		if _, created, ok := control.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     stale.ID,
			Secrets:   []string{"PRO50-RACE-0002"},
		}); ok != nil || created != 1 {
			t.Fatalf("control import into rebound sku must succeed, created=%d err=%v", created, ok)
		}
	})

	t.Run("import_after_fulfillment_switch_is_rejected", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		stale := *skus["PLUS"]
		if err := db.Model(&productdomain.Product{}).
			Where("id = ?", product.ID).
			Update("fulfillment_type", constants.FulfillmentTypeAuto).Error; err != nil {
			t.Fatalf("switch fulfillment failed: %v", err)
		}

		service := cardsecretapp.NewService(cardsecretapp.ServiceOptions{
			Secrets:        cardsecretgormstore.New(db),
			Batches:        cardsecretgormstore.NewBatch(db),
			Transactions:   cardsecretgormstore.New(db),
			Products:       &staleProductRepository{stale: *product},
			ProductSKUs:    &staleSKURepository{productID: product.ID, stale: stale},
			RechargePolicy: newTestPolicy(),
		})

		_, _, err := service.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     stale.ID,
			Secrets:   []string{"PLUS-RACE-0001"},
		})
		if !errors.Is(err, cardsecretapp.ErrProductSKUInvalid) {
			t.Fatalf("import into product switched away from recharge must be rejected, got %v", err)
		}
		var secrets int64
		db.Model(&cardsecretdomain.Secret{}).Count(&secrets)
		if secrets != 0 {
			t.Fatalf("rejected import must write nothing, secrets=%d", secrets)
		}
	})

	t.Run("prefix_mismatch_is_reported_as_invalid_input", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		service := cardsecretapp.NewService(cardsecretapp.ServiceOptions{
			Secrets:        cardsecretgormstore.New(db),
			Batches:        cardsecretgormstore.NewBatch(db),
			Transactions:   cardsecretgormstore.New(db),
			Products:       productgormstore.NewProductStore(db),
			ProductSKUs:    productgormstore.NewSKUStore(db),
			RechargePolicy: newTestPolicy(),
		})
		// 码体前缀与套餐编码不符属于入参问题，必须报 400 口径的 ErrInvalid，
		// 不能压成 ErrCreateFailed（那样 HTTP 层会落 500）。
		if _, _, err := service.CreateCardSecretBatch(cardsecretapp.CreateCardSecretBatchInput{
			ProductID: product.ID,
			SKUID:     skus["PRO5"].ID,
			Secrets:   []string{"PLUS-WRONG-0001"},
		}); !errors.Is(err, cardsecretapp.ErrInvalid) {
			t.Fatalf("prefix mismatch must be ErrInvalid, got %v", err)
		}
	})

	t.Run("locked_reread_uses_fresh_row_not_pre_tx_snapshot", func(t *testing.T) {
		db := setupRechargeTestDB(t)
		product, skus := createRechargeProduct(t, db)
		store := cardsecretgormstore.New(db)
		lockedProduct, lockedSKUs, err := store.LockProductSKUs(product.ID)
		if err != nil {
			t.Fatalf("lock read failed: %v", err)
		}
		if lockedProduct.ID != product.ID || strings.TrimSpace(lockedProduct.FulfillmentType) != constants.FulfillmentTypeGPTRecharge {
			t.Fatalf("locked read must return the recharge product, got id=%d type=%q", lockedProduct.ID, lockedProduct.FulfillmentType)
		}
		if len(lockedSKUs) != len(skus) {
			t.Fatalf("locked read want %d skus, got %d", len(skus), len(lockedSKUs))
		}
		if err := db.Unscoped().Delete(&productdomain.ProductSKU{}, skus["PRO50"].ID).Error; err != nil {
			t.Fatalf("drop PRO50 sku failed: %v", err)
		}
		if err := db.Model(&productdomain.ProductSKU{}).
			Where("id = ?", skus["PRO20"].ID).
			Update("sku_code", "PRO50").Error; err != nil {
			t.Fatalf("rebind sku failed: %v", err)
		}
		_, lockedAgain, err := store.LockProductSKUs(product.ID)
		if err != nil {
			t.Fatalf("second lock read failed: %v", err)
		}
		for i := range lockedAgain {
			if lockedAgain[i].ID == skus["PRO20"].ID && lockedAgain[i].SKUCode != "PRO50" {
				t.Fatalf("locked read must see committed rebind, got %q", lockedAgain[i].SKUCode)
			}
		}
	})
}

// 预留卡的两个视角必须分开：完整占卡关系（含隔离）供关单/退款判断"占了几张"，
// 可发视角（排除隔离）供发卡/交付使用。混用会隐藏隔离卡，让关单零张回滚、
// 退款按无占卡处理、或在"隔离 + 正常"时把两张误判成唯一一张（缺陷 N14）。
func TestRechargeStoreReservedListsSplitByQuarantine(t *testing.T) {
	db := setupRechargeTestDB(t)
	product, skus := createRechargeProduct(t, db)
	rows := insertRechargeCards(t, db, product.ID, skus["PLUS"].ID, []string{"PLUS-5001-AAAA", "PLUS-5002-BBBB"})
	store := cardsecretgormstore.NewRechargeStore(db)
	childID := uint(4321)
	now := time.Now().UTC().Truncate(time.Second)
	quarantined := rows[0]
	for _, row := range rows {
		if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", row.ID).
			Updates(map[string]any{"status": cardsecretdomain.StatusReserved, "order_id": childID, "reserved_at": now}).Error; err != nil {
			t.Fatalf("reserve card %d failed: %v", row.ID, err)
		}
	}
	if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", quarantined.ID).
		Update("quarantined_at", now).Error; err != nil {
		t.Fatalf("quarantine card failed: %v", err)
	}

	all, err := store.ListReservedByChildOrderID(childID)
	if err != nil {
		t.Fatalf("list all reserved failed: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("complete reservation view must include quarantined card, got %d", len(all))
	}
	releasable, err := store.ListReleasableReservedByChildOrderID(childID)
	if err != nil {
		t.Fatalf("list releasable reserved failed: %v", err)
	}
	if len(releasable) != 1 || releasable[0].ID == quarantined.ID {
		t.Fatalf("releasable view must exclude quarantined card only, got %+v", releasable)
	}
}

package migrations

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cartdomain "github.com/dujiao-next/internal/modules/cart/domain"
	gptrechargecontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptrechargedomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	externalidentitydomain "github.com/dujiao-next/internal/modules/identity/externalidentity/domain"

	categorydomain "github.com/dujiao-next/internal/modules/catalog/category/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	procurementdomain "github.com/dujiao-next/internal/modules/procurement/domain"
	settingsstore "github.com/dujiao-next/internal/modules/settings/infrastructure/gormstore"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	manualStockRemainingMigrationSettingKey         = "migration/manual_stock_remaining_v1"
	skuMigrationSettingKey                          = "migration/product_sku_v1"
	categoryParentMigrationSettingKey               = "migration/category_parent_v1"
	paymentProviderBepusdtRenameMigrationSettingKey = "migration/payment_provider_bepusdt_rename_v1"
	paymentChannelBepusdtConfigMigrationSettingKey  = "migration/payment_channel_bepusdt_config_v2"
	paymentFeePolicyMigrationSettingKey             = "migration/payment_fee_policy_v1"
	orderRefundPaymentFeeMigrationSettingKey        = "migration/order_refund_payment_fee_v1"
	orderItemOriginalPriceMigrationKey              = "migration/order_item_original_price_v1"
	productAffiliateRateMigrationKey                = "migration/product_affiliate_rate_v1"
	manualStockUnlimitedValue                       = -1
	cartProductForeignKeyConstraint                 = "fk_cart_items_product"
	cartSKUForeignKeyConstraint                     = "fk_cart_items_sku"
	procurementOrderForeignKeyConstraint            = "fk_procurement_orders_local_order"
	supersededProcurementOrderForeignKeyConstraint  = "fk_procurement_orders_local_order_reference"
	userOAuthIdentityUserProviderUniqueIndex        = "idx_user_oauth_identity_user_provider"
)

type userOAuthIdentityUserProviderIndexSchema struct {
	UserID   uint   `gorm:"uniqueIndex:idx_user_oauth_identity_user_provider"`
	Provider string `gorm:"uniqueIndex:idx_user_oauth_identity_user_provider"`
}

type namedIndexMigrator interface {
	HasIndex(value interface{}, name string) bool
	CreateIndex(value interface{}, name string) error
}

func (userOAuthIdentityUserProviderIndexSchema) TableName() string {
	return "user_oauth_identities"
}

type cartItemConstraintSchema struct {
	cartdomain.Item
	Product *cartProductReference    `gorm:"foreignKey:ProductID;references:ID;constraint:fk_cart_items_product"`
	SKU     *cartProductSKUReference `gorm:"foreignKey:SKUID;references:ID;constraint:fk_cart_items_sku"`
}

func (cartItemConstraintSchema) TableName() string { return "cart_items" }

type cartProductReference struct {
	ID uint `gorm:"primarykey"`
}

func (cartProductReference) TableName() string { return "products" }

type cartProductSKUReference struct {
	ID uint `gorm:"primarykey"`
}

func (cartProductSKUReference) TableName() string { return "product_skus" }

func ensureCartForeignKeyConstraints() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}
	migrator := gormdb.DB.Migrator()
	missing := make([]struct {
		name     string
		relation string
	}, 0, 2)
	for _, constraint := range []struct {
		name     string
		relation string
	}{
		{name: cartProductForeignKeyConstraint, relation: "Product"},
		{name: cartSKUForeignKeyConstraint, relation: "SKU"},
	} {
		if migrator.HasConstraint(&cartItemConstraintSchema{}, constraint.name) {
			continue
		}
		missing = append(missing, constraint)
	}
	if len(missing) > 0 {
		if err := validateCartForeignKeyReferences(); err != nil {
			return err
		}
		for _, constraint := range missing {
			if err := migrator.CreateConstraint(&cartItemConstraintSchema{}, constraint.relation); err != nil {
				return err
			}
		}
	}

	// SQLite 通过重建表来增加外键，重建过程不会保留原表索引。
	// 即使外键已经存在也要执行，以修复曾被旧迁移版本移除的索引。
	return gormdb.DB.AutoMigrate(&cartdomain.Item{})
}

func validateCartForeignKeyReferences() error {
	for _, reference := range []struct {
		constraint string
		table      string
		column     string
	}{
		{constraint: cartProductForeignKeyConstraint, table: "products", column: "product_id"},
		{constraint: cartSKUForeignKeyConstraint, table: "product_skus", column: "sku_id"},
	} {
		var orphanCount int64
		query := fmt.Sprintf(
			"SELECT COUNT(*) FROM cart_items AS cart LEFT JOIN %s AS target ON target.id = cart.%s WHERE target.id IS NULL",
			reference.table,
			reference.column,
		)
		if err := gormdb.DB.Raw(query).Scan(&orphanCount).Error; err != nil {
			return err
		}
		if orphanCount > 0 {
			return fmt.Errorf(
				"cannot create %s: %d cart_items rows reference missing %s",
				reference.constraint,
				orphanCount,
				reference.table,
			)
		}
	}
	return nil
}

func ensureProcurementOrderForeignKeyConstraint() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}
	migrator := gormdb.DB.Migrator()
	if migrator.HasConstraint(&procurementdomain.Order{}, supersededProcurementOrderForeignKeyConstraint) {
		if err := migrator.DropConstraint(&procurementdomain.Order{}, supersededProcurementOrderForeignKeyConstraint); err != nil {
			return err
		}
	}
	if !migrator.HasConstraint(&procurementdomain.Order{}, procurementOrderForeignKeyConstraint) {
		if err := migrator.CreateConstraint(&procurementdomain.Order{}, "LocalOrderReference"); err != nil {
			return err
		}
	}

	// SQLite 的 DropConstraint/CreateConstraint 都可能重建表并丢失索引。
	// 无条件同步模型索引，同时让已经运行过旧迁移的数据库可以自愈。
	return gormdb.DB.AutoMigrate(&procurementdomain.Order{})
}

// ensureManualStockRemainingMigration 将历史“总量库存”迁移为“剩余库存”语义，仅执行一次。
func ensureManualStockRemainingMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	var marker settingsstore.SettingRecord
	if err := gormdb.DB.First(&marker, "key = ?", manualStockRemainingMigrationSettingKey).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	} else if migrationDone(marker.ValueJSON) {
		return nil
	}

	return gormdb.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&productdomain.Product{}).
			Where("deleted_at IS NULL AND manual_stock_total >= ?", manualStockUnlimitedValue+1).
			Update("manual_stock_total",
				gorm.Expr("CASE WHEN (manual_stock_total - manual_stock_locked - manual_stock_sold) < 0 THEN 0 ELSE (manual_stock_total - manual_stock_locked - manual_stock_sold) END")).
			Error; err != nil {
			return err
		}

		if err := tx.Model(&productdomain.ProductSKU{}).
			Where("deleted_at IS NULL AND manual_stock_total >= ?", manualStockUnlimitedValue+1).
			Update("manual_stock_total",
				gorm.Expr("CASE WHEN (manual_stock_total - manual_stock_locked - manual_stock_sold) < 0 THEN 0 ELSE (manual_stock_total - manual_stock_locked - manual_stock_sold) END")).
			Error; err != nil {
			return err
		}

		marker := settingsstore.SettingRecord{
			Key: manualStockRemainingMigrationSettingKey,
			ValueJSON: jsonmap.JSON{
				"done":        true,
				"migrated_at": time.Now().UTC().Format(time.RFC3339),
			},
		}
		return tx.Save(&marker).Error
	})
}

func migrationDone(value jsonmap.JSON) bool {
	if len(value) == 0 {
		return false
	}
	done, ok := value["done"]
	if !ok {
		return false
	}
	flag, ok := done.(bool)
	return ok && flag
}

// ensurePaymentFeePolicyMigration 为升级前的支付记录补充不可变手续费策略快照。
// 旧版本只在 fee_amount 中记录手续费，且实际向用户加收，因此非零记录明确标为 legacy。
func ensurePaymentFeePolicyMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	var marker settingsstore.SettingRecord
	if err := gormdb.DB.First(&marker, "key = ?", paymentFeePolicyMigrationSettingKey).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	} else if migrationDone(marker.ValueJSON) {
		return nil
	}

	return gormdb.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&paymentdomain.Payment{}).
			Where("fee_amount > 0 AND (fee_policy IS NULL OR fee_policy = '' OR fee_policy = ?)", constants.PaymentFeePolicyNone).
			Update("fee_policy", constants.PaymentFeePolicyLegacyCustomerSurcharge).Error; err != nil {
			return err
		}
		if err := tx.Model(&paymentdomain.Payment{}).
			Where("fee_amount = 0 AND (fee_policy IS NULL OR fee_policy = '')").
			Update("fee_policy", constants.PaymentFeePolicyNone).Error; err != nil {
			return err
		}

		marker := settingsstore.SettingRecord{
			Key: paymentFeePolicyMigrationSettingKey,
			ValueJSON: jsonmap.JSON{
				"done":        true,
				"migrated_at": time.Now().UTC().Format(time.RFC3339),
			},
		}
		return tx.Save(&marker).Error
	})
}

// ensurePaymentAttemptKeyMigration 为支付记录补齐充值尝试唯一键。普通支付保持
// NULL，充值尝试的键与 gateway_order_no、out_trade_no 逐字相同。建唯一索引前
// 预检历史 RGP 保留前缀是否已有重复单号，避免唯一索引在存量数据上静默收敛失败。
func ensurePaymentAttemptKeyMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	type duplicateGatewayNo struct {
		GatewayOrderNo string
		Count          int64
	}
	var duplicates []duplicateGatewayNo
	if err := gormdb.DB.Model(&paymentdomain.Payment{}).
		Where("gateway_order_no LIKE ?", "RGP-%").
		Select("gateway_order_no, COUNT(*) AS count").
		Group("gateway_order_no").
		Having("COUNT(*) > 1").
		Scan(&duplicates).Error; err != nil {
		return err
	}
	if len(duplicates) > 0 {
		return fmt.Errorf("cannot add payment_attempt_key: %d duplicate RGP gateway order no(s); inspect SELECT id, gateway_order_no FROM payments WHERE gateway_order_no LIKE 'RGP-%%'", len(duplicates))
	}
	return gormdb.DB.AutoMigrate(&paymentdomain.Payment{})
}

// 充值资金不变量的 DB 级唯一索引。这三条把"一笔支付只在唯一尝试上入账""一个父单
// 至多一条有效实收""一条收款行只被一次退款认领"从应用层约定升级为数据库强制：
// 应用层 if 无法覆盖并发与未来改动，索引可以。三条都是部分唯一索引，SQLite 与
// PostgreSQL 均支持；若历史数据已违反，迁移直接失败并给出排查 SQL，不做静默放宽。
const (
	rechargeReceiptAttributedOrderIndex = "uk_gpt_receipts_attributed_order"
	rechargeReceiptRefundRequestIndex   = "uk_gpt_receipts_refund_request"
	rechargePaymentGatewayOrderIndex    = "uk_payments_gateway_order_attempt"
)

func ensureRechargeMoneyInvariantIndexesMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}
	db := gormdb.DB

	type duplicateRow struct {
		Key   uint
		Count int64
	}
	checks := []struct {
		query string
		label string
		hint  string
	}{
		{
			query: "SELECT order_id AS key, COUNT(*) AS count FROM gpt_recharge_receipts " +
				"WHERE disposition = 'attributed' AND deleted_at IS NULL AND order_id IS NOT NULL " +
				"GROUP BY order_id HAVING COUNT(*) > 1",
			label: "父单存在多条 attributed 实收行",
			hint:  "inspect with SELECT id,order_id,channel_trade_no,amount,created_at FROM gpt_recharge_receipts WHERE order_id IN (SELECT order_id FROM gpt_recharge_receipts WHERE disposition='attributed' AND deleted_at IS NULL GROUP BY order_id HAVING COUNT(*)>1)",
		},
		{
			query: "SELECT COUNT(*) AS count FROM gpt_recharge_receipts WHERE refund_request_no IS NOT NULL AND deleted_at IS NULL GROUP BY refund_request_no HAVING COUNT(*) > 1",
			label: "退款请求号被多条收款行共用",
			hint:  "inspect with SELECT refund_request_no,COUNT(*) FROM gpt_recharge_receipts WHERE refund_request_no IS NOT NULL GROUP BY refund_request_no HAVING COUNT(*)>1",
		},
		{
			query: "SELECT COUNT(*) AS count FROM payments WHERE payment_attempt_key IS NOT NULL AND deleted_at IS NULL GROUP BY gateway_order_no HAVING COUNT(*) > 1",
			label: "充值尝试共享同一 gateway_order_no",
			hint:  "inspect with SELECT gateway_order_no,COUNT(*) FROM payments WHERE payment_attempt_key IS NOT NULL GROUP BY gateway_order_no HAVING COUNT(*)>1",
		},
	}
	for _, check := range checks {
		var duplicates []duplicateRow
		if err := db.Raw(check.query).Scan(&duplicates).Error; err != nil {
			return err
		}
		if len(duplicates) > 0 {
			return fmt.Errorf("cannot enforce recharge money invariant indexes: %s (%d group(s)); %s", check.label, len(duplicates), check.hint)
		}
	}

	statements := []string{
		"CREATE UNIQUE INDEX IF NOT EXISTS " + rechargeReceiptAttributedOrderIndex +
			" ON gpt_recharge_receipts(order_id) WHERE disposition = 'attributed' AND deleted_at IS NULL",
		"CREATE UNIQUE INDEX IF NOT EXISTS " + rechargeReceiptRefundRequestIndex +
			" ON gpt_recharge_receipts(refund_request_no) WHERE refund_request_no IS NOT NULL AND deleted_at IS NULL",
		"CREATE UNIQUE INDEX IF NOT EXISTS " + rechargePaymentGatewayOrderIndex +
			" ON payments(gateway_order_no) WHERE payment_attempt_key IS NOT NULL AND deleted_at IS NULL",
	}
	for _, statement := range statements {
		if err := db.Exec(statement).Error; err != nil {
			return fmt.Errorf("create recharge money invariant index failed: %w (statement: %s)", err, statement)
		}
	}
	return nil
}

// ensureOrderRefundPaymentFeeMigration backfills manual refunds created before
// the per-refund accounting flag existed. Only merchant-absorbed fee snapshots
// are considered; legacy customer surcharges remain outside merchant costs.
func ensureOrderRefundPaymentFeeMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	var marker settingsstore.SettingRecord
	if err := gormdb.DB.First(&marker, "key = ?", orderRefundPaymentFeeMigrationSettingKey).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	} else if migrationDone(marker.ValueJSON) {
		return nil
	}

	return gormdb.DB.Transaction(func(tx *gorm.DB) error {
		var payments []paymentdomain.Payment
		if err := tx.Where(
			"deleted_at IS NULL AND status = ? AND provider_type <> ? AND fee_policy = ? AND fee_amount > 0 AND (exception_code IS NULL OR exception_code = '')",
			constants.PaymentStatusSuccess,
			constants.PaymentProviderWallet,
			constants.PaymentFeePolicyMerchantAbsorbed,
		).Find(&payments).Error; err != nil {
			return err
		}

		type paymentFeeSnapshot struct {
			Amount decimal.Decimal
			Fee    decimal.Decimal
		}
		paymentFees := make(map[uint]paymentFeeSnapshot)
		for _, payment := range payments {
			amount := payment.Amount.Decimal.Round(2)
			fee := payment.FeeAmount.Decimal.Round(2)
			if amount.LessThanOrEqual(decimal.Zero) || fee.LessThanOrEqual(decimal.Zero) {
				continue
			}
			snapshot := paymentFees[payment.OrderID]
			snapshot.Amount = snapshot.Amount.Add(amount)
			snapshot.Fee = snapshot.Fee.Add(fee)
			paymentFees[payment.OrderID] = snapshot
		}

		var records []orderdomain.OrderRefundRecord
		if err := tx.Where("deleted_at IS NULL AND type = ?", constants.OrderRefundTypeManual).
			Order("created_at ASC, id ASC").
			Find(&records).Error; err != nil {
			return err
		}
		orderIDs := make([]uint, 0, len(records))
		seenOrderIDs := make(map[uint]struct{}, len(records))
		for _, record := range records {
			if _, exists := seenOrderIDs[record.OrderID]; exists {
				continue
			}
			seenOrderIDs[record.OrderID] = struct{}{}
			orderIDs = append(orderIDs, record.OrderID)
		}
		type refundOrder struct {
			ID       uint
			ParentID *uint
		}
		var orders []refundOrder
		if len(orderIDs) > 0 {
			if err := tx.Model(&orderdomain.Order{}).
				Select("id", "parent_id").
				Where("deleted_at IS NULL AND id IN ?", orderIDs).
				Find(&orders).Error; err != nil {
				return err
			}
		}
		rootByOrderID := make(map[uint]uint, len(orders))
		for _, order := range orders {
			rootID := order.ID
			if order.ParentID != nil && *order.ParentID > 0 {
				rootID = *order.ParentID
			}
			rootByOrderID[order.ID] = rootID
		}

		type refundFeeState struct {
			Principal decimal.Decimal
			Fee       decimal.Decimal
		}
		states := make(map[uint]refundFeeState)
		migratedCount := 0
		for _, record := range records {
			rootID := rootByOrderID[record.OrderID]
			snapshot, exists := paymentFees[rootID]
			if !exists {
				continue
			}
			state := states[rootID]
			feeRefunded := orderdomain.CalculatePaymentFeeRefundAmount(
				snapshot.Amount,
				snapshot.Fee,
				state.Principal,
				state.Fee,
				record.Amount.Decimal,
			)
			if err := tx.Model(&orderdomain.OrderRefundRecord{}).
				Where("id = ?", record.ID).
				Updates(map[string]interface{}{
					"payment_fee_refunded":        true,
					"payment_fee_refunded_amount": money.FromDecimal(feeRefunded),
				}).Error; err != nil {
				return err
			}
			state.Principal = state.Principal.Add(record.Amount.Decimal)
			if state.Principal.GreaterThan(snapshot.Amount) {
				state.Principal = snapshot.Amount
			}
			state.Fee = state.Fee.Add(feeRefunded)
			states[rootID] = state
			migratedCount++
		}

		migrationMarker := settingsstore.SettingRecord{
			Key: orderRefundPaymentFeeMigrationSettingKey,
			ValueJSON: jsonmap.JSON{
				"done":           true,
				"migrated_at":    time.Now().UTC().Format(time.RFC3339),
				"migrated_count": migratedCount,
			},
		}
		return tx.Save(&migrationMarker).Error
	})
}

// ensureOrderItemOriginalPriceMigration 为历史订单项回填原价快照。
// 历史数据没有真实原价，只能以当时已记录的 unit_price/total_price 作为兼容回填。
func ensureOrderItemOriginalPriceMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	var marker settingsstore.SettingRecord
	if err := gormdb.DB.First(&marker, "key = ?", orderItemOriginalPriceMigrationKey).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	} else if migrationDone(marker.ValueJSON) {
		return nil
	}

	return gormdb.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&orderdomain.OrderItem{}).
			Where("original_unit_price = 0").
			Update("original_unit_price", gorm.Expr("unit_price")).
			Error; err != nil {
			return err
		}
		if err := tx.Model(&orderdomain.OrderItem{}).
			Where("original_total_price = 0").
			Update("original_total_price", gorm.Expr("total_price")).
			Error; err != nil {
			return err
		}

		marker := settingsstore.SettingRecord{
			Key: orderItemOriginalPriceMigrationKey,
			ValueJSON: jsonmap.JSON{
				"done":        true,
				"migrated_at": time.Now().UTC().Format(time.RFC3339),
			},
		}
		return tx.Save(&marker).Error
	})
}

// ensureProductAffiliateRateMigration 把旧的“是否参与返利”布尔开关迁移为商品级返利比例。
//
// 旧语义 → 新语义：
//   - is_affiliate_enabled = true  → affiliate_rate_percent 保持 NULL（跟随全站比例）
//   - is_affiliate_enabled = false → affiliate_rate_percent = 0（不参与返利）
//
// 必须只执行一次：旧列在已有库中会保留且默认 false，重复执行会把迁移后新建的商品误改为“不参与”。
// 全新安装没有旧列，直接写入标记。
func ensureProductAffiliateRateMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	var marker settingsstore.SettingRecord
	if err := gormdb.DB.First(&marker, "key = ?", productAffiliateRateMigrationKey).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	} else if migrationDone(marker.ValueJSON) {
		return nil
	}

	return gormdb.DB.Transaction(func(tx *gorm.DB) error {
		if tx.Migrator().HasColumn(&productdomain.Product{}, "is_affiliate_enabled") {
			if err := tx.Model(&productdomain.Product{}).
				Where("is_affiliate_enabled = ? AND affiliate_rate_percent IS NULL", false).
				Update("affiliate_rate_percent", 0).
				Error; err != nil {
				return err
			}
		}

		marker := settingsstore.SettingRecord{
			Key: productAffiliateRateMigrationKey,
			ValueJSON: jsonmap.JSON{
				"done":        true,
				"migrated_at": time.Now().UTC().Format(time.RFC3339),
			},
		}
		return tx.Save(&marker).Error
	})
}

// migrateCartSKUUniqueIndex 迁移购物车唯一索引为 user_id + product_id + sku_id 维度。
func migrateCartSKUUniqueIndex() error {
	migrator := gormdb.DB.Migrator()

	// 历史唯一索引会阻止同一商品不同 SKU 共存，迁移时必须移除。
	if migrator.HasIndex(&cartdomain.Item{}, "idx_cart_user_product") {
		if err := migrator.DropIndex(&cartdomain.Item{}, "idx_cart_user_product"); err != nil {
			return err
		}
	}

	if !migrator.HasIndex(&cartdomain.Item{}, "idx_cart_user_product_sku") {
		if err := migrator.CreateIndex(&cartdomain.Item{}, "idx_cart_user_product_sku"); err != nil {
			return err
		}
	}
	return nil
}

// ensureUserOAuthIdentityUserProviderUniqueIndex makes one provider binding per
// user a database invariant. Historical duplicates are real login credentials,
// including rows that legacy GetByUserProvider(...).First(...) hid from the UI,
// so startup fails with an explicit preflight diagnostic rather than revoking
// any credential automatically.
func ensureUserOAuthIdentityUserProviderUniqueIndex() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}
	migrator := gormdb.DB.Migrator()
	if migrator.HasIndex(&userOAuthIdentityUserProviderIndexSchema{}, userOAuthIdentityUserProviderUniqueIndex) {
		return nil
	}

	type duplicateGroup struct {
		UserID   uint
		Provider string
		Count    int64
	}
	var groups []duplicateGroup
	if err := gormdb.DB.Model(&externalidentitydomain.Identity{}).
		Select("user_id, provider, COUNT(*) AS count").
		Group("user_id, provider").
		Having("COUNT(*) > 1").
		Order("user_id ASC, provider ASC").
		Scan(&groups).Error; err != nil {
		return err
	}
	if len(groups) > 0 {
		sample := groups[0]
		return fmt.Errorf(
			"cannot create %s: found %d duplicate user/provider group(s); "+
				"first group user_id=%d provider=%q count=%d; "+
				"inspect with SELECT id,user_id,provider,provider_user_id,username,created_at "+
				"FROM user_oauth_identities WHERE (user_id,provider) IN "+
				"(SELECT user_id,provider FROM user_oauth_identities GROUP BY user_id,provider HAVING COUNT(*)>1) "+
				"ORDER BY user_id,provider,id",
			userOAuthIdentityUserProviderUniqueIndex,
			len(groups),
			sample.UserID,
			sample.Provider,
			sample.Count,
		)
	}
	return createIndexConvergingOnExisting(
		migrator,
		&userOAuthIdentityUserProviderIndexSchema{},
		userOAuthIdentityUserProviderUniqueIndex,
	)
}

// createIndexConvergingOnExisting tolerates only the rolling-deploy race where
// another instance creates the exact target index after our HasIndex check.
// The original CreateIndex error remains authoritative if the index still does
// not exist, so duplicate-data and other DDL failures are never swallowed.
func createIndexConvergingOnExisting(
	migrator namedIndexMigrator,
	value interface{},
	name string,
) error {
	if migrator.HasIndex(value, name) {
		return nil
	}
	err := migrator.CreateIndex(value, name)
	if err == nil {
		return nil
	}
	if migrator.HasIndex(value, name) {
		return nil
	}
	return err
}

// ensureProductSKUMigration 执行 SKU 迁移：补默认 SKU、回填 sku_id、完整性校验。
// 迁移完成后写入幂等标记，后续启动跳过。
func ensureProductSKUMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	// 检查迁移标记，已完成则跳过
	var marker settingsstore.SettingRecord
	if err := gormdb.DB.First(&marker, "key = ?", skuMigrationSettingKey).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	} else if migrationDone(marker.ValueJSON) {
		return nil
	}

	if err := ensureDefaultProductSKUs(); err != nil {
		return err
	}

	skuMap, err := buildProductSKUMap()
	if err != nil {
		return err
	}

	if err := backfillLegacySKUID(skuMap); err != nil {
		return err
	}

	if err := validateSKUMigrationIntegrity(); err != nil {
		return err
	}

	// 迁移完成，写入标记
	doneMarker := settingsstore.SettingRecord{
		Key: skuMigrationSettingKey,
		ValueJSON: jsonmap.JSON{
			"done":        true,
			"migrated_at": time.Now().UTC().Format(time.RFC3339),
		},
	}
	return gormdb.DB.Save(&doneMarker).Error
}

// ensureDefaultProductSKUs 为每个历史商品补一条 DEFAULT SKU。
func ensureDefaultProductSKUs() error {
	var products []productdomain.Product
	if err := gormdb.DB.Unscoped().
		Select("id, price_amount, manual_stock_total, manual_stock_locked, manual_stock_sold, is_active").
		Find(&products).Error; err != nil {
		return err
	}
	if len(products) == 0 {
		return nil
	}

	type skuProductRow struct {
		ProductID uint
	}
	var existing []skuProductRow
	if err := gormdb.DB.Unscoped().Model(&productdomain.ProductSKU{}).
		Select("DISTINCT product_id").
		Scan(&existing).Error; err != nil {
		return err
	}
	existingMap := make(map[uint]struct{}, len(existing))
	for _, row := range existing {
		existingMap[row.ProductID] = struct{}{}
	}

	createRows := make([]productdomain.ProductSKU, 0)
	for _, product := range products {
		if _, ok := existingMap[product.ID]; ok {
			continue
		}
		createRows = append(createRows, productdomain.ProductSKU{
			ProductID:         product.ID,
			SKUCode:           productdomain.DefaultSKUCode,
			SpecValuesJSON:    jsonmap.JSON{},
			PriceAmount:       product.PriceAmount,
			ManualStockTotal:  product.ManualStockTotal,
			ManualStockLocked: product.ManualStockLocked,
			ManualStockSold:   product.ManualStockSold,
			IsActive:          product.IsActive,
		})
	}

	if len(createRows) == 0 {
		return nil
	}

	return gormdb.DB.Create(&createRows).Error
}

// buildProductSKUMap 构建 product_id -> sku_id 映射，优先选择 DEFAULT SKU。
func buildProductSKUMap() (map[uint]uint, error) {
	type skuRow struct {
		ID        uint
		ProductID uint
		SKUCode   string
	}
	var rows []skuRow
	if err := gormdb.DB.Unscoped().Model(&productdomain.ProductSKU{}).
		Select("id, product_id, sku_code").
		Order("id asc").
		Find(&rows).Error; err != nil {
		return nil, err
	}

	result := make(map[uint]uint, len(rows))
	for _, row := range rows {
		if row.ProductID == 0 || row.ID == 0 {
			continue
		}
		current, exists := result[row.ProductID]
		if !exists {
			result[row.ProductID] = row.ID
			continue
		}
		if strings.EqualFold(strings.TrimSpace(row.SKUCode), productdomain.DefaultSKUCode) {
			result[row.ProductID] = row.ID
			continue
		}
		if current == 0 {
			result[row.ProductID] = row.ID
		}
	}
	return result, nil
}

// backfillLegacySKUID 回填历史 order/cart/card_secret 数据的 sku_id。
func backfillLegacySKUID(productToSKU map[uint]uint) error {
	if len(productToSKU) == 0 {
		return nil
	}

	return gormdb.DB.Transaction(func(tx *gorm.DB) error {
		for productID, skuID := range productToSKU {
			if productID == 0 || skuID == 0 {
				continue
			}

			if err := tx.Unscoped().Model(&orderdomain.OrderItem{}).
				Where("product_id = ? AND sku_id = 0", productID).
				Update("sku_id", skuID).Error; err != nil {
				return err
			}
			if err := tx.Model(&cartdomain.Item{}).
				Where("product_id = ? AND sku_id = 0", productID).
				Update("sku_id", skuID).Error; err != nil {
				return err
			}
			if err := tx.Unscoped().Model(&cardsecretdomain.Secret{}).
				Where("product_id = ? AND sku_id = 0", productID).
				Update("sku_id", skuID).Error; err != nil {
				return err
			}
			if err := tx.Unscoped().Model(&cardsecretdomain.Batch{}).
				Where("product_id = ? AND sku_id = 0", productID).
				Update("sku_id", skuID).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// validateSKUMigrationIntegrity 校验迁移完整性，避免半迁移状态继续运行。
func validateSKUMigrationIntegrity() error {
	type pendingCheck struct {
		name  string
		query func() (int64, error)
	}

	checks := []pendingCheck{
		{
			name: "order_items",
			query: func() (int64, error) {
				var count int64
				err := gormdb.DB.Model(&orderdomain.OrderItem{}).Where("sku_id = 0").Count(&count).Error
				return count, err
			},
		},
		{
			name: "cart_items",
			query: func() (int64, error) {
				var count int64
				err := gormdb.DB.Model(&cartdomain.Item{}).Where("sku_id = 0").Count(&count).Error
				return count, err
			},
		},
		{
			name: "card_secrets",
			query: func() (int64, error) {
				var count int64
				err := gormdb.DB.Model(&cardsecretdomain.Secret{}).Where("sku_id = 0 AND deleted_at IS NULL").Count(&count).Error
				return count, err
			},
		},
		{
			name: "card_secret_batches",
			query: func() (int64, error) {
				var count int64
				err := gormdb.DB.Model(&cardsecretdomain.Batch{}).Where("sku_id = 0 AND deleted_at IS NULL").Count(&count).Error
				return count, err
			},
		},
	}

	for _, check := range checks {
		count, err := check.query()
		if err != nil {
			return err
		}
		if count > 0 {
			return fmt.Errorf("sku migration incomplete: %s still has %d records with sku_id=0", check.name, count)
		}
	}

	var missingProducts int64
	if err := gormdb.DB.Raw(`
SELECT COUNT(1) FROM (
	SELECT p.id
	FROM products p
	LEFT JOIN product_skus s ON s.product_id = p.id AND s.deleted_at IS NULL
	WHERE p.deleted_at IS NULL
	GROUP BY p.id
	HAVING COUNT(s.id) = 0
) t
`).Scan(&missingProducts).Error; err != nil {
		return err
	}
	if missingProducts > 0 {
		return fmt.Errorf("sku migration incomplete: %d products still have no sku", missingProducts)
	}

	return nil
}

// ensurePaymentProviderBepusdtRenameMigration 把 payment_channels 表里历史
// provider_type='epusdt'（实际是 BEpusdt 适配器）改名为 'bepusdt'，仅执行一次。
// 通过 settings 表写 marker 保证幂等：一旦标记 done，后续启动跳过；
// 即使用户后续新建真 epusdt 渠道也不会被误改。
func ensurePaymentProviderBepusdtRenameMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	var marker settingsstore.SettingRecord
	if err := gormdb.DB.First(&marker, "key = ?", paymentProviderBepusdtRenameMigrationSettingKey).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	} else if migrationDone(marker.ValueJSON) {
		return nil
	}

	return gormdb.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(
			"UPDATE payment_channels SET provider_type = ? WHERE provider_type = ?",
			"bepusdt", "epusdt",
		).Error; err != nil {
			return err
		}

		marker := settingsstore.SettingRecord{
			Key: paymentProviderBepusdtRenameMigrationSettingKey,
			ValueJSON: jsonmap.JSON{
				"done":        true,
				"migrated_at": time.Now().UTC().Format(time.RFC3339),
			},
		}
		return tx.Save(&marker).Error
	})
}

// ensurePaymentChannelBepusdtConfigMigration 把旧 BEpusdt channel_type 规范化为新配置结构。
// 缺少显式 trade_type 时保持旧版实际行为，统一使用 usdt.trc20；未知 channel 类型保持原样，
// 并把跳过的渠道 ID 写入 migration marker，避免静默改成错误的支付类型。
func ensurePaymentChannelBepusdtConfigMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	var marker settingsstore.SettingRecord
	if err := gormdb.DB.First(&marker, "key = ?", paymentChannelBepusdtConfigMigrationSettingKey).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	} else if migrationDone(marker.ValueJSON) {
		return nil
	}

	return gormdb.DB.Transaction(func(tx *gorm.DB) error {
		var channels []paymentdomain.PaymentChannel
		if err := tx.Where("provider_type = ?", "bepusdt").Find(&channels).Error; err != nil {
			return err
		}

		legacyChannelTypes := map[string]struct{}{
			"usdt":       {},
			"usdt-trc20": {},
			"usdc-trc20": {},
			"trx":        {},
		}
		migratedCount := 0
		skippedChannelIDs := make([]uint, 0)
		for index := range channels {
			channel := &channels[index]
			config := channel.ConfigJSON
			if config == nil {
				config = jsonmap.JSON{}
			}
			channelType := strings.ToLower(strings.TrimSpace(channel.ChannelType))
			tradeType, _ := config["trade_type"].(string)
			tradeType = strings.TrimSpace(tradeType)
			if tradeType == "" {
				_, knownLegacyType := legacyChannelTypes[channelType]
				if !knownLegacyType {
					if channelType != "bepusdt" {
						skippedChannelIDs = append(skippedChannelIDs, channel.ID)
					}
					continue
				}
				tradeType = "usdt.trc20"
			}
			if channelType == "bepusdt" {
				continue
			}

			config["trade_type"] = tradeType
			if orderMode, _ := config["order_mode"].(string); strings.TrimSpace(orderMode) == "" {
				config["order_mode"] = "transaction"
			}
			if err := tx.Model(channel).Updates(map[string]interface{}{
				"channel_type": "bepusdt",
				"config_json":  config,
			}).Error; err != nil {
				return fmt.Errorf("migrate bepusdt channel %d: %w", channel.ID, err)
			}
			migratedCount++
		}

		marker := settingsstore.SettingRecord{
			Key: paymentChannelBepusdtConfigMigrationSettingKey,
			ValueJSON: jsonmap.JSON{
				"done":                true,
				"migrated_at":         time.Now().UTC().Format(time.RFC3339),
				"migrated_count":      migratedCount,
				"skipped_channel_ids": skippedChannelIDs,
			},
		}
		return tx.Save(&marker).Error
	})
}

// ensureCategoryParentMigration 兼容历史单层分类数据，统一将空 parent_id 视为 0。
func ensureCategoryParentMigration() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}

	var marker settingsstore.SettingRecord
	if err := gormdb.DB.First(&marker, "key = ?", categoryParentMigrationSettingKey).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	} else if migrationDone(marker.ValueJSON) {
		return nil
	}

	if !gormdb.DB.Migrator().HasColumn(&categorydomain.Category{}, "parent_id") {
		return nil
	}
	if err := gormdb.DB.Model(&categorydomain.Category{}).Where("parent_id IS NULL").Update("parent_id", 0).Error; err != nil {
		return err
	}

	doneMarker := settingsstore.SettingRecord{
		Key: categoryParentMigrationSettingKey,
		ValueJSON: jsonmap.JSON{
			"done":        true,
			"migrated_at": time.Now().UTC().Format(time.RFC3339),
		},
	}
	return gormdb.DB.Save(&doneMarker).Error
}

// breakerSeedOpenedAt 是新库播种熔断行的 opened_at 留痕标记：区别于故障 Trip 点亮
// 的熔断（opened_at 为 RFC3339 时间戳），便于运维在只读视图判断「默认停售」来源。
const breakerSeedOpenedAt = "deploy_seed"

// ensureGptRechargeBreakerSeed 一次性种下熔断默认状态行。新库 / 新部署在任何人工核实
// 之前不得自动可售，因此真实种子为 open=true；运行时 Open 只读、缺行不补默认态。
//
// Mock 通道使用独立键（Task 10）：测试单的连续故障不得写真实熔断，Mock 成功也不得
// 清真实计数，因此 mock 行以 closed 初始态播种（它是测试通道自己的计数 / 审计行；
// Mock 下单另有测试通道就绪与账号门禁，不依赖真实开售熔断）。
//
// 两行均 ON CONFLICT DO NOTHING：已存在的行（含存量库 open=false、已点亮熔断与恢复
// 留痕，或已被运行时写入的 mock 计数）不被重复初始化覆盖；存量库升级时只补缺失的
// mock 行，真实行保持原样。
func ensureGptRechargeBreakerSeed() error {
	if gormdb.DB == nil {
		return errors.New("database is not initialized")
	}
	seeds := []settingsstore.SettingRecord{
		breakerSeedRecord(constants.SettingKeyGptRechargeSubmitBreaker, true, breakerSeedOpenedAt),
		breakerSeedRecord(constants.SettingKeyGptRechargeSubmitBreakerMock, false, ""),
	}
	for i := range seeds {
		if err := gormdb.DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&seeds[i]).Error; err != nil {
			return err
		}
	}
	return nil
}

// breakerSeedRecord 构造一条熔断播种行；openedAt 为空时不写 opened_at 字段
// （closed 初始态没有“部署点亮”时间）。
func breakerSeedRecord(key string, open bool, openedAt string) settingsstore.SettingRecord {
	streak := jsonmap.JSON{
		gptrechargecontract.Signal40022:         0,
		gptrechargecontract.Signal40012:         0,
		gptrechargecontract.SignalUpstream5xx:   0,
		gptrechargecontract.SignalThrottle42902: 0,
	}
	value := jsonmap.JSON{
		"open":   open,
		"streak": streak,
	}
	if openedAt != "" {
		value["opened_at"] = openedAt
	}
	return settingsstore.SettingRecord{Key: key, ValueJSON: value}
}

// ensureRechargeSessionMaskedColumns 为 gpt_recharge_sessions 补齐不可逆展示列
// email_masked / account_masked。AutoMigrate 已按模型补列，这里经 GORM Migrator 做幂等兜底：
// 只走跨库抽象、不含数据库方言 SQL，SQLite 与 PostgreSQL 均可执行。
func ensureRechargeSessionMaskedColumns(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	model := &gptrechargedomain.Session{}
	for _, col := range []string{"email_masked", "account_masked"} {
		if db.Migrator().HasColumn(model, col) {
			continue
		}
		if err := db.Migrator().AddColumn(model, col); err != nil {
			return err
		}
	}
	return nil
}

package migrations

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	gptrechargecontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptrechargedomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	settingsstore "github.com/dujiao-next/internal/modules/settings/infrastructure/gormstore"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func setupPaymentProviderRenameTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:payment_provider_rename_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	gormdb.DB = db
	if err := db.AutoMigrate(&paymentdomain.PaymentChannel{}, &paymentdomain.Payment{}, &settingsstore.SettingRecord{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

func TestEnsurePaymentFeePolicyMigrationClassifiesHistoryAndIsIdempotent(t *testing.T) {
	db := setupPaymentProviderRenameTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	payments := []paymentdomain.Payment{
		{
			OrderID: 1, ProviderType: constants.PaymentProviderOfficial, ChannelType: constants.PaymentChannelTypeAlipay,
			InteractionMode: constants.PaymentInteractionRedirect, Amount: money.FromDecimal(decimal.NewFromInt(103)),
			FeeAmount: money.FromDecimal(decimal.NewFromInt(3)), Currency: "CNY", Status: constants.PaymentStatusSuccess,
			CreatedAt: now, UpdatedAt: now,
		},
		{
			OrderID: 2, ProviderType: constants.PaymentProviderOfficial, ChannelType: constants.PaymentChannelTypeWechat,
			InteractionMode: constants.PaymentInteractionQR, Amount: money.FromDecimal(decimal.NewFromInt(100)),
			FeeAmount: money.FromDecimal(decimal.Zero), Currency: "CNY", Status: constants.PaymentStatusPending,
			CreatedAt: now, UpdatedAt: now,
		},
		{
			OrderID: 3, ProviderType: constants.PaymentProviderOfficial, ChannelType: constants.PaymentChannelTypeWechat,
			InteractionMode: constants.PaymentInteractionQR, Amount: money.FromDecimal(decimal.NewFromInt(100)),
			FeeAmount: money.FromDecimal(decimal.NewFromInt(3)), FeePolicy: constants.PaymentFeePolicyMerchantAbsorbed,
			Currency: "CNY", Status: constants.PaymentStatusPending, CreatedAt: now, UpdatedAt: now,
		},
	}
	if err := db.Create(&payments).Error; err != nil {
		t.Fatalf("seed historical payments failed: %v", err)
	}
	if err := ensurePaymentFeePolicyMigration(); err != nil {
		t.Fatalf("migrate payment fee policies failed: %v", err)
	}
	var migrated []paymentdomain.Payment
	if err := db.Order("id asc").Find(&migrated).Error; err != nil {
		t.Fatalf("load migrated payments failed: %v", err)
	}
	if migrated[0].FeePolicy != constants.PaymentFeePolicyLegacyCustomerSurcharge {
		t.Fatalf("fee-bearing history policy = %q", migrated[0].FeePolicy)
	}
	if migrated[1].FeePolicy != constants.PaymentFeePolicyNone {
		t.Fatalf("fee-free history policy = %q", migrated[1].FeePolicy)
	}
	if migrated[2].FeePolicy != constants.PaymentFeePolicyMerchantAbsorbed {
		t.Fatalf("explicit payment policy was overwritten = %q", migrated[2].FeePolicy)
	}

	migrated[0].FeePolicy = constants.PaymentFeePolicyMerchantAbsorbed
	if err := db.Save(&migrated[0]).Error; err != nil {
		t.Fatalf("update post-migration payment failed: %v", err)
	}
	if err := ensurePaymentFeePolicyMigration(); err != nil {
		t.Fatalf("second migration failed: %v", err)
	}
	var unchanged paymentdomain.Payment
	if err := db.First(&unchanged, migrated[0].ID).Error; err != nil {
		t.Fatalf("reload post-migration payment failed: %v", err)
	}
	if unchanged.FeePolicy != constants.PaymentFeePolicyMerchantAbsorbed {
		t.Fatalf("idempotency rewrote payment policy to %q", unchanged.FeePolicy)
	}
}

func TestEnsureOrderRefundPaymentFeeMigrationBackfillsManualRefundsOnce(t *testing.T) {
	dsn := fmt.Sprintf("file:order_refund_payment_fee_migration_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&orderdomain.Order{},
		&orderdomain.OrderRefundRecord{},
		&paymentdomain.Payment{},
		&settingsstore.SettingRecord{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	gormdb.DB = db

	now := time.Now().UTC().Truncate(time.Second)
	order := &orderdomain.Order{
		OrderNo: "REFUND-FEE-MIGRATION-001", Status: constants.OrderStatusRefunded, Currency: "CNY",
		TotalAmount: money.FromDecimal(decimal.NewFromInt(100)), PaidAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}
	if err := db.Create(&paymentdomain.Payment{
		OrderID: order.ID, ProviderType: constants.PaymentProviderOfficial,
		ChannelType: constants.PaymentChannelTypeAlipay, InteractionMode: constants.PaymentInteractionRedirect,
		Amount: money.FromDecimal(decimal.NewFromInt(100)), FeeAmount: money.FromDecimal(decimal.RequireFromString("3.00")), FeePolicy: constants.PaymentFeePolicyMerchantAbsorbed,
		Currency: "CNY", Status: constants.PaymentStatusSuccess, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}
	manual := &orderdomain.OrderRefundRecord{
		OrderID: order.ID, Type: constants.OrderRefundTypeManual,
		Amount: money.FromDecimal(decimal.NewFromInt(50)), Currency: "CNY", CreatedAt: now, UpdatedAt: now,
	}
	wallet := &orderdomain.OrderRefundRecord{
		OrderID: order.ID, Type: constants.OrderRefundTypeWallet,
		Amount: money.FromDecimal(decimal.NewFromInt(50)), Currency: "CNY", CreatedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second),
	}
	if err := db.Create(manual).Error; err != nil {
		t.Fatalf("create manual refund failed: %v", err)
	}
	if err := db.Create(wallet).Error; err != nil {
		t.Fatalf("create wallet refund failed: %v", err)
	}

	if err := ensureOrderRefundPaymentFeeMigration(); err != nil {
		t.Fatalf("migrate refund payment fees failed: %v", err)
	}
	if err := db.First(manual, manual.ID).Error; err != nil {
		t.Fatalf("reload manual refund failed: %v", err)
	}
	if !manual.PaymentFeeRefunded || !manual.PaymentFeeRefundedAmount.Decimal.Equal(decimal.RequireFromString("1.50")) {
		t.Fatalf("manual refund was not backfilled: %+v", manual)
	}
	if err := db.First(wallet, wallet.ID).Error; err != nil {
		t.Fatalf("reload wallet refund failed: %v", err)
	}
	if wallet.PaymentFeeRefunded || !wallet.PaymentFeeRefundedAmount.Decimal.IsZero() {
		t.Fatalf("wallet refund should not be backfilled: %+v", wallet)
	}

	if err := db.Model(manual).Updates(map[string]interface{}{
		"payment_fee_refunded":        false,
		"payment_fee_refunded_amount": money.FromDecimal(decimal.Zero),
	}).Error; err != nil {
		t.Fatalf("correct migrated refund failed: %v", err)
	}
	if err := ensureOrderRefundPaymentFeeMigration(); err != nil {
		t.Fatalf("second migration failed: %v", err)
	}
	if err := db.First(manual, manual.ID).Error; err != nil {
		t.Fatalf("reload corrected refund failed: %v", err)
	}
	if manual.PaymentFeeRefunded || !manual.PaymentFeeRefundedAmount.Decimal.IsZero() {
		t.Fatalf("idempotent migration overwrote correction: %+v", manual)
	}
}

func TestEnsurePaymentProviderBepusdtRenameMigration_RenamesAndIsIdempotent(t *testing.T) {
	db := setupPaymentProviderRenameTestDB(t)

	// Seed: 两条 provider_type='epusdt'（旧 BEpusdt）+ 一条无关
	now := time.Now()
	if err := db.Create(&paymentdomain.PaymentChannel{
		Name: "old-bepusdt-1", ProviderType: "epusdt", ChannelType: "usdt-trc20",
		InteractionMode: "redirect", IsActive: true, ConfigJSON: jsonmap.JSON{},
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed channel 1 failed: %v", err)
	}
	if err := db.Create(&paymentdomain.PaymentChannel{
		Name: "old-bepusdt-2", ProviderType: "epusdt", ChannelType: "trx",
		InteractionMode: "redirect", IsActive: true, ConfigJSON: jsonmap.JSON{},
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed channel 2 failed: %v", err)
	}
	if err := db.Create(&paymentdomain.PaymentChannel{
		Name: "alipay", ProviderType: "official", ChannelType: "alipay",
		InteractionMode: "redirect", IsActive: true, ConfigJSON: jsonmap.JSON{},
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed channel 3 failed: %v", err)
	}

	// First run: should rename
	if err := ensurePaymentProviderBepusdtRenameMigration(); err != nil {
		t.Fatalf("first migration failed: %v", err)
	}

	var renamed []paymentdomain.PaymentChannel
	if err := db.Where("provider_type = ?", "bepusdt").Find(&renamed).Error; err != nil {
		t.Fatalf("query bepusdt failed: %v", err)
	}
	if len(renamed) != 2 {
		t.Fatalf("expected 2 bepusdt channels after migration, got %d", len(renamed))
	}

	var stillEpusdt int64
	if err := db.Model(&paymentdomain.PaymentChannel{}).Where("provider_type = ?", "epusdt").Count(&stillEpusdt).Error; err != nil {
		t.Fatalf("count epusdt failed: %v", err)
	}
	if stillEpusdt != 0 {
		t.Fatalf("expected 0 epusdt channels after migration, got %d", stillEpusdt)
	}

	// Marker should be written
	var marker settingsstore.SettingRecord
	if err := db.First(&marker, "key = ?", "migration/payment_provider_bepusdt_rename_v1").Error; err != nil {
		t.Fatalf("expected marker after migration: %v", err)
	}
	if !migrationDone(marker.ValueJSON) {
		t.Fatalf("marker should have done=true, got %v", marker.ValueJSON)
	}

	// Now seed a NEW real epusdt channel (post-migration scenario)
	if err := db.Create(&paymentdomain.PaymentChannel{
		Name: "real-epusdt", ProviderType: "epusdt", ChannelType: "usdt-trc20",
		InteractionMode: "redirect", IsActive: true, ConfigJSON: jsonmap.JSON{},
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}).Error; err != nil {
		t.Fatalf("seed real epusdt failed: %v", err)
	}

	// Second run: marker hits, should be a no-op for the new real epusdt
	if err := ensurePaymentProviderBepusdtRenameMigration(); err != nil {
		t.Fatalf("second migration failed: %v", err)
	}

	var realEpusdtCount int64
	if err := db.Model(&paymentdomain.PaymentChannel{}).Where("name = ? AND provider_type = ?", "real-epusdt", "epusdt").Count(&realEpusdtCount).Error; err != nil {
		t.Fatalf("count real epusdt failed: %v", err)
	}
	if realEpusdtCount != 1 {
		t.Fatalf("idempotency broken: real epusdt should still be provider_type='epusdt', count=%d", realEpusdtCount)
	}

	// And bepusdt count should still be 2 (not 3, the new real epusdt didn't get migrated)
	var bepusdtCount int64
	if err := db.Model(&paymentdomain.PaymentChannel{}).Where("provider_type = ?", "bepusdt").Count(&bepusdtCount).Error; err != nil {
		t.Fatalf("count bepusdt failed: %v", err)
	}
	if bepusdtCount != 2 {
		t.Fatalf("idempotency broken: bepusdt count expected 2, got %d", bepusdtCount)
	}
}

func TestEnsurePaymentChannelBepusdtConfigMigration_NormalizesLegacyChannels(t *testing.T) {
	db := setupPaymentProviderRenameTestDB(t)
	tests := []struct {
		name        string
		channelType string
		tradeType   string
	}{
		{name: "legacy-usdt", channelType: "usdt", tradeType: "usdt.trc20"},
		{name: "legacy-usdt-trc20", channelType: "usdt-trc20", tradeType: "usdt.trc20"},
		{name: "legacy-usdc-trc20", channelType: "usdc-trc20", tradeType: "usdt.trc20"},
		{name: "legacy-trx", channelType: "trx", tradeType: "usdt.trc20"},
	}
	for _, tc := range tests {
		if err := db.Create(&paymentdomain.PaymentChannel{
			Name: tc.name, ProviderType: "bepusdt", ChannelType: tc.channelType,
			InteractionMode: "redirect", IsActive: true, ConfigJSON: jsonmap.JSON{"gateway_url": "https://bepusdt.example.com"},
		}).Error; err != nil {
			t.Fatalf("seed %s failed: %v", tc.name, err)
		}
	}
	if err := db.Create(&paymentdomain.PaymentChannel{
		Name: "explicit", ProviderType: "bepusdt", ChannelType: "usdt-trc20",
		InteractionMode: "redirect", IsActive: true, ConfigJSON: jsonmap.JSON{"trade_type": "usdt.arbitrum"},
	}).Error; err != nil {
		t.Fatalf("seed explicit failed: %v", err)
	}
	if err := db.Create(&paymentdomain.PaymentChannel{
		Name: "unknown", ProviderType: "bepusdt", ChannelType: "future-coin",
		InteractionMode: "redirect", IsActive: true, ConfigJSON: jsonmap.JSON{},
	}).Error; err != nil {
		t.Fatalf("seed unknown failed: %v", err)
	}

	if err := ensurePaymentChannelBepusdtConfigMigration(); err != nil {
		t.Fatalf("migration failed: %v", err)
	}
	for _, tc := range tests {
		var channel paymentdomain.PaymentChannel
		if err := db.First(&channel, "name = ?", tc.name).Error; err != nil {
			t.Fatalf("load %s failed: %v", tc.name, err)
		}
		if channel.ChannelType != "bepusdt" {
			t.Fatalf("%s channel_type = %q, want bepusdt", tc.name, channel.ChannelType)
		}
		if got := channel.ConfigJSON["trade_type"]; got != tc.tradeType {
			t.Fatalf("%s trade_type = %v, want %s", tc.name, got, tc.tradeType)
		}
		if got := channel.ConfigJSON["order_mode"]; got != "transaction" {
			t.Fatalf("%s order_mode = %v, want transaction", tc.name, got)
		}
	}

	var explicit paymentdomain.PaymentChannel
	if err := db.First(&explicit, "name = ?", "explicit").Error; err != nil {
		t.Fatalf("load explicit failed: %v", err)
	}
	if got := explicit.ConfigJSON["trade_type"]; got != "usdt.arbitrum" {
		t.Fatalf("explicit trade_type changed to %v", got)
	}
	if explicit.ChannelType != "bepusdt" {
		t.Fatalf("explicit channel_type = %q, want bepusdt", explicit.ChannelType)
	}
	if got := explicit.ConfigJSON["order_mode"]; got != "transaction" {
		t.Fatalf("explicit order_mode = %v, want transaction", got)
	}
	var unknown paymentdomain.PaymentChannel
	if err := db.First(&unknown, "name = ?", "unknown").Error; err != nil {
		t.Fatalf("load unknown failed: %v", err)
	}
	if unknown.ChannelType != "future-coin" || len(unknown.ConfigJSON) != 0 {
		t.Fatalf("unknown channel should stay unchanged: channel_type=%q config=%v", unknown.ChannelType, unknown.ConfigJSON)
	}

	if err := ensurePaymentChannelBepusdtConfigMigration(); err != nil {
		t.Fatalf("second migration should be idempotent: %v", err)
	}
	var marker settingsstore.SettingRecord
	if err := db.First(&marker, "key = ?", paymentChannelBepusdtConfigMigrationSettingKey).Error; err != nil {
		t.Fatalf("load marker failed: %v", err)
	}
	if !migrationDone(marker.ValueJSON) || marker.ValueJSON["migrated_count"] != float64(len(tests)+1) {
		t.Fatalf("unexpected marker: %v", marker.ValueJSON)
	}
}

// moneyIndexDBSeq 给每个夹具独立内存库名；原子序号避免同纳秒撞库。
var moneyIndexDBSeq atomic.Uint64

func setupRechargeMoneyIndexDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:recharge_money_index_%d?mode=memory&cache=shared", moneyIndexDBSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	gormdb.DB = db
	if err := db.AutoMigrate(&gptrechargedomain.Receipt{}, &paymentdomain.Payment{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

func seedReceipt(t *testing.T, db *gorm.DB, orderID uint, tradeNo, disposition string) *gptrechargedomain.Receipt {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	receipt := &gptrechargedomain.Receipt{
		Provider:        "epay",
		MerchantAccount: "M1001",
		ChannelTradeNo:  tradeNo,
		Amount:          money.FromDecimal(decimal.NewFromInt(100)),
		Currency:        "CNY",
		Disposition:     disposition,
		OrderID:         &orderID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(receipt).Error; err != nil {
		t.Fatalf("seed receipt %s failed: %v", tradeNo, err)
	}
	return receipt
}

// TestRechargeMoneyIndexesEnforcedByDatabase 锁定三条 DB 级资金不变量：
// 一个父单至多一条 attributed 实收、一条收款行只被一次退款认领、一个充值尝试只对应
// 一个 gateway_order_no。它们必须是数据库拒绝（唯一约束），而不是仅应用层约定。
func TestRechargeMoneyIndexesEnforcedByDatabase(t *testing.T) {
	db := setupRechargeMoneyIndexDB(t)
	if err := ensureRechargeMoneyInvariantIndexesMigration(); err != nil {
		t.Fatalf("ensure migration failed: %v", err)
	}
	// 幂等：重复执行不报错、不重建。
	if err := ensureRechargeMoneyInvariantIndexesMigration(); err != nil {
		t.Fatalf("ensure migration must be idempotent: %v", err)
	}

	t.Run("at_most_one_attributed_receipt_per_order", func(t *testing.T) {
		seedReceipt(t, db, 7001, "T-A1", gptrechargedomain.ReceiptDispositionAttributed)
		dup := &gptrechargedomain.Receipt{
			Provider:        "epay",
			MerchantAccount: "M1001",
			ChannelTradeNo:  "T-A2",
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			Disposition:     gptrechargedomain.ReceiptDispositionAttributed,
			OrderID:         ptrUint(7001),
		}
		err := db.Create(dup).Error
		if err == nil {
			t.Fatal("第二条 attributed 实收必须被数据库唯一索引拒绝")
		}
		// 非 attributed 处置允许同单多行（迟到 / 重复 / 待核各自成行）。
		seedReceipt(t, db, 7001, "T-A3", gptrechargedomain.ReceiptDispositionException)
		seedReceipt(t, db, 7001, "T-A4", gptrechargedomain.ReceiptDispositionException)
	})

	t.Run("refund_request_no_is_unique", func(t *testing.T) {
		first := seedReceipt(t, db, 7002, "T-R1", gptrechargedomain.ReceiptDispositionAttributed)
		requestNo := "RRF-1"
		if err := db.Model(&gptrechargedomain.Receipt{}).Where("id = ?", first.ID).
			Update("refund_request_no", requestNo).Error; err != nil {
			t.Fatalf("set refund request no failed: %v", err)
		}
		second := seedReceipt(t, db, 7003, "T-R2", gptrechargedomain.ReceiptDispositionException)
		if err := db.Model(&gptrechargedomain.Receipt{}).Where("id = ?", second.ID).
			Update("refund_request_no", requestNo).Error; err == nil {
			t.Fatal("同一退款请求号被第二条收款行复用必须被数据库拒绝")
		}
		// 多行 NULL 不受限（未认领退款的收款行都很常见）。
		seedReceipt(t, db, 7004, "T-R3", gptrechargedomain.ReceiptDispositionAttributed)
		seedReceipt(t, db, 7005, "T-R4", gptrechargedomain.ReceiptDispositionAttributed)
	})

	t.Run("gateway_order_no_unique_per_recharge_attempt", func(t *testing.T) {
		attemptKey := "RGP-7006"
		gw := "RGP-7006"
		first := paymentdomain.Payment{
			OrderID:           7006,
			GatewayOrderNo:    gw,
			PaymentAttemptKey: &attemptKey,
			Amount:            money.FromDecimal(decimal.NewFromInt(100)),
			Currency:          "CNY",
			Status:            "pending",
		}
		if err := db.Create(&first).Error; err != nil {
			t.Fatalf("seed first payment failed: %v", err)
		}
		secondKey := "RGP-7006-B"
		second := paymentdomain.Payment{
			OrderID:           7007,
			GatewayOrderNo:    gw,
			PaymentAttemptKey: &secondKey,
			Amount:            money.FromDecimal(decimal.NewFromInt(100)),
			Currency:          "CNY",
			Status:            "pending",
		}
		if err := db.Create(&second).Error; err == nil {
			t.Fatal("两个充值尝试共用同一 gateway_order_no 必须被数据库拒绝")
		}
		// 普通支付（payment_attempt_key 为 NULL）不受该索引约束。
		plainA := paymentdomain.Payment{OrderID: 7008, GatewayOrderNo: "NORMAL-1", Currency: "CNY", Status: "pending"}
		plainB := paymentdomain.Payment{OrderID: 7009, GatewayOrderNo: "NORMAL-1", Currency: "CNY", Status: "pending"}
		if err := db.Create(&plainA).Error; err != nil {
			t.Fatalf("seed plain payment A failed: %v", err)
		}
		if err := db.Create(&plainB).Error; err != nil {
			t.Fatalf("普通支付不应受充值尝试索引约束: %v", err)
		}
	})
}

// TestRechargeMoneyIndexesRefuseDirtyHistory 若历史数据已违反不变量，迁移必须失败并给出
// 排查线索，而不是静默放宽或吞错——资金约束不允许"先上线再想"。
func TestRechargeMoneyIndexesRefuseDirtyHistory(t *testing.T) {
	db := setupRechargeMoneyIndexDB(t)
	// 先不建索引，制造两条 attributed 实收。
	seedReceipt(t, db, 7101, "D-1", gptrechargedomain.ReceiptDispositionAttributed)
	seedReceipt(t, db, 7101, "D-2", gptrechargedomain.ReceiptDispositionAttributed)

	err := ensureRechargeMoneyInvariantIndexesMigration()
	if err == nil {
		t.Fatal("历史数据违反不变量时迁移必须失败")
	}
	if !strings.Contains(err.Error(), "attributed") || !strings.Contains(err.Error(), "inspect with") {
		t.Fatalf("错误信息必须点名违反项并给出排查 SQL，实际: %v", err)
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("迁移失败原因不可是记录不存在: %v", err)
	}
}

func ptrUint(v uint) *uint { return &v }

func TestEnsureGptRechargeBreakerSeedIsIdempotentAndDoesNotOverwrite(t *testing.T) {
	db := setupPaymentProviderRenameTestDB(t)

	if err := ensureGptRechargeBreakerSeed(); err != nil {
		t.Fatalf("first seed: %v", err)
	}
	var first settingsstore.SettingRecord
	if err := db.Where("key = ?", constants.SettingKeyGptRechargeSubmitBreaker).First(&first).Error; err != nil {
		t.Fatalf("seed row missing: %v", err)
	}
	// 新库播种默认停售（open=true），opened_at 为部署种子标记，四类计数清零。
	if open, _ := first.ValueJSON["open"].(bool); !open {
		t.Fatalf("seed default must be open (stopped): %#v", first.ValueJSON)
	}
	if openedAt, _ := first.ValueJSON["opened_at"].(string); openedAt != breakerSeedOpenedAt {
		t.Fatalf("seed opened_at must carry %q marker: %#v", breakerSeedOpenedAt, first.ValueJSON)
	}
	streak, ok := first.ValueJSON["streak"].(map[string]any)
	if !ok || len(streak) != 4 {
		t.Fatalf("seed streak must cover all four signals: %#v", first.ValueJSON)
	}

	// 存量库已是关闭态（open=false）的行不得被种子翻成停售。
	closed := settingsstore.SettingRecord{
		Key:       constants.SettingKeyGptRechargeSubmitBreaker,
		ValueJSON: jsonmap.JSON{"open": false, "opened_at": "2026-12-01T00:00:00Z", "streak": jsonmap.JSON{"40022": 1}},
	}
	if err := db.Save(&closed).Error; err != nil {
		t.Fatalf("preserve closed row: %v", err)
	}
	if err := ensureGptRechargeBreakerSeed(); err != nil {
		t.Fatalf("seed over closed row: %v", err)
	}
	var closedAfter settingsstore.SettingRecord
	if err := db.Where("key = ?", constants.SettingKeyGptRechargeSubmitBreaker).First(&closedAfter).Error; err != nil {
		t.Fatalf("closed row still missing: %v", err)
	}
	if open, _ := closedAfter.ValueJSON["open"].(bool); open {
		t.Fatalf("seed must not flip existing closed breaker row to open: %#v", closedAfter.ValueJSON)
	}
	if streak, _ := closedAfter.ValueJSON["streak"].(map[string]any); streak["40022"].(float64) != 1 {
		t.Fatalf("seed must not reset existing closed streak: %#v", closedAfter.ValueJSON)
	}

	// 已存在的打开态行（含计数与留痕）不得被二次初始化覆盖。
	preserved := settingsstore.SettingRecord{
		Key:       constants.SettingKeyGptRechargeSubmitBreaker,
		ValueJSON: jsonmap.JSON{"open": true, "streak": jsonmap.JSON{"40022": 5}},
	}
	if err := db.Save(&preserved).Error; err != nil {
		t.Fatalf("preserve open row: %v", err)
	}
	if err := ensureGptRechargeBreakerSeed(); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	var after settingsstore.SettingRecord
	if err := db.Where("key = ?", constants.SettingKeyGptRechargeSubmitBreaker).First(&after).Error; err != nil {
		t.Fatalf("row still missing: %v", err)
	}
	if open, _ := after.ValueJSON["open"].(bool); !open {
		t.Fatalf("seed must not overwrite existing open breaker row: %#v", after.ValueJSON)
	}
	if streak, _ := after.ValueJSON["streak"].(map[string]any); streak["40022"].(float64) != 5 {
		t.Fatalf("seed must not reset existing streak: %#v", after.ValueJSON)
	}
}

// TestEnsureGptRechargeBreakerSeedSeedsIsolatedMockRow 验证 Task 10 的 mock 熔断行：
// 新库同时种下真实与 mock 两行；存量真实行（含旧计数）在补行时不被覆盖；
// mock 行已存在（含计数 / 熔断态）时同样 ON CONFLICT DO NOTHING，重复执行幂等。
func TestEnsureGptRechargeBreakerSeedSeedsIsolatedMockRow(t *testing.T) {
	db := setupPaymentProviderRenameTestDB(t)

	// 存量真实熔断行：模拟旧库 backfill，open=false 但已有连续计数。
	legacyReal := settingsstore.SettingRecord{
		Key: constants.SettingKeyGptRechargeSubmitBreaker,
		ValueJSON: jsonmap.JSON{
			"open":      false,
			"opened_at": "2026-12-01T00:00:00Z",
			"streak": jsonmap.JSON{
				gptrechargecontract.Signal40022:         0,
				gptrechargecontract.Signal40012:         3,
				gptrechargecontract.SignalUpstream5xx:   0,
				gptrechargecontract.SignalThrottle42902: 0,
			},
		},
	}
	if err := db.Create(&legacyReal).Error; err != nil {
		t.Fatalf("create legacy real breaker row: %v", err)
	}

	if err := ensureGptRechargeBreakerSeed(); err != nil {
		t.Fatalf("first seed with backfilled real row: %v", err)
	}

	// mock 行必须存在且默认不熔断（测试通道故障不得停售真实套餐；独立计数）。
	var mockRow settingsstore.SettingRecord
	if err := db.Where("key = ?", constants.SettingKeyGptRechargeSubmitBreakerMock).First(&mockRow).Error; err != nil {
		t.Fatalf("mock breaker row missing: %v", err)
	}
	if open, _ := mockRow.ValueJSON["open"].(bool); open {
		t.Fatalf("mock breaker seed must start closed (open=false): %#v", mockRow.ValueJSON)
	}
	mockStreak, ok := mockRow.ValueJSON["streak"].(map[string]any)
	if !ok || len(mockStreak) != 4 {
		t.Fatalf("mock breaker streak must cover all four signals: %#v", mockRow.ValueJSON)
	}
	for signal, raw := range mockStreak {
		if n, _ := raw.(float64); n != 0 {
			t.Fatalf("mock streak[%s] must be zero, got %v", signal, raw)
		}
	}

	// 存量真实行不得被补行迁移覆盖。
	var realAfter settingsstore.SettingRecord
	if err := db.Where("key = ?", constants.SettingKeyGptRechargeSubmitBreaker).First(&realAfter).Error; err != nil {
		t.Fatalf("real breaker row missing after seed: %v", err)
	}
	if open, _ := realAfter.ValueJSON["open"].(bool); open {
		t.Fatalf("backfilled real row must remain closed: %#v", realAfter.ValueJSON)
	}
	if streak, _ := realAfter.ValueJSON["streak"].(map[string]any); streak[gptrechargecontract.Signal40012].(float64) != 3 {
		t.Fatalf("backfilled real 40012 streak must remain 3: %#v", realAfter.ValueJSON)
	}

	// 模拟 mock 行已被运行时写入（计数 / 点亮）；再次迁移不得重置。
	mockRow.ValueJSON = jsonmap.JSON{
		"open":      true,
		"opened_at": "2026-12-20T00:00:00Z",
		"streak": jsonmap.JSON{
			gptrechargecontract.Signal40022:         0,
			gptrechargecontract.Signal40012:         5,
			gptrechargecontract.SignalUpstream5xx:   0,
			gptrechargecontract.SignalThrottle42902: 2,
		},
	}
	if err := db.Save(&mockRow).Error; err != nil {
		t.Fatalf("update mock breaker row: %v", err)
	}
	if err := ensureGptRechargeBreakerSeed(); err != nil {
		t.Fatalf("second seed must be idempotent: %v", err)
	}
	var mockPreserved settingsstore.SettingRecord
	if err := db.Where("key = ?", constants.SettingKeyGptRechargeSubmitBreakerMock).First(&mockPreserved).Error; err != nil {
		t.Fatalf("mock row missing after second seed: %v", err)
	}
	if open, _ := mockPreserved.ValueJSON["open"].(bool); !open {
		t.Fatalf("existing open mock row must not be overwritten: %#v", mockPreserved.ValueJSON)
	}
	if streak, _ := mockPreserved.ValueJSON["streak"].(map[string]any); streak[gptrechargecontract.Signal40012].(float64) != 5 ||
		streak[gptrechargecontract.SignalThrottle42902].(float64) != 2 {
		t.Fatalf("existing mock streaks must be preserved: %#v", mockPreserved.ValueJSON)
	}

	// 全表恰好两行（real + mock），没有重复播种。
	var count int64
	if err := db.Model(&settingsstore.SettingRecord{}).
		Where("key IN ?", []string{
			constants.SettingKeyGptRechargeSubmitBreaker,
			constants.SettingKeyGptRechargeSubmitBreakerMock,
		}).Count(&count).Error; err != nil {
		t.Fatalf("count breaker rows: %v", err)
	}
	if count != 2 {
		t.Fatalf("want exactly 2 breaker rows, got %d", count)
	}
}

// TestEnsureGptRechargeBreakerSeedWithoutDB 数据库句柄未初始化时必须返回错误，
// 不能在 nil 句柄上继续播种（防御分支）。
func TestEnsureGptRechargeBreakerSeedWithoutDB(t *testing.T) {
	original := gormdb.DB
	gormdb.DB = nil
	t.Cleanup(func() { gormdb.DB = original })

	if err := ensureGptRechargeBreakerSeed(); err == nil {
		t.Fatal("expected error when database is not initialized")
	}
}

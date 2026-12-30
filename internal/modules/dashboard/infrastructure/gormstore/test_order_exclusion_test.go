package gormstore

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	walletdomain "github.com/dujiao-next/internal/modules/wallet/domain"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// createExclusionOrder 构造充值父子订单：父单承载总额，子单承载 SKU 快照、
// 商品行与支付/退款关联。withChild=false 时商品行直接挂在父单（覆盖自身匹配分支）。
func createExclusionOrder(t *testing.T, db *gorm.DB, no, status, sku string, amount int64, withChild bool) (parentID, childID uint) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	parent := &orderdomain.Order{
		OrderNo:        no,
		Status:         status,
		Currency:       "CNY",
		TotalAmount:    money.FromDecimal(decimal.NewFromInt(amount)),
		OriginalAmount: money.FromDecimal(decimal.NewFromInt(amount)),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := db.Create(parent).Error; err != nil {
		t.Fatalf("create parent %s: %v", no, err)
	}
	itemOrderID := parent.ID
	if withChild {
		child := &orderdomain.Order{
			OrderNo:        no + "-C1",
			ParentID:       &parent.ID,
			Status:         status,
			Currency:       "CNY",
			TotalAmount:    money.FromDecimal(decimal.NewFromInt(amount)),
			OriginalAmount: money.FromDecimal(decimal.NewFromInt(amount)),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if err := db.Create(child).Error; err != nil {
			t.Fatalf("create child %s: %v", no, err)
		}
		childID = child.ID
		itemOrderID = child.ID
	}
	item := &orderdomain.OrderItem{
		OrderID:         itemOrderID,
		ProductID:       1,
		TitleJSON:       jsonmap.JSON{"zh-CN": no},
		SKUSnapshotJSON: jsonmap.JSON{"sku_code": sku, "plan_type": "mock001"},
		UnitPrice:       money.FromDecimal(decimal.NewFromInt(amount)),
		CostPrice:       money.FromDecimal(decimal.NewFromInt(amount / 2)),
		Quantity:        1,
		TotalPrice:      money.FromDecimal(decimal.NewFromInt(amount)),
		CouponDiscount:  money.FromDecimal(decimal.Zero),
		FulfillmentType: constants.FulfillmentTypeManual,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(item).Error; err != nil {
		t.Fatalf("create item %s: %v", no, err)
	}
	return parent.ID, childID
}

func createExclusionPayment(t *testing.T, db *gorm.DB, channelID, orderID uint, status string, amount, fee float64) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	pay := &paymentdomain.Payment{
		OrderID: orderID, ChannelID: channelID,
		ProviderType: constants.PaymentProviderOfficial, ChannelType: constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		Amount:          money.FromDecimal(decimal.NewFromFloat(amount)),
		FeeAmount:       money.FromDecimal(decimal.NewFromFloat(fee)),
		FeePolicy:       constants.PaymentFeePolicyMerchantAbsorbed,
		Currency:        "CNY", Status: status, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(pay).Error; err != nil {
		t.Fatalf("create payment for %d: %v", orderID, err)
	}
}

func createExclusionRefund(t *testing.T, db *gorm.DB, orderID uint, amount, feeRefund float64) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	record := &orderdomain.OrderRefundRecord{
		UserID: 1, OrderID: orderID, Type: constants.OrderRefundTypeManual,
		Amount:                   money.FromDecimal(decimal.NewFromFloat(amount)),
		Currency:                 "CNY",
		PaymentFeeRefundedAmount: money.FromDecimal(decimal.NewFromFloat(feeRefund)),
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if err := db.Create(record).Error; err != nil {
		t.Fatalf("create refund for %d: %v", orderID, err)
	}
}

func createExclusionWalletFee(t *testing.T, db *gorm.DB, orderID uint, amount float64) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	txn := &walletdomain.Transaction{
		UserID: 1, RechargeOrderID: &orderID, Type: constants.WalletTxnTypeAdminRefund,
		Reference: fmt.Sprintf("recharge-fee-%d", orderID), Amount: money.FromDecimal(decimal.NewFromInt(40)),
		PaymentFeeRefunded:       true,
		PaymentFeeRefundedAmount: money.FromDecimal(decimal.NewFromFloat(amount)),
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if err := db.Create(txn).Error; err != nil {
		t.Fatalf("create wallet fee for %d: %v", orderID, err)
	}
}

func TestDashboardMetricsExcludeInternalTestOrdersByDefault(t *testing.T) {
	repo, db := setupDashboardRepositoryTest(t)
	now := time.Now().UTC().Truncate(time.Second)
	start, end := now.Add(-time.Hour), now.Add(time.Hour)

	channel := &paymentdomain.PaymentChannel{
		Name: "排除测试渠道", ProviderType: constants.PaymentProviderOfficial,
		ChannelType: constants.PaymentChannelTypeAlipay, InteractionMode: constants.PaymentInteractionRedirect,
		IsActive: true,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatal(err)
	}

	_, realChild := createExclusionOrder(t, db, "EXC-REAL-PAID", constants.OrderStatusPaid, "PLUS", 100, true)
	_, mockChild := createExclusionOrder(t, db, "EXC-MOCK-PAID", constants.OrderStatusPaid, gptcontract.TestSKUCode, 100, true)
	createExclusionOrder(t, db, "EXC-REAL-PENDING", constants.OrderStatusPendingPayment, "PLUS", 50, true)
	_, mockPendingChild := createExclusionOrder(t, db, "EXC-MOCK-PENDING", constants.OrderStatusPendingPayment, gptcontract.TestSKUCode, 50, true)

	createExclusionPayment(t, db, channel.ID, realChild, constants.PaymentStatusSuccess, 100, 2)
	createExclusionPayment(t, db, channel.ID, mockChild, constants.PaymentStatusSuccess, 100, 5)
	createExclusionPayment(t, db, channel.ID, mockPendingChild, constants.PaymentStatusFailed, 50, 0)

	// ---- 默认排除 ----
	overview, err := repo.GetOverview(start, end, false)
	if err != nil {
		t.Fatal(err)
	}
	if overview.OrdersTotal != 2 || overview.PaidOrders != 1 || overview.PendingPaymentOrders != 1 {
		t.Fatalf("default order counts = %+v", overview)
	}
	if math.Abs(overview.GMVPaid-100) > 0.000001 {
		t.Fatalf("default GMV want 100 got %.2f", overview.GMVPaid)
	}
	if overview.PaymentsTotal != 1 || overview.PaymentsSuccess != 1 || overview.PaymentsFailed != 0 {
		t.Fatalf("default payment counts = %+v", overview)
	}

	orderTrends, err := repo.GetOrderTrends(start, end, false)
	if err != nil {
		t.Fatal(err)
	}
	var trendTotal, trendPaid int64
	for _, row := range orderTrends {
		trendTotal += row.OrdersTotal
		trendPaid += row.OrdersPaid
	}
	if trendTotal != 2 || trendPaid != 1 {
		t.Fatalf("default order trend total=%d paid=%d", trendTotal, trendPaid)
	}

	paymentTrends, err := repo.GetPaymentTrends(start, end, false)
	if err != nil {
		t.Fatal(err)
	}
	var pSuccess int64
	var pGMV float64
	for _, row := range paymentTrends {
		pSuccess += row.PaymentsSuccess
		pGMV += row.GMVPaid
	}
	if pSuccess != 1 || math.Abs(pGMV-100) > 0.000001 {
		t.Fatalf("default payment trend success=%d gmv=%.2f", pSuccess, pGMV)
	}

	profit, err := repo.GetProfitOverview(start, end, false)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(profit.TotalRevenue-100) > 0.000001 || math.Abs(profit.TotalCost-50) > 0.000001 ||
		math.Abs(profit.PaymentFee-2) > 0.000001 || profit.RefundedCost != 0 {
		t.Fatalf("default profit = %+v", profit)
	}

	products, err := repo.GetTopProducts(start, end, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	var productAmount float64
	for _, row := range products {
		productAmount += row.PaidAmount
		if strings.Contains(row.Title, "MOCK") {
			t.Fatalf("mock order must be excluded from product ranking: %+v", row)
		}
	}
	if math.Abs(productAmount-100) > 0.000001 {
		t.Fatalf("default product ranking amount want 100 got %.2f", productAmount)
	}

	channels, err := repo.GetTopChannels(start, end, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(channels) != 1 || channels[0].SuccessCount != 1 || channels[0].FailedCount != 0 ||
		math.Abs(channels[0].SuccessAmount-100) > 0.000001 {
		t.Fatalf("default channel ranking = %+v", channels)
	}

	alerts, err := repo.GetPaymentOrderAlertCounts(start, end)
	if err != nil {
		t.Fatal(err)
	}
	if alerts.PendingPaymentOrders != 1 || alerts.PaymentsFailed != 0 {
		t.Fatalf("alert counts must exclude test orders by default: %+v", alerts)
	}

	// ---- 显式包含测试单 ----
	overviewAll, err := repo.GetOverview(start, end, true)
	if err != nil {
		t.Fatal(err)
	}
	if overviewAll.OrdersTotal != 4 || overviewAll.PaidOrders != 2 || overviewAll.PendingPaymentOrders != 2 {
		t.Fatalf("include order counts = %+v", overviewAll)
	}
	if math.Abs(overviewAll.GMVPaid-200) > 0.000001 ||
		overviewAll.PaymentsTotal != 3 || overviewAll.PaymentsSuccess != 2 || overviewAll.PaymentsFailed != 1 {
		t.Fatalf("include overview = %+v", overviewAll)
	}

	profitAll, err := repo.GetProfitOverview(start, end, true)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(profitAll.TotalRevenue-200) > 0.000001 || math.Abs(profitAll.TotalCost-100) > 0.000001 ||
		math.Abs(profitAll.PaymentFee-7) > 0.000001 {
		t.Fatalf("include profit = %+v", profitAll)
	}

	productsAll, err := repo.GetTopProducts(start, end, 10, true)
	if err != nil {
		t.Fatal(err)
	}
	var allProductAmount float64
	var sawMock bool
	for _, row := range productsAll {
		allProductAmount += row.PaidAmount
		if strings.Contains(row.Title, "MOCK") {
			sawMock = true
		}
	}
	if !sawMock || math.Abs(allProductAmount-200) > 0.000001 {
		t.Fatalf("include products sawMock=%v amount=%.2f rows=%+v", sawMock, allProductAmount, productsAll)
	}

	channelsAll, err := repo.GetTopChannels(start, end, 10, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(channelsAll) != 1 || channelsAll[0].SuccessCount != 2 || channelsAll[0].FailedCount != 1 ||
		math.Abs(channelsAll[0].SuccessAmount-200) > 0.000001 {
		t.Fatalf("include channels = %+v", channelsAll)
	}
}

// 退款调整：测试子单的退款金额、成本冲回与手续费退回均不进入默认利润；真实退款仍按比例冲回。
func TestDashboardProfitExcludesRefundsOfTestOrders(t *testing.T) {
	repo, db := setupDashboardRepositoryTest(t)
	now := time.Now().UTC().Truncate(time.Second)
	start, end := now.Add(-time.Hour), now.Add(time.Hour)

	_, realChild := createExclusionOrder(t, db, "EXC-REFUND-REAL", constants.OrderStatusRefunded, "PLUS", 100, true)
	_, mockChild := createExclusionOrder(t, db, "EXC-REFUND-MOCK", constants.OrderStatusRefunded, gptcontract.TestSKUCode, 100, true)

	createExclusionRefund(t, db, realChild, 20, 1)
	createExclusionRefund(t, db, mockChild, 30, 1.5)
	createExclusionPayment(t, db, 0, realChild, constants.PaymentStatusSuccess, 100, 2)
	createExclusionPayment(t, db, 0, mockChild, constants.PaymentStatusSuccess, 100, 5)

	def, err := repo.GetProfitOverview(start, end, false)
	if err != nil {
		t.Fatal(err)
	}
	// 真实：收入 100-20=80；成本冲回 50*(20/100)=10；手续费净额 2-1=1。
	if math.Abs(def.TotalRevenue-80) > 0.000001 ||
		math.Abs(def.RefundedCost-10) > 0.000001 ||
		math.Abs(def.PaymentFee-1) > 0.000001 {
		t.Fatalf("default refund profit = %+v", def)
	}

	all, err := repo.GetProfitOverview(start, end, true)
	if err != nil {
		t.Fatal(err)
	}
	// 包含测试单：收入 200-(20+30)=150；成本冲回 10+15=25；手续费 (2+5)-(1+1.5)=4.5。
	if math.Abs(all.TotalRevenue-150) > 0.000001 ||
		math.Abs(all.RefundedCost-25) > 0.000001 ||
		math.Abs(all.PaymentFee-4.5) > 0.000001 {
		t.Fatalf("include refund profit = %+v", all)
	}
}

// 充值手续费退回（wallet_transactions.recharge_order_id）同样按测试订单排除。
func TestDashboardRechargeFeeRefundExcludesTestOrder(t *testing.T) {
	repo, db := setupDashboardRepositoryTest(t)
	now := time.Now().UTC().Truncate(time.Second)
	start, end := now.Add(-time.Hour), now.Add(time.Hour)

	_, realChild := createExclusionOrder(t, db, "EXC-WALLET-REAL", constants.OrderStatusRefunded, "PLUS", 100, true)
	_, mockChild := createExclusionOrder(t, db, "EXC-WALLET-MOCK", constants.OrderStatusRefunded, gptcontract.TestSKUCode, 100, true)

	createExclusionWalletFee(t, db, realChild, 1)
	createExclusionWalletFee(t, db, mockChild, 5)

	def, err := repo.GetProfitOverview(start, end, false)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(def.PaymentFee-(-1)) > 0.000001 {
		t.Fatalf("default wallet fee refund want -1 got %.2f (%+v)", def.PaymentFee, def)
	}

	all, err := repo.GetProfitOverview(start, end, true)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(all.PaymentFee-(-6)) > 0.000001 {
		t.Fatalf("include wallet fee refund want -6 got %.2f", all.PaymentFee)
	}
}

// 父单统计通过 parent_id 关联子单快照识别测试单：测试父单默认排除、显式包含时可见。
func TestDashboardParentOrderExclusionViaChildItems(t *testing.T) {
	repo, db := setupDashboardRepositoryTest(t)
	now := time.Now().UTC().Truncate(time.Second)
	start, end := now.Add(-time.Hour), now.Add(time.Hour)

	createExclusionOrder(t, db, "EXC-PARENT-REAL", constants.OrderStatusPaid, "PLUS", 100, true)
	createExclusionOrder(t, db, "EXC-PARENT-MOCK", constants.OrderStatusPaid, gptcontract.TestSKUCode, 100, true)

	def, err := repo.GetOverview(start, end, false)
	if err != nil {
		t.Fatal(err)
	}
	if def.OrdersTotal != 1 || math.Abs(def.GMVPaid-100) > 0.000001 {
		t.Fatalf("parent/child default overview = %+v", def)
	}

	all, err := repo.GetOverview(start, end, true)
	if err != nil {
		t.Fatal(err)
	}
	if all.OrdersTotal != 2 || math.Abs(all.GMVPaid-200) > 0.000001 {
		t.Fatalf("parent/child include overview = %+v", all)
	}
}

// 排除谓词的方言表达式：SQLite/Postgres 均参数化且覆盖父/子关联。
func TestInternalTestOrderExistsSQLDialect(t *testing.T) {
	sqlite := internalTestOrderExistsSQL("sqlite", "orders.id")
	if !containsDashboardFragments(sqlite,
		"UPPER(TRIM(json_extract(oi.sku_snapshot_json, '$.sku_code'))) = ?",
		"oi.order_id = orders.id",
		"child.parent_id = orders.id",
	) {
		t.Fatalf("sqlite predicate unexpected: %s", sqlite)
	}
	if strings.Count(sqlite, "?") != 1 {
		t.Fatalf("sqlite must have one placeholder: %s", sqlite)
	}

	postgres := internalTestOrderExistsSQL("postgres", "payments.order_id")
	if !containsDashboardFragments(postgres,
		"UPPER(TRIM(oi.sku_snapshot_json::jsonb->>'sku_code')) = ?",
		"oi.order_id = payments.order_id",
		"child.parent_id = payments.order_id",
	) {
		t.Fatalf("postgres predicate unexpected: %s", postgres)
	}
	if strings.Count(postgres, "?") != 1 {
		t.Fatalf("postgres must have one placeholder: %s", postgres)
	}

	mysql := internalTestOrderExistsSQL("mysql", "orders.id")
	if !containsDashboardFragments(mysql,
		"UPPER(TRIM(JSON_UNQUOTE(JSON_EXTRACT(oi.sku_snapshot_json, '$.sku_code')))) = ?",
		"oi.order_id = orders.id",
	) {
		t.Fatalf("mysql predicate unexpected: %s", mysql)
	}
	if strings.Count(mysql, "?") != 1 {
		t.Fatalf("mysql must have one placeholder: %s", mysql)
	}

	// 绑定值也必须是大写 trim 后的规范编码（即使调用方传入小写/空格）。
	normalizedSQL, normalizedArgs := excludeInternalTestOrders(nil, "orders.id")
	if !strings.Contains(normalizedSQL, "UPPER(TRIM(") {
		t.Fatalf("exclusion SQL must normalize JSON sku_code: %s", normalizedSQL)
	}
	if len(normalizedArgs) != 1 || normalizedArgs[0] != "MOCK001" {
		t.Fatalf("normalized args = %#v, want [MOCK001]", normalizedArgs)
	}
}

func containsDashboardFragments(value string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(value, part) {
			return false
		}
	}
	return true
}

// TestDashboardExcludesNormalizedTestSKUVariants 覆盖 R2-I1：订单快照 SKU 为
// 小写或带空格时，默认报表（include_test_orders=false）仍按归一编码排除；显式包含时计入。
func TestDashboardExcludesNormalizedTestSKUVariants(t *testing.T) {
	for _, skuCode := range []string{"mock001", " Mock001 "} {
		t.Run(skuCode, func(t *testing.T) {
			repo, db := setupDashboardRepositoryTest(t)
			now := time.Now().UTC().Truncate(time.Second)
			start, end := now.Add(-time.Hour), now.Add(time.Hour)

			createExclusionOrder(t, db, "EXC-NORM-"+skuCode, constants.OrderStatusPaid, skuCode, 100, true)

			excluded, err := repo.GetOverview(start, end, false)
			if err != nil {
				t.Fatalf("default overview failed: %v", err)
			}
			if excluded.OrdersTotal != 0 {
				t.Fatalf("lowercase/whitespace test SKU must be excluded by default, got total=%d", excluded.OrdersTotal)
			}

			included, err := repo.GetOverview(start, end, true)
			if err != nil {
				t.Fatalf("include overview failed: %v", err)
			}
			if included.OrdersTotal != 1 {
				t.Fatalf("include_test_orders=true should count the order, got %d", included.OrdersTotal)
			}
		})
	}
}

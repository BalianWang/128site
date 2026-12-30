package application

import (
	"context"
	"strings"
	"testing"
	"time"

	dashboardcontract "github.com/dujiao-next/internal/modules/dashboard/contract"
	reportingdomain "github.com/dujiao-next/internal/modules/reporting/domain"
	settingsstorefront "github.com/dujiao-next/internal/modules/settings/schema/storefront"
)

type testOrderCall struct {
	method  string
	include bool
}

type dashboardServiceRepoStub struct {
	overview              dashboardcontract.OverviewRow
	profitOverview        dashboardcontract.ProfitOverviewRow
	profitTrends          []dashboardcontract.ProfitTrendRow
	stock                 dashboardcontract.StockStatsRow
	lastIncludeTestOrders bool
	includeCalls          []testOrderCall
}

func (s *dashboardServiceRepoStub) recordTestOrder(method string, includeTestOrders bool) {
	s.lastIncludeTestOrders = includeTestOrders
	s.includeCalls = append(s.includeCalls, testOrderCall{method: method, include: includeTestOrders})
}

func (s *dashboardServiceRepoStub) GetOverview(startAt, endAt time.Time, includeTestOrders bool) (dashboardcontract.OverviewRow, error) {
	s.recordTestOrder("GetOverview", includeTestOrders)
	return s.overview, nil
}

func (s *dashboardServiceRepoStub) GetPaymentOrderAlertCounts(startAt, endAt time.Time) (dashboardcontract.PaymentOrderAlertCountsRow, error) {
	return dashboardcontract.PaymentOrderAlertCountsRow{}, nil
}

func (s *dashboardServiceRepoStub) GetOrderTrends(startAt, endAt time.Time, includeTestOrders bool) ([]dashboardcontract.OrderTrendRow, error) {
	s.recordTestOrder("GetOrderTrends", includeTestOrders)
	return []dashboardcontract.OrderTrendRow{}, nil
}

func (s *dashboardServiceRepoStub) GetPaymentTrends(startAt, endAt time.Time, includeTestOrders bool) ([]dashboardcontract.PaymentTrendRow, error) {
	s.recordTestOrder("GetPaymentTrends", includeTestOrders)
	return []dashboardcontract.PaymentTrendRow{}, nil
}

func (s *dashboardServiceRepoStub) GetStockStats(lowStockThreshold int64) (dashboardcontract.StockStatsRow, error) {
	return s.stock, nil
}

func (s *dashboardServiceRepoStub) GetInventoryAlertItems(lowStockThreshold int64) ([]dashboardcontract.InventoryAlertRow, error) {
	return []dashboardcontract.InventoryAlertRow{}, nil
}

func (s *dashboardServiceRepoStub) GetTopProducts(startAt, endAt time.Time, limit int, includeTestOrders bool) ([]dashboardcontract.ProductRankingRow, error) {
	s.recordTestOrder("GetTopProducts", includeTestOrders)
	return []dashboardcontract.ProductRankingRow{}, nil
}

func (s *dashboardServiceRepoStub) GetProfitOverview(startAt, endAt time.Time, includeTestOrders bool) (dashboardcontract.ProfitOverviewRow, error) {
	s.recordTestOrder("GetProfitOverview", includeTestOrders)
	return s.profitOverview, nil
}

func (s *dashboardServiceRepoStub) GetProfitTrends(startAt, endAt time.Time, includeTestOrders bool) ([]dashboardcontract.ProfitTrendRow, error) {
	s.recordTestOrder("GetProfitTrends", includeTestOrders)
	return s.profitTrends, nil
}

func (s *dashboardServiceRepoStub) GetTopChannels(startAt, endAt time.Time, limit int, includeTestOrders bool) ([]dashboardcontract.ChannelRankingRow, error) {
	s.recordTestOrder("GetTopChannels", includeTestOrders)
	return []dashboardcontract.ChannelRankingRow{}, nil
}

func (s *dashboardServiceRepoStub) GetTotalUserBalance() (float64, error) {
	return 0, nil
}

type dashboardSettingReaderStub struct {
	setting settingsstorefront.DashboardSetting
}

func (s dashboardSettingReaderStub) GetDashboardSetting() (settingsstorefront.DashboardSetting, error) {
	return s.setting, nil
}

func TestDashboardOverviewUsesPaidOrdersForPaymentConversionRate(t *testing.T) {
	service := NewService(&dashboardServiceRepoStub{
		overview: dashboardcontract.OverviewRow{
			OrdersTotal:     10,
			PaidOrders:      6,
			CompletedOrders: 3,
			PaymentsTotal:   5,
			PaymentsSuccess: 4,
			Currency:        "cny",
			GMVPaid:         120,
		},
		stock: dashboardcontract.StockStatsRow{},
	}, nil)

	response, err := service.GetOverview(context.Background(), reportingdomain.Query{
		Range:    "today",
		Timezone: "Asia/Shanghai",
	})
	if err != nil {
		t.Fatalf("get overview failed: %v", err)
	}
	if response.Currency != "CNY" {
		t.Fatalf("currency want CNY got %s", response.Currency)
	}
	if response.Funnel.PaymentConversionRate != "60.00" {
		t.Fatalf("payment conversion rate want 60.00 got %s", response.Funnel.PaymentConversionRate)
	}
	if response.KPI.PaymentSuccessRate != "80.00" {
		t.Fatalf("payment success rate want 80.00 got %s", response.KPI.PaymentSuccessRate)
	}
}

func TestDashboardOverviewBuildsInventoryAlertsFromStockStats(t *testing.T) {
	service := NewService(&dashboardServiceRepoStub{
		overview: dashboardcontract.OverviewRow{
			PendingPaymentOrders: 25,
			PaymentsFailed:       12,
		},
		stock: dashboardcontract.StockStatsRow{
			OutOfStockProducts: 2,
			LowStockProducts:   1,
		},
	}, nil)

	response, err := service.GetOverview(context.Background(), reportingdomain.Query{
		Range:    "today",
		Timezone: "Asia/Shanghai",
	})
	if err != nil {
		t.Fatalf("get overview failed: %v", err)
	}
	if len(response.Alerts) != 4 {
		t.Fatalf("alerts len want 4 got %d", len(response.Alerts))
	}
	if response.Alerts[0].Type != "out_of_stock_products" || response.Alerts[0].Value != 2 {
		t.Fatalf("unexpected first alert: %+v", response.Alerts[0])
	}
}

func TestDashboardOverviewAppliesRefundCostPolicy(t *testing.T) {
	repo := &dashboardServiceRepoStub{
		profitOverview: dashboardcontract.ProfitOverviewRow{
			TotalRevenue: 0,
			TotalCost:    3,
			RefundedCost: 3,
		},
	}
	query := reportingdomain.Query{
		Range:        "today",
		Timezone:     "Asia/Shanghai",
		ForceRefresh: true,
	}

	withoutReversal, err := NewService(repo, nil).GetOverview(context.Background(), query)
	if err != nil {
		t.Fatalf("get overview without cost reversal failed: %v", err)
	}
	if withoutReversal.KPI.TotalCost != "3.00" || withoutReversal.KPI.TotalProfit != "-3.00" {
		t.Fatalf("unexpected metrics without cost reversal: %+v", withoutReversal.KPI)
	}

	setting := settingsstorefront.DefaultDashboardSetting()
	setting.Accounting.RefundReversesCost = true
	withReversal, err := NewService(repo, dashboardSettingReaderStub{setting: setting}).GetOverview(context.Background(), query)
	if err != nil {
		t.Fatalf("get overview with cost reversal failed: %v", err)
	}
	if withReversal.KPI.TotalCost != "0.00" || withReversal.KPI.TotalProfit != "0.00" {
		t.Fatalf("unexpected metrics with cost reversal: %+v", withReversal.KPI)
	}
}

func TestEffectiveDashboardCostSupportsCrossPeriodRefundAdjustment(t *testing.T) {
	if got := effectiveDashboardCost(20, 12, false); got != 20 {
		t.Fatalf("disabled cost reversal want 20 got %.2f", got)
	}
	if got := effectiveDashboardCost(20, 12, true); got != 8 {
		t.Fatalf("enabled cost reversal want 8 got %.2f", got)
	}
	if got := effectiveDashboardCost(0, 12, true); got != -12 {
		t.Fatalf("cross-period cost reversal want -12 got %.2f", got)
	}
}

func TestDashboardProfitDeductsPaymentFees(t *testing.T) {
	service := NewService(&dashboardServiceRepoStub{
		overview: dashboardcontract.OverviewRow{Currency: "CNY"},
		profitOverview: dashboardcontract.ProfitOverviewRow{
			TotalRevenue: 100,
			TotalCost:    40,
			PaymentFee:   3,
		},
	}, nil)

	response, err := service.GetOverview(context.Background(), reportingdomain.Query{
		Range:    "today",
		Timezone: "Asia/Shanghai",
	})
	if err != nil {
		t.Fatalf("get overview failed: %v", err)
	}
	if response.KPI.TotalCost != "43.00" || response.KPI.PaymentFee != "3.00" || response.KPI.TotalProfit != "57.00" || response.KPI.ProfitMargin != "57.00" {
		t.Fatalf("unexpected profit KPI: %+v", response.KPI)
	}
}

func TestDashboardProfitCombinesRefundCostReversalAndPaymentFees(t *testing.T) {
	setting := settingsstorefront.DefaultDashboardSetting()
	setting.Accounting.RefundReversesCost = true
	service := NewService(&dashboardServiceRepoStub{
		overview: dashboardcontract.OverviewRow{Currency: "CNY"},
		profitOverview: dashboardcontract.ProfitOverviewRow{
			TotalRevenue: 100,
			TotalCost:    40,
			RefundedCost: 10,
			PaymentFee:   3,
		},
	}, dashboardSettingReaderStub{setting: setting})

	response, err := service.GetOverview(context.Background(), reportingdomain.Query{
		Range:    "today",
		Timezone: "Asia/Shanghai",
	})
	if err != nil {
		t.Fatalf("get overview failed: %v", err)
	}
	if response.KPI.TotalCost != "33.00" || response.KPI.PaymentFee != "3.00" || response.KPI.TotalProfit != "67.00" || response.KPI.ProfitMargin != "67.00" {
		t.Fatalf("unexpected combined profit KPI: %+v", response.KPI)
	}
}

var _ dashboardcontract.Repository = (*dashboardServiceRepoStub)(nil)
var _ dashboardcontract.SettingReader = dashboardSettingReaderStub{}

// include_test_orders 必须沿 handler(reporting.Query) → service → repository 贯通；
// Overview/Profit、Trends(Order/Payment/Profit)、Ranking(Product/Channel) 的每个
// 带状态过滤的查询都要收到同一个开关；默认零值必须为排除（false）。
func TestDashboardIncludeTestOrdersForwardedToEveryRepositoryQuery(t *testing.T) {
	cases := []struct {
		name     string
		setFlag  bool
		include  bool
		wantBool bool
	}{
		{name: "zero_value_default_excludes_test_orders", setFlag: false, wantBool: false},
		{name: "explicit_false_excludes_test_orders", setFlag: true, include: false, wantBool: false},
		{name: "explicit_true_includes_test_orders", setFlag: true, include: true, wantBool: true},
	}

	overviewMethods := []string{"GetOverview", "GetProfitOverview"}
	trendMethods := []string{"GetOrderTrends", "GetPaymentTrends", "GetProfitTrends"}
	rankingMethods := []string{"GetTopProducts", "GetTopChannels"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &dashboardServiceRepoStub{
				overview:       dashboardcontract.OverviewRow{Currency: "CNY"},
				profitOverview: dashboardcontract.ProfitOverviewRow{},
			}
			service := NewService(repo, nil)
			query := reportingdomain.Query{
				Range:        "7d",
				Timezone:     "Asia/Shanghai",
				ForceRefresh: true,
			}
			if tc.setFlag {
				query.IncludeTestOrders = tc.include
			}

			repo.includeCalls = nil
			if _, err := service.GetOverview(context.Background(), query); err != nil {
				t.Fatalf("GetOverview: %v", err)
			}
			assertForwardedMethods(t, repo.includeCalls, overviewMethods, tc.wantBool)

			repo.includeCalls = nil
			if _, err := service.GetTrends(context.Background(), query); err != nil {
				t.Fatalf("GetTrends: %v", err)
			}
			assertForwardedMethods(t, repo.includeCalls, trendMethods, tc.wantBool)

			repo.includeCalls = nil
			if _, err := service.GetRankings(context.Background(), query); err != nil {
				t.Fatalf("GetRankings: %v", err)
			}
			assertForwardedMethods(t, repo.includeCalls, rankingMethods, tc.wantBool)
		})
	}
}

func assertForwardedMethods(t *testing.T, calls []testOrderCall, wantMethods []string, wantInclude bool) {
	t.Helper()
	if len(calls) != len(wantMethods) {
		t.Fatalf("expected %d filtered repository calls %v, got %d: %+v", len(wantMethods), wantMethods, len(calls), calls)
	}
	for index, wantMethod := range wantMethods {
		if calls[index].method != wantMethod {
			t.Fatalf("call %d method=%q want %q (all=%+v)", index, calls[index].method, wantMethod, calls)
		}
		if calls[index].include != wantInclude {
			t.Fatalf("%s include=%v want %v", wantMethod, calls[index].include, wantInclude)
		}
	}
}

// 缓存键末位是 include_test_orders：默认与显式包含必须落到不同键，避免测试单聚合结果
// 被默认口径缓存污染（反之亦然）。键构造为纯函数，这里直接固化格式契约。
func TestDashboardCacheKeysIsolateIncludeTestOrders(t *testing.T) {
	setting := settingsstorefront.DefaultDashboardSetting()
	const rangeName = "7d"
	const timezone = "Asia/Shanghai"
	const startUnix int64 = 1_700_000_000
	const endUnix int64 = 1_700_604_800

	overviewFalse := dashboardOverviewCacheKey(rangeName, timezone, startUnix, endUnix, setting, false)
	overviewTrue := dashboardOverviewCacheKey(rangeName, timezone, startUnix, endUnix, setting, true)
	trendsFalse := dashboardTrendsCacheKey(rangeName, timezone, startUnix, endUnix, setting.Accounting.RefundReversesCost, false)
	trendsTrue := dashboardTrendsCacheKey(rangeName, timezone, startUnix, endUnix, setting.Accounting.RefundReversesCost, true)
	rankingsFalse := dashboardRankingsCacheKey(rangeName, timezone, startUnix, endUnix, setting.Ranking.TopProductsLimit, setting.Ranking.TopChannelsLimit, false)
	rankingsTrue := dashboardRankingsCacheKey(rangeName, timezone, startUnix, endUnix, setting.Ranking.TopProductsLimit, setting.Ranking.TopChannelsLimit, true)

	for name, pair := range map[string][2]string{
		"overview": {overviewFalse, overviewTrue},
		"trends":   {trendsFalse, trendsTrue},
		"rankings": {rankingsFalse, rankingsTrue},
	} {
		if pair[0] == pair[1] {
			t.Fatalf("%s cache keys must differ by include flag: %s", name, pair[0])
		}
		if !strings.HasSuffix(pair[0], ":false") || !strings.HasSuffix(pair[1], ":true") {
			t.Fatalf("%s keys must end with the include boolean, got false=%q true=%q", name, pair[0], pair[1])
		}
	}

	// 同参数稳定（不引入随机后缀导致缓存失效）。
	if again := dashboardOverviewCacheKey(rangeName, timezone, startUnix, endUnix, setting, false); again != overviewFalse {
		t.Fatalf("overview cache key not stable: %q != %q", again, overviewFalse)
	}
}

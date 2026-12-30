package gormstore

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	orderriskdomain "github.com/dujiao-next/internal/modules/orderrisk/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupRiskGateDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "risk-gate.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&orderdomain.Order{}, &orderdomain.OrderItem{}, &orderriskdomain.LockKey{}); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(10)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func TestRiskGateCountsOnlyMatchingPendingIdentityAndProducts(t *testing.T) {
	db := setupRiskGateDB(t)
	store := New(db, "risk-gate-test-secret")
	riskIP := "1.2.3.4"

	guestParent := orderdomain.Order{OrderNo: "guest-parent", UserID: 0, Status: constants.OrderStatusPendingPayment, Currency: "USD", RiskIP: riskIP}
	if err := db.Create(&guestParent).Error; err != nil {
		t.Fatal(err)
	}
	guestChild := orderdomain.Order{OrderNo: "guest-child", ParentID: &guestParent.ID, UserID: 0, Status: constants.OrderStatusPendingPayment, Currency: "USD", RiskIP: riskIP}
	if err := db.Create(&guestChild).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&orderdomain.OrderItem{OrderID: guestChild.ID, ProductID: 7, TitleJSON: jsonmap.JSON{}, Quantity: 2}).Error; err != nil {
		t.Fatal(err)
	}
	for _, order := range []orderdomain.Order{
		{OrderNo: "member-parent", UserID: 9, Status: constants.OrderStatusPendingPayment, Currency: "USD", RiskIP: riskIP},
		{OrderNo: "canceled-guest", UserID: 0, Status: constants.OrderStatusCanceled, Currency: "USD", RiskIP: riskIP},
		{OrderNo: "other-ip", UserID: 0, Status: constants.OrderStatusPendingPayment, Currency: "USD", RiskIP: "5.6.7.8"},
	} {
		if err := db.Create(&order).Error; err != nil {
			t.Fatal(err)
		}
	}

	guestCount, err := store.CountPendingGuestByRiskIP(riskIP)
	if err != nil || guestCount != 1 {
		t.Fatalf("guest count=%d err=%v", guestCount, err)
	}
	memberCount, err := store.CountPendingMemberByRiskIP(riskIP)
	if err != nil || memberCount != 1 {
		t.Fatalf("member count=%d err=%v", memberCount, err)
	}
	quantities, err := store.SumPendingGuestQuantityByRiskIP(riskIP, []uint{7, 8})
	if err != nil || quantities[7] != 2 || quantities[8] != 0 {
		t.Fatalf("quantities=%v err=%v", quantities, err)
	}
}

func TestRiskGateSerializesConcurrentGuestQuotaChecks(t *testing.T) {
	db := setupRiskGateDB(t)
	store := New(db, "risk-gate-test-secret")
	const limit = int64(2)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	errorsCh := make(chan error, 12)
	start := make(chan struct{})

	for index := 0; index < 12; index++ {
		index := index
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := store.db.Transaction(func(dbtx *gorm.DB) error {
				txStore := &Store{db: dbtx, guestCredentialSecret: store.guestCredentialSecret}
				if err := txStore.LockRiskKeys([]string{"guest:ip:1.2.3.4"}); err != nil {
					return err
				}
				count, err := txStore.CountPendingGuestByRiskIP("1.2.3.4")
				if err != nil {
					return err
				}
				if count >= limit {
					return errQuotaReached
				}
				time.Sleep(5 * time.Millisecond)
				order := &orderdomain.Order{
					OrderNo:  fmt.Sprintf("concurrent-%d", index),
					UserID:   0,
					Status:   constants.OrderStatusPendingPayment,
					Currency: "USD",
					RiskIP:   "1.2.3.4",
				}
				if err := txStore.Create(order, nil); err != nil {
					return err
				}
				allowed.Add(1)
				return nil
			})
			if err != nil && !errors.Is(err, errQuotaReached) {
				errorsCh <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		t.Fatalf("unexpected concurrent transaction error: %v", err)
	}
	if allowed.Load() != limit {
		t.Fatalf("allowed=%d, want %d", allowed.Load(), limit)
	}
	count, err := store.CountPendingGuestByRiskIP("1.2.3.4")
	if err != nil || count != limit {
		t.Fatalf("persisted count=%d err=%v", count, err)
	}
	var locks []orderriskdomain.LockKey
	if err := db.Find(&locks).Error; err != nil {
		t.Fatal(err)
	}
	if len(locks) != 1 || locks[0].KeyHash == "guest:ip:1.2.3.4" {
		t.Fatalf("expected one hashed lock key, got %#v", locks)
	}
}

var errQuotaReached = errors.New("quota reached")

func TestCountOrdersBySKUSinceUsesOrderCreatedAtAndDistinctOrder(t *testing.T) {
	db := setupRiskGateDB(t)
	store := New(db, "risk-gate-test-secret")
	// 2026-12-29 00:00:00 UTC+8 == 2026-12-28 16:00:00 UTC。
	since := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	createSKUCountFamily(t, db, "old", since.Add(-time.Second), nil, "MOCK001")
	createSKUCountFamily(t, db, "boundary", since, nil, "MOCK001")
	laterParent := createSKUCountOrder(t, db, "later-parent", since.Add(time.Hour), nil)
	createSKUCountOrder(t, db, "later-child", since.Add(time.Hour+time.Minute), &laterParent.ID)
	createSKUCountItem(t, db, laterParent.ID, "MOCK001", since.Add(time.Hour+time.Minute))
	createSKUCountItem(t, db, laterParent.ID, "MOCK001", since.Add(time.Hour+time.Minute))
	createSKUCountFamily(t, db, "real", since.Add(30*time.Minute), nil, "PLUS")

	got, err := store.CountOrdersBySKUSince("MOCK001", since)
	if err != nil {
		t.Fatalf("CountOrdersBySKUSince failed: %v", err)
	}
	if got != 2 {
		t.Fatalf("count = %d, want boundary order and later order with duplicate items (old/real excluded)", got)
	}

	allDay, err := store.CountOrdersBySKUSince("MOCK001", since.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("count all day failed: %v", err)
	}
	if allDay != 3 {
		t.Fatalf("all-day count = %d, want old+boundary+later", allDay)
	}

	realCount, err := store.CountOrdersBySKUSince("PLUS", since)
	if err != nil {
		t.Fatalf("count real sku failed: %v", err)
	}
	if realCount != 1 {
		t.Fatalf("real SKU count = %d, want 1", realCount)
	}
}

func TestCountOrdersBySKUSinceCountsEveryStatusIncludingCanceledAndRefunded(t *testing.T) {
	db := setupRiskGateDB(t)
	store := New(db, "risk-gate-test-secret")
	since := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)

	// 配额口径是“当日新建订单”，不按状态过滤：待支付、履约中、已完成、已取消（含支付
	// 失败/超时/风控关闭，这些结果在状态机上归为 canceled）、部分退款与全额退款都占用配额。
	statuses := []string{
		constants.OrderStatusPendingPayment,
		constants.OrderStatusPaid,
		constants.OrderStatusFulfilling,
		constants.OrderStatusPartiallyDelivered,
		constants.OrderStatusDelivered,
		constants.OrderStatusCompleted,
		constants.OrderStatusCanceled,
		constants.OrderStatusPartiallyRefunded,
		constants.OrderStatusRefunded,
	}
	for index, status := range statuses {
		createdAt := since.Add(time.Duration(index+1) * time.Minute)
		order := orderdomain.Order{
			OrderNo:   fmt.Sprintf("status-%s", status),
			Status:    status,
			Currency:  "CNY",
			BizType:   "gpt_recharge",
			CreatedAt: createdAt,
			UpdatedAt: createdAt,
		}
		if err := db.Create(&order).Error; err != nil {
			t.Fatalf("create order %s: %v", status, err)
		}
		createSKUCountItem(t, db, order.ID, "MOCK001", createdAt)
	}

	// 软删除订单（及其商品行）不参与统计。
	deletedAt := since.Add(20 * time.Minute)
	deleted := orderdomain.Order{
		OrderNo:   "status-deleted",
		Status:    constants.OrderStatusCanceled,
		Currency:  "CNY",
		BizType:   "gpt_recharge",
		CreatedAt: deletedAt,
		UpdatedAt: deletedAt,
	}
	if err := db.Create(&deleted).Error; err != nil {
		t.Fatalf("create deleted order: %v", err)
	}
	createSKUCountItem(t, db, deleted.ID, "MOCK001", deletedAt)
	if err := db.Exec("UPDATE orders SET deleted_at = ? WHERE id = ?", deletedAt, deleted.ID).Error; err != nil {
		t.Fatalf("soft delete order: %v", err)
	}

	got, err := store.CountOrdersBySKUSince("MOCK001", since)
	if err != nil {
		t.Fatalf("CountOrdersBySKUSince failed: %v", err)
	}
	if want := int64(len(statuses)); got != want {
		t.Fatalf("count=%d, want %d (all non-deleted statuses, including canceled/refunded)", got, want)
	}
}

func TestCountOrdersBySKUSinceRejectsInvalidArgumentsAndClosedDB(t *testing.T) {
	db := setupRiskGateDB(t)
	store := New(db, "risk-gate-test-secret")
	if count, err := store.CountOrdersBySKUSince("", time.Now()); err == nil || count != 0 {
		t.Fatalf("empty sku: count=%d err=%v", count, err)
	}
	if count, err := store.CountOrdersBySKUSince("MOCK001", time.Time{}); err == nil || count != 0 {
		t.Fatalf("zero since: count=%d err=%v", count, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CountOrdersBySKUSince("MOCK001", time.Now()); err == nil {
		t.Fatal("closed database must return a query error")
	}
}

func TestSKUCodeJSONConditionSupportsSQLiteAndPostgres(t *testing.T) {
	sqlite := skuCodeJSONCondition("sqlite", "oi")
	wantSQLite := "UPPER(TRIM(json_extract(oi.sku_snapshot_json, '$.sku_code'))) = ?"
	if sqlite != wantSQLite {
		t.Fatalf("sqlite expression = %q, want %q", sqlite, wantSQLite)
	}
	postgres := skuCodeJSONCondition("postgres", "oi")
	wantPostgres := "UPPER(TRIM(oi.sku_snapshot_json::jsonb->>'sku_code')) = ?"
	if postgres != wantPostgres {
		t.Fatalf("postgres expression = %q, want %q", postgres, wantPostgres)
	}
	mysql := skuCodeJSONCondition("mysql", "oi")
	wantMySQL := "UPPER(TRIM(JSON_UNQUOTE(JSON_EXTRACT(oi.sku_snapshot_json, '$.sku_code')))) = ?"
	if mysql != wantMySQL {
		t.Fatalf("mysql expression = %q, want %q", mysql, wantMySQL)
	}
}

func createSKUCountFamily(t *testing.T, db *gorm.DB, label string, createdAt time.Time, parentID *uint, skuCode string) {
	t.Helper()
	parent := createSKUCountOrder(t, db, label+"-parent", createdAt, parentID)
	child := createSKUCountOrder(t, db, label+"-child", createdAt, &parent.ID)
	createSKUCountItem(t, db, child.ID, skuCode, createdAt)
}

func createSKUCountOrder(t *testing.T, db *gorm.DB, orderNo string, createdAt time.Time, parentID *uint) orderdomain.Order {
	t.Helper()
	order := orderdomain.Order{
		OrderNo:   orderNo,
		ParentID:  parentID,
		Status:    constants.OrderStatusPendingPayment,
		Currency:  "CNY",
		BizType:   "gpt_recharge",
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	}
	if err := db.Create(&order).Error; err != nil {
		t.Fatalf("create order %s: %v", orderNo, err)
	}
	return order
}

func createSKUCountItem(t *testing.T, db *gorm.DB, orderID uint, skuCode string, createdAt time.Time) {
	t.Helper()
	item := orderdomain.OrderItem{
		OrderID:         orderID,
		ProductID:       1,
		SKUID:           1,
		TitleJSON:       jsonmap.JSON{"zh-CN": "充值套餐"},
		SKUSnapshotJSON: jsonmap.JSON{"sku_code": skuCode},
		FulfillmentType: "gpt_recharge",
		CreatedAt:       createdAt,
		UpdatedAt:       createdAt,
	}
	if err := db.Create(&item).Error; err != nil {
		t.Fatalf("create item for order %d: %v", orderID, err)
	}
}

// TestCountOrdersBySKUSinceNormalizesSnapshotAndArgument 覆盖 R2-I1：订单快照中的
// 测试编码若为小写或带首尾空格（历史/直写数据），按大写 trim 后的 MOCK001 统计仍应命中；
// 传入小写/空格的查询参数同样归一，真实套餐不应被误计入。
func TestCountOrdersBySKUSinceNormalizesSnapshotAndArgument(t *testing.T) {
	db := setupRiskGateDB(t)
	store := New(db, "risk-gate-test-secret")
	since := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)

	createSKUCountFamily(t, db, "lowercase-mock", since, nil, "mock001")
	createSKUCountFamily(t, db, "spaced-mock", since, nil, " Mock001 ")

	got, err := store.CountOrdersBySKUSince("MOCK001", since)
	if err != nil {
		t.Fatalf("count canonical MOCK001 failed: %v", err)
	}
	if got != 2 {
		t.Fatalf("canonical count = %d, want 2 (lowercase/whitespace snapshots)", got)
	}

	gotVariant, err := store.CountOrdersBySKUSince(" mock001 ", since)
	if err != nil {
		t.Fatalf("count variant argument failed: %v", err)
	}
	if gotVariant != 2 {
		t.Fatalf("normalized argument count = %d, want 2", gotVariant)
	}

	real, err := store.CountOrdersBySKUSince("PLUS", since)
	if err != nil {
		t.Fatalf("real sku count failed: %v", err)
	}
	if real != 0 {
		t.Fatalf("real PLUS count = %d, want 0", real)
	}
}

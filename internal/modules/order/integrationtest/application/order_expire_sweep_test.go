package application_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// setupExpireSweepDB 创建独立文件型 SQLite：WAL 与 busy_timeout 用于并发/事务测试，
// 每个用例使用 t.TempDir 下的唯一文件，避免共享内存库互相污染。
func setupExpireSweepDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "order_expire_sweep.db") +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&orderdomain.Order{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func createExpireSweepOrder(t *testing.T, db *gorm.DB, order *orderdomain.Order) {
	t.Helper()
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order %s failed: %v", order.OrderNo, err)
	}
}

func assertExpireSweepOrderIDs(t *testing.T, got, want []uint) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("order ids = %v (len %d), want %v (len %d)", got, len(got), want, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order ids = %v, want %v (mismatch at index %d: got %d want %d)",
				got, want, i, got[i], want[i])
		}
	}
}

// TestListExpiredPendingParentOrdersFiltersAndPaginates 验证游标查询的粗过滤条件、
// 游标翻页、limit 缺省钳制；SQL 不比较 expires_at 与当前时间，因此未来到期单也会被查出。
func TestListExpiredPendingParentOrdersFiltersAndPaginates(t *testing.T) {
	db := setupExpireSweepDB(t)
	now := time.Now()

	pastExpiry := now.Add(-time.Hour)
	futureExpiry := now.Add(time.Hour)

	// ID1：已过期的待支付父单。
	parentPast := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-PAST", 1001, nil, now)
	parentPast.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, parentPast)

	// ID2：未来到期的待支付父单；查询不做时间过滤，必须同样返回。
	parentFuture := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-FUTURE", 1002, nil, now)
	parentFuture.ExpiresAt = &futureExpiry
	createExpireSweepOrder(t, db, parentFuture)

	// ID3：已取消父单，状态不匹配。
	canceledParent := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-CANCELED", 1003, nil, now)
	canceledParent.Status = constants.OrderStatusCanceled
	canceledParent.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, canceledParent)

	// ID4：待支付子单，parent_id 非空。
	child := newPendingOrderForCancel("EXPIRE-SWEEP-CHILD-OF-1", 1004, &parentPast.ID, now)
	child.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, child)

	// ID5：gpt_recharge 充值专用父单，业务类型不匹配。
	gptRechargeParent := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-GPT", 1005, nil, now)
	gptRechargeParent.BizType = constants.FulfillmentTypeGPTRecharge
	gptRechargeParent.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, gptRechargeParent)

	// ID6：软删除的待支付父单。
	deletedParent := newPendingOrderForCancel("EXPIRE-SWEEP-PARENT-DELETED", 1006, nil, now)
	deletedParent.ExpiresAt = &pastExpiry
	createExpireSweepOrder(t, db, deletedParent)

	// Order.DeletedAt 是普通 *time.Time（非 gorm.DeletedAt），GORM 不会自动软删除，
	// db.Delete 会物理删除该行，导致 deleted_at IS NULL 断言失真；必须显式写删除时间。
	if err := db.Model(&orderdomain.Order{}).
		Where("id = ?", deletedParent.ID).
		Update("deleted_at", time.Now()).Error; err != nil {
		t.Fatalf("soft delete order %d failed: %v", deletedParent.ID, err)
	}

	store := ordergormstore.New(db, "test-expire-sweep-secret-with-32-bytes")

	// 第一页：limit=2，按 id ASC 只返回 ID1、ID2（含未来到期单，证明无 SQL 时间过滤）。
	gotFirstPage, err := store.ListExpiredPendingParentOrders(0, 2)
	if err != nil {
		t.Fatalf("first page query failed: %v", err)
	}
	assertExpireSweepOrderIDs(t, gotFirstPage, []uint{parentPast.ID, parentFuture.ID})

	// 第二页：游标推进到 ID2 后没有更多匹配行，返回空切片且不报错。
	gotSecondPage, err := store.ListExpiredPendingParentOrders(parentFuture.ID, 2)
	if err != nil {
		t.Fatalf("second page query failed: %v", err)
	}
	if len(gotSecondPage) != 0 {
		t.Fatalf("second page ids = %v, want empty", gotSecondPage)
	}

	// limit=0 必须在应用层钳制为默认值 100；GORM 直接 Limit(0) 会生成 LIMIT 0。
	gotDefaultLimit, err := store.ListExpiredPendingParentOrders(0, 0)
	if err != nil {
		t.Fatalf("default limit query failed: %v", err)
	}
	assertExpireSweepOrderIDs(t, gotDefaultLimit, []uint{parentPast.ID, parentFuture.ID})
}

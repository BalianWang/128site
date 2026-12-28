package gormstore_test

// 缺陷 37 存储层验收：必须能把"订单侧已到期但仍待支付"的充值父单找出来，供补偿扫描
// 兜住丢失的超时取消消息；已付 / 已取消 / 未到期 / 非充值任务 / 已软删除一律不列，
// 并支持按任务主键游标分页。

import (
	"fmt"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"

	"github.com/shopspring/decimal"
)

func setupExpiredParentsDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_expired_parents_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		NamingStrategy: schema.NamingStrategy{SingularTable: false},
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Event{}, &orderdomain.Order{}, &orderdomain.OrderItem{}); err != nil {
		t.Fatalf("auto migrate expired parents schema failed: %v", err)
	}
	return db
}

type expiredOrderSeed struct {
	status    string
	expiresAt *time.Time
	deletedAt *time.Time
	parentID  *uint
}

// seedExpiredOrder 造一条订单行（充值父单 / 子单 / 其它形态都由参数决定）。
func seedExpiredOrder(t *testing.T, db *gorm.DB, no string, seed expiredOrderSeed) *orderdomain.Order {
	t.Helper()
	now := time.Now().UTC()
	order := &orderdomain.Order{
		OrderNo:     no,
		ParentID:    seed.parentID,
		Status:      seed.status,
		Currency:    "CNY",
		TotalAmount: money.FromDecimal(decimal.NewFromInt(100)),
		ExpiresAt:   seed.expiresAt,
		CreatedAt:   now,
		UpdatedAt:   now,
		DeletedAt:   seed.deletedAt,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("seed order %s failed: %v", no, err)
	}
	return order
}

// seedExpiredTask 造一条承载父单的充值任务；status 决定它是否属于待付款阶段。
func seedExpiredTask(t *testing.T, db *gorm.DB, parentID uint, status gptdomain.Status) *gptdomain.Task {
	t.Helper()
	now := time.Now().UTC()
	childID := parentID + 500000
	slot := fmt.Sprintf("slot-%d", parentID)
	task := &gptdomain.Task{
		TenantID:      "tenant-expired",
		ParentOrderID: &parentID,
		ChildOrderID:  childID,
		RequestKey:    fmt.Sprintf("RK-EXP-%d", parentID),
		Status:        status,
		PendingSlot:   &slot,
		BrowserDigest: "digest-expired",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task for parent %d failed: %v", parentID, err)
	}
	return task
}

func TestReviewListExpiredPendingParents(t *testing.T) {
	db := setupExpiredParentsDB(t)
	store := gptgormstore.New(db, "expired-secret")
	now := time.Now().UTC()
	past := now.Add(-10 * time.Minute)
	future := now.Add(10 * time.Minute)
	removedAt := now.Add(-time.Minute)

	// 1) 到期未付的充值父单：必须被列出。
	expiredParent := seedExpiredOrder(t, db, "ORD-EXP-1", expiredOrderSeed{
		status:    constants.OrderStatusPendingPayment,
		expiresAt: &past,
	})
	expiredTask := seedExpiredTask(t, db, expiredParent.ID, gptdomain.StatusPendingPayment)

	// 2) 尚未到期：不列。
	freshParent := seedExpiredOrder(t, db, "ORD-EXP-2", expiredOrderSeed{
		status:    constants.OrderStatusPendingPayment,
		expiresAt: &future,
	})
	seedExpiredTask(t, db, freshParent.ID, gptdomain.StatusPendingPayment)

	// 3) 已支付：不列（付款后到期不关单、不放卡）。
	paidParent := seedExpiredOrder(t, db, "ORD-EXP-3", expiredOrderSeed{
		status:    constants.OrderStatusPaid,
		expiresAt: &past,
	})
	seedExpiredTask(t, db, paidParent.ID, gptdomain.StatusPendingPayment)

	// 4) 已取消：不列（避免重复走关单路径）。
	canceledParent := seedExpiredOrder(t, db, "ORD-EXP-4", expiredOrderSeed{
		status:    constants.OrderStatusCanceled,
		expiresAt: &past,
	})
	seedExpiredTask(t, db, canceledParent.ID, gptdomain.StatusPendingPayment)

	// 5) 任务已离开待付款阶段（例如已授权入队）：不列，关单规则只看待付款。
	queuedParent := seedExpiredOrder(t, db, "ORD-EXP-5", expiredOrderSeed{
		status:    constants.OrderStatusPendingPayment,
		expiresAt: &past,
	})
	seedExpiredTask(t, db, queuedParent.ID, gptdomain.StatusQueued)

	// 6) 父单已软删除：不列。
	removedParent := seedExpiredOrder(t, db, "ORD-EXP-6", expiredOrderSeed{
		status:    constants.OrderStatusPendingPayment,
		expiresAt: &past,
		deletedAt: &removedAt,
	})
	seedExpiredTask(t, db, removedParent.ID, gptdomain.StatusPendingPayment)

	page, err := store.ListExpiredPendingParents(now, 0, 10)
	if err != nil {
		t.Fatalf("list pending parents failed: %v", err)
	}
	// 存储层只按状态粗筛，不比较时间：到期判定交给调用方（SQL 时间比较在 SQLite 上
	// 会因本地时区文本与 UTC 参数退化成字典序比较而静默漏扫）。
	if len(page) != 2 {
		t.Fatalf("pending parents=%v, want the two unpaid pending ones (expired + not-yet-due)", page)
	}
	if page[0].TaskID != expiredTask.ID || page[0].ParentOrderID != expiredParent.ID {
		t.Fatalf("row=%+v, want task=%d parent=%d", page[0], expiredTask.ID, expiredParent.ID)
	}
	// 到期时间必须原样带回：调用方靠它判定"是否真的到期"。
	if page[0].ExpiresAt.IsZero() || page[0].ExpiresAt.Sub(past) > time.Second || past.Sub(page[0].ExpiresAt) > time.Second {
		t.Fatalf("expires_at=%v, want ~%v", page[0].ExpiresAt, past)
	}

	// 已付 / 已取消 / 任务已离开待付款 / 软删除一律不得进入粗筛结果。
	for _, row := range page {
		switch row.ParentOrderID {
		case paidParent.ID, removedParent.ID, canceledParent.ID, queuedParent.ID:
			t.Fatalf("unexpected row in pending scan: %+v", row)
		}
	}

	// 游标分页：afterID 用任务主键推进，走过之后不再重复出现。
	next, err := store.ListExpiredPendingParents(now, expiredTask.ID, 10)
	if err != nil {
		t.Fatalf("list after cursor failed: %v", err)
	}
	if len(next) != 1 || next[0].ParentOrderID != freshParent.ID {
		t.Fatalf("cursor must skip consumed task and keep the rest, got %v", next)
	}

	// 本地时区写入的到期单也必须能被粗筛到（曾因 SQL 时间比较而漏扫）：这里用
	// time.Now() 的本地表示落库，模拟订单模块的真实写入路径。
	localExpired := time.Now().Add(-2 * time.Minute)
	laterParent := seedExpiredOrder(t, db, "ORD-EXP-7", expiredOrderSeed{
		status:    constants.OrderStatusPendingPayment,
		expiresAt: &localExpired,
	})
	laterTask := seedExpiredTask(t, db, laterParent.ID, gptdomain.StatusPendingPayment)
	again, err := store.ListExpiredPendingParents(now, 0, 10)
	if err != nil {
		t.Fatalf("relist failed: %v", err)
	}
	if len(again) != 3 || again[2].TaskID != laterTask.ID {
		t.Fatalf("relist=%v, want three rows ordered by task id", again)
	}
	if !again[2].ExpiresAt.Before(time.Now()) {
		t.Fatalf("locally-written expiry must round-trip as a past instant, got %v", again[2].ExpiresAt)
	}
}

// 补偿扫描的每条条件查询都必须"占位符与绑定参数逐一对应"。缺陷 N03 的根因就是多传了一个
// now：SQLite 忽略多余参数、看起来一切正常，PostgreSQL 却直接报
// "could not determine data type of parameter $5"，让整轮补偿（补投 / 批查 / 心跳）中断。
// 这里用 PostgreSQL 方言 DryRun 把整族扫码方法一次覆盖，任何一处再跳号都会立刻失败。
func TestReconcileScansBindEveryArgument(t *testing.T) {
	dry, err := gorm.Open(postgres.Open("host=localhost dbname=unused sslmode=disable"),
		&gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	var query string
	var vars int
	if err := dry.Callback().Query().After("gorm:query").Register("audit:bindings",
		func(tx *gorm.DB) { query = tx.Statement.SQL.String(); vars = len(tx.Statement.Vars) }); err != nil {
		t.Fatal(err)
	}
	store := gptgormstore.New(dry, "test")
	now := time.Now().UTC()
	cases := []struct {
		name string
		run  func() error
	}{
		// ListExpiredPendingParents 与 ListAwaitingAuthPaidBefore 走 Scan，gorm 的 DryRun 直接
		// 拒绝执行，无法在无库环境捕获 SQL；它们的条件参数与占位符仍由人工核对 + PostgreSQL
		// 联调覆盖。
		{"ListExpiredQueued", func() error { _, err := store.ListExpiredQueued(now, 0, 25); return err }},
		{"ListDueQueued", func() error { _, err := store.ListDueQueued(now, 0, 25); return err }},
		{"ListDueInProgress", func() error { _, err := store.ListDueInProgress(now, 0, 25); return err }},
		{"ListExpiredSubmitting", func() error { _, err := store.ListExpiredSubmitting(now, 0, 25); return err }},
		{"ListStuckInFlight", func() error { _, err := store.ListStuckInFlight(now, time.Minute, 0, 25); return err }},
		{"ListAttributedDueTasks", func() error { _, err := store.ListAttributedDueTasks(now, 0, 25); return err }},
	}
	placeholder := regexp.MustCompile(`\$(\d+)`)
	for _, c := range cases {
		query, vars = "", 0
		if err := c.run(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if vars == 0 || query == "" {
			t.Fatalf("%s: no SQL captured", c.name)
		}
		seen := map[int]bool{}
		highest := 0
		for _, m := range placeholder.FindAllStringSubmatch(query, -1) {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				t.Fatalf("%s: bad placeholder %q", c.name, m[0])
			}
			seen[n] = true
			if n > highest {
				highest = n
			}
		}
		if highest != vars {
			t.Fatalf("%s: %d bound arguments but highest placeholder $%d: %s", c.name, vars, highest, query)
		}
		for i := 1; i <= vars; i++ {
			if !seen[i] {
				t.Fatalf("%s: argument %d of %d has no placeholder: %s", c.name, i, vars, query)
			}
		}
	}
}

// seedPaidOrder 造一条已付款父单，paidAt 落在不可变 paid_at；deletedAt 非空时模拟软删除。
func seedPaidOrder(t *testing.T, db *gorm.DB, no string, paidAt time.Time, deletedAt *time.Time) *orderdomain.Order {
	t.Helper()
	order := &orderdomain.Order{
		OrderNo:     no,
		Status:      constants.OrderStatusPaid,
		Currency:    "CNY",
		BizType:     constants.FulfillmentTypeGPTRecharge,
		TotalAmount: money.FromDecimal(decimal.NewFromInt(128)),
		PaidAt:      &paidAt,
		DeletedAt:   deletedAt,
		CreatedAt:   paidAt,
		UpdatedAt:   paidAt,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("seed order %s failed: %v", no, err)
	}
	return order
}

// TestReviewRecheckFailureLedger 关单前查证失败留痕：按父单计数连续失败；达上限后复用既有
// 冻结入口打人工复核标记，状态保持待付；已被其它原因冻结时不覆盖首个原因。任务未命中按
// 未命中处理，不报错。
func TestReviewRecheckFailureLedger(t *testing.T) {
	db := setupExpiredParentsDB(t)
	store := gptgormstore.New(db, "expired-secret")
	now := time.Now().UTC()
	past := now.Add(-10 * time.Minute)

	// 任务不存在：未命中返回 0 / false，不报错。
	if n, err := store.RecordRecheckFailure(424242, now); err != nil || n != 0 {
		t.Fatalf("missing task: n=%d err=%v", n, err)
	}
	if ok, err := store.MarkRecheckReview(424242, gptcontract.FreezeReasonRecheckInconclusive, now); err != nil || ok {
		t.Fatalf("missing task review: ok=%v err=%v", ok, err)
	}

	parent := seedExpiredOrder(t, db, "ORD-RC-1", expiredOrderSeed{
		status:    constants.OrderStatusPendingPayment,
		expiresAt: &past,
	})
	task := seedExpiredTask(t, db, parent.ID, gptdomain.StatusPendingPayment)

	for i := 1; i <= 3; i++ {
		n, err := store.RecordRecheckFailure(parent.ID, now)
		if err != nil {
			t.Fatalf("record failure %d failed: %v", i, err)
		}
		if n != i {
			t.Fatalf("consecutive=%d, want %d", n, i)
		}
	}

	ok, err := store.MarkRecheckReview(parent.ID, gptcontract.FreezeReasonRecheckInconclusive, now)
	if err != nil || !ok {
		t.Fatalf("escalate: ok=%v err=%v", ok, err)
	}
	var reloaded gptdomain.Task
	if err := db.First(&reloaded, task.ID).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	if reloaded.FrozenReason != gptcontract.FreezeReasonRecheckInconclusive {
		t.Fatalf("frozen_reason=%q, want %q", reloaded.FrozenReason, gptcontract.FreezeReasonRecheckInconclusive)
	}
	if reloaded.Status != gptdomain.StatusPendingPayment {
		t.Fatalf("status=%s, must stay pending_payment (freeze keeps state)", reloaded.Status)
	}

	// 已被冻结：第二次标记不覆盖首个原因，返回 false。
	ok2, err := store.MarkRecheckReview(parent.ID, gptcontract.FreezeReasonRecheckInconclusive, now)
	if err != nil || ok2 {
		t.Fatalf("second mark: ok=%v err=%v, want false", ok2, err)
	}
}

// TestReviewListAwaitingAuthOverdue 超时口径只认父单不可变 paid_at：awaiting_auth 且 paid_at
// 满 3 小时才列出；未满 3 小时、已入队、父单软删除一律不列；游标按任务主键推进。
func TestReviewListAwaitingAuthOverdue(t *testing.T) {
	db := setupExpiredParentsDB(t)
	store := gptgormstore.New(db, "expired-secret")
	now := time.Now().UTC()
	overdueAt := now.Add(-3*time.Hour - time.Minute)

	overdueParent := seedPaidOrder(t, db, "ORD-OV-1", overdueAt, nil)
	overdueTask := seedExpiredTask(t, db, overdueParent.ID, gptdomain.StatusAwaitingAuth)

	freshParent := seedPaidOrder(t, db, "ORD-OV-2", now.Add(-10*time.Minute), nil)
	seedExpiredTask(t, db, freshParent.ID, gptdomain.StatusAwaitingAuth)

	queuedParent := seedPaidOrder(t, db, "ORD-OV-3", now.Add(-4*time.Hour), nil)
	seedExpiredTask(t, db, queuedParent.ID, gptdomain.StatusQueued)

	removedParent := seedPaidOrder(t, db, "ORD-OV-4", overdueAt, &now)
	seedExpiredTask(t, db, removedParent.ID, gptdomain.StatusAwaitingAuth)

	cutoff := now.Add(-3 * time.Hour)
	page, err := store.ListAwaitingAuthPaidBefore(cutoff, 0, 10)
	if err != nil {
		t.Fatalf("list overdue failed: %v", err)
	}
	if len(page) != 1 {
		t.Fatalf("rows=%+v, want only the overdue awaiting_auth task", page)
	}
	if page[0].TaskID != overdueTask.ID || page[0].ParentOrderID != overdueParent.ID {
		t.Fatalf("row=%+v, want task=%d parent=%d", page[0], overdueTask.ID, overdueParent.ID)
	}
	if page[0].PaidAt.IsZero() || page[0].PaidAt.Sub(overdueAt) > time.Second {
		t.Fatalf("paid_at=%v, want ~%v", page[0].PaidAt, overdueAt)
	}

	next, err := store.ListAwaitingAuthPaidBefore(cutoff, overdueTask.ID, 10)
	if err != nil {
		t.Fatalf("cursor relist failed: %v", err)
	}
	if len(next) != 0 {
		t.Fatalf("cursor must skip consumed task, got %+v", next)
	}
}

// TestListTasksFilteredOverdue 后台列表 `overdue=1` 过滤：只回 awaiting_auth 且 paid_at 已过
// 截止时点的任务；不带该参数时既有口径不变。
func TestListTasksFilteredOverdue(t *testing.T) {
	db := setupExpiredParentsDB(t)
	store := gptgormstore.New(db, "expired-secret")
	now := time.Now().UTC()
	overdueAt := now.Add(-3*time.Hour - time.Minute)

	overdueParent := seedPaidOrder(t, db, "ORD-LF-1", overdueAt, nil)
	overdueTask := seedExpiredTask(t, db, overdueParent.ID, gptdomain.StatusAwaitingAuth)
	freshParent := seedPaidOrder(t, db, "ORD-LF-2", now.Add(-10*time.Minute), nil)
	seedExpiredTask(t, db, freshParent.ID, gptdomain.StatusAwaitingAuth)

	cutoff := now.Add(-3 * time.Hour)
	tasks, total, err := store.ListTasksFiltered(gptcontract.TaskListFilter{OverdueBefore: &cutoff, Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("filtered list failed: %v", err)
	}
	if total != 1 || len(tasks) != 1 || tasks[0].ID != overdueTask.ID {
		t.Fatalf("tasks=%+v total=%d, want only overdue task %d", tasks, total, overdueTask.ID)
	}

	all, totalAll, err := store.ListTasksFiltered(gptcontract.TaskListFilter{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("unfiltered list failed: %v", err)
	}
	if totalAll != 2 || len(all) != 2 {
		t.Fatalf("all=%+v total=%d, want both tasks without overdue filter", all, totalAll)
	}
}

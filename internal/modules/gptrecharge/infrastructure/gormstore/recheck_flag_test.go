package gormstore_test

import (
	"fmt"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupRecheckDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_recheck_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Event{}, &orderdomain.Order{}); err != nil {
		t.Fatalf("auto migrate recheck schema failed: %v", err)
	}
	return db
}

func seedRecheckTask(t *testing.T, db *gorm.DB, orderNo string, frozenReason string) *gptdomain.Task {
	t.Helper()
	now := time.Now().UTC()
	parent := orderdomain.Order{
		OrderNo:   orderNo,
		UserID:    1,
		Status:    "pending_payment",
		Currency:  "CNY",
		BizType:   "gpt_recharge",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(&parent).Error; err != nil {
		t.Fatalf("seed parent order failed: %v", err)
	}
	parentID := parent.ID
	task := &gptdomain.Task{
		TenantID:      "test",
		RequestKey:    "RK-" + orderNo,
		ChildOrderID:  parent.ID + 1000,
		ParentOrderID: &parentID,
		Status:        gptdomain.StatusPendingPayment,
		FrozenReason:  frozenReason,
		Reason:        frozenReason,
		BrowserDigest: "digest-" + orderNo,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	return task
}

// TestClaimClearsTransientRecheckFlag 锁定：查证结论不明打的临时复核标记只是止损信号，
// 权威实收到达后认领进履约必须在同一 CAS 内清掉，否则钱已收的单会被残留标记挡死所有出口（永久占卡）。
func TestClaimClearsTransientRecheckFlag(t *testing.T) {
	db := setupRecheckDB(t)
	store := gptgormstore.New(db, "aes-secret", "index-secret")
	now := time.Now().UTC()
	task := seedRecheckTask(t, db, "P-RECHECK-1", gptcontract.FreezeReasonRecheckInconclusive)

	claimed, err := store.Claim(task.ID, task.Version, gptdomain.StatusPendingPayment, gptdomain.StatusQueued, now)
	if err != nil {
		t.Fatalf("claim failed: %v", err)
	}
	if !claimed {
		t.Fatal("claim must succeed for pending_payment -> queued")
	}

	var after gptdomain.Task
	if err := db.First(&after, task.ID).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	if after.Status != gptdomain.StatusQueued {
		t.Fatalf("status=%s, want queued", after.Status)
	}
	if after.FrozenReason != "" {
		t.Fatalf("transient flag must be cleared on claim, got %q", after.FrozenReason)
	}
}

// TestClaimKeepsBusinessFreezeReason 锁定：真实业务冻结（结果冲突等）不因认领被清掉，
// 只有关单查证这一条临时标记例外。
func TestClaimKeepsBusinessFreezeReason(t *testing.T) {
	db := setupRecheckDB(t)
	store := gptgormstore.New(db, "aes-secret", "index-secret")
	now := time.Now().UTC()
	task := seedRecheckTask(t, db, "P-RECHECK-2", "result_conflict")

	claimed, err := store.Claim(task.ID, task.Version, gptdomain.StatusPendingPayment, gptdomain.StatusQueued, now)
	if err != nil {
		t.Fatalf("claim failed: %v", err)
	}
	if !claimed {
		t.Fatal("claim must succeed for pending_payment -> queued")
	}

	var after gptdomain.Task
	if err := db.First(&after, task.ID).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	if after.FrozenReason != "result_conflict" {
		t.Fatalf("business freeze must survive claim, got %q", after.FrozenReason)
	}
}

// TestRecordRecheckFailureCountsConsecutiveOnly 锁定：失败计数按「连续」而非累计——
// 中间只要出现过一次结论明确的事件（关单、履约推进等），计数必须从零重来，否则反复出现的
// 零星不明会被凑成一轮误触发人工复核标记。
func TestRecordRecheckFailureCountsConsecutiveOnly(t *testing.T) {
	db := setupRecheckDB(t)
	store := gptgormstore.New(db, "aes-secret", "index-secret")
	now := time.Now().UTC()
	task := seedRecheckTask(t, db, "P-RECHECK-3", "")

	for i := 0; i < 3; i++ {
		if _, err := store.RecordRecheckFailure(*task.ParentOrderID, now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("record failure %d failed: %v", i, err)
		}
	}
	// 一次结论明确的事件（例如买家已付、任务被推进）打断「连续」语义。
	if err := db.Create(&gptdomain.Event{
		TaskID: task.ID, AttemptNo: task.AttemptNo,
		Event: string(gptdomain.StatusQueued), Operator: "system", At: now.Add(5 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed conclusive event failed: %v", err)
	}

	count, err := store.RecordRecheckFailure(*task.ParentOrderID, now.Add(6*time.Minute))
	if err != nil {
		t.Fatalf("record failure after conclusive event failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("consecutive count must restart after conclusive event, got %d want 1", count)
	}

	count, err = store.RecordRecheckFailure(*task.ParentOrderID, now.Add(7*time.Minute))
	if err != nil {
		t.Fatalf("record second failure failed: %v", err)
	}
	if count != 2 {
		t.Fatalf("consecutive count must increment, got %d want 2", count)
	}
}

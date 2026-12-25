package gormstore_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var refundFreezeDBSeq atomic.Uint64

func setupRefundFreezeDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_refund_freeze_%d?mode=memory&cache=shared", refundFreezeDBSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Event{}))
	return db
}

// TestFreezeReversalPreservesExistingFreezeReason 渠道冲正只能冻结、不得改写已有冻结原因：
// 人工复核或其他渠道事实先落库时，首个原因是不可覆盖的审计事实。
func TestFreezeReversalPreservesExistingFreezeReason(t *testing.T) {
	db := setupRefundFreezeDB(t)
	store := gptgormstore.New(db, "")
	now := time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC)

	// 每个用例用不同子单号：child_order_id 全局唯一，任务行不可复用。
	newTask := func(childID uint, status gptdomain.Status, frozenReason, reason string) *gptdomain.Task {
		task := &gptdomain.Task{
			TenantID:     "t1",
			ChildOrderID: childID,
			RequestKey:   fmt.Sprintf("req-%s-%s", status, frozenReason),
			Status:       status,
			FrozenReason: frozenReason,
			Reason:       reason,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		require.NoError(t, store.CreateTask(task))
		return task
	}

	t.Run("manual_review_reason_kept", func(t *testing.T) {
		task := newTask(9001, gptdomain.StatusManualReview, "cdn_hint_manual", "人工复核：上游回包可疑")
		frozen, err := store.FreezeReversal(task, "channel_reversal", "对账差异证据", now)
		require.NoError(t, err)
		require.True(t, frozen, "冲正仍应生效（保留已冻结状态并落事件）")

		var reloaded gptdomain.Task
		require.NoError(t, db.First(&reloaded, task.ID).Error)
		require.Equal(t, "cdn_hint_manual", reloaded.FrozenReason, "已有冻结原因不得被冲正覆盖")
		require.Equal(t, "人工复核：上游回包可疑", reloaded.Reason, "已有说明不得被冲正覆盖")
		require.Equal(t, gptdomain.StatusManualReview, reloaded.Status)
	})

	t.Run("fresh_task_gets_reversal_reason", func(t *testing.T) {
		task := newTask(9002, gptdomain.StatusProcessing, "", "")
		frozen, err := store.FreezeReversal(task, "channel_reversal", "对账差异证据", now)
		require.NoError(t, err)
		require.True(t, frozen)

		var reloaded gptdomain.Task
		require.NoError(t, db.First(&reloaded, task.ID).Error)
		require.Equal(t, "channel_reversal", reloaded.FrozenReason)
		require.Equal(t, "channel_reversal", reloaded.Reason)
		require.Equal(t, gptdomain.StatusManualReview, reloaded.Status, "可迁移状态应推进到 manual_review")
	})
}

// TestListTasksFilteredTenantIsolation 后台任务列表必须按站点租户隔离：空租户条件视为
// 调用方未限定（保持既有单站点行为），非空时只返回该租户任务。
func TestListTasksFilteredTenantIsolation(t *testing.T) {
	db := setupListDB(t)
	store := newListStore(t, db)
	base := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)

	seed := func(tenant string, child uint) {
		task := &gptdomain.Task{
			TenantID:     tenant,
			ChildOrderID: child,
			RequestKey:   fmt.Sprintf("req-tenant-%d", child),
			Status:       gptdomain.StatusAwaitingAuth,
			Contact:      "carol@example.com",
			CreatedAt:    base,
			UpdatedAt:    base,
		}
		require.NoError(t, store.CreateTask(task))
	}
	seed("site-a", 8001)
	seed("site-a", 8002)
	seed("site-b", 8003)

	tasks, total, err := store.ListTasksFiltered(gptcontract.TaskListFilter{TenantID: "site-a", Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, tasks, 2)
	for _, task := range tasks {
		require.Equal(t, "site-a", task.TenantID, "跨站点任务不得返回")
	}

	tasks, total, err = store.ListTasksFiltered(gptcontract.TaskListFilter{TenantID: "site-b", Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, uint(8003), tasks[0].ChildOrderID)

	_, total, err = store.ListTasksFiltered(gptcontract.TaskListFilter{Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.EqualValues(t, 3, total, "未限定租户时保持既有行为（不额外收窄）")
}

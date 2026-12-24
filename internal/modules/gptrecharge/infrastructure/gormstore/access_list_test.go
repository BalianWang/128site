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

const listTestSecret = "test-list-secret-with-32-bytes-0123456789ab"

// listDBSeq 给每个夹具分配独立内存库名：原子序号避免同纳秒取到同名库串数据。
var listDBSeq atomic.Uint64

func setupListDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_list_%d?mode=memory&cache=shared", listDBSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&gptdomain.Task{}))
	return db
}

func newListStore(t *testing.T, db *gorm.DB) *gptgormstore.Store {
	t.Helper()
	return gptgormstore.NewWithKeys(db, gptgormstore.Keys{
		AESSecret:   listTestSecret,
		IndexSecret: "list-index-key-with-32-bytes-0000000000",
	})
}

// seedListTask 走真实 CreateTask 落库，联系方式经加密与 HMAC 索引化（明文不落库）。
func seedListTask(t *testing.T, store *gptgormstore.Store, spec struct {
	tenant   string
	contact  string
	status   gptdomain.Status
	child    uint
	created  time.Time
	attempt  int
	orderRef uint
}) *gptdomain.Task {
	t.Helper()
	task := &gptdomain.Task{
		TenantID:      spec.tenant,
		ParentOrderID: ptr(spec.orderRef),
		ChildOrderID:  spec.child,
		RequestKey:    fmt.Sprintf("req-%d", spec.child),
		Status:        spec.status,
		AttemptNo:     spec.attempt,
		Contact:       spec.contact,
		CreatedAt:     spec.created,
		UpdatedAt:     spec.created,
	}
	require.NoError(t, store.CreateTask(task))
	return task
}

// TestListTasksFilteredSQL 锁定后台列表的 SQL 口径：联系方式走带密钥哈希索引（不比对明文列）、
// COUNT 与分页使用同一 WHERE、状态与时间区间闭区间过滤、按 id 倒序分页。
func TestListTasksFilteredSQL(t *testing.T) {
	db := setupListDB(t)
	store := newListStore(t, db)

	base := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	alice1 := seedListTask(t, store, struct {
		tenant   string
		contact  string
		status   gptdomain.Status
		child    uint
		created  time.Time
		attempt  int
		orderRef uint
	}{"main.example.test", "Alice@Example.com", gptdomain.StatusAwaitingAuth, 5001, base, 0, 9001})
	seedListTask(t, store, struct {
		tenant   string
		contact  string
		status   gptdomain.Status
		child    uint
		created  time.Time
		attempt  int
		orderRef uint
	}{"main.example.test", "bob@example.com", gptdomain.StatusProcessing, 5002, base.Add(time.Hour), 0, 9002})
	seedListTask(t, store, struct {
		tenant   string
		contact  string
		status   gptdomain.Status
		child    uint
		created  time.Time
		attempt  int
		orderRef uint
	}{"main.example.test", "alice@example.com", gptdomain.StatusAwaitingAuth, 5003, base.Add(2 * time.Hour), 0, 9003})

	t.Run("contact_filter_uses_hash_index_case_insensitive", func(t *testing.T) {
		// 写入时大小写不同（Alice@ vs alice@），索引口径统一小写 → 两条同联系人任务都命中。
		tasks, total, err := store.ListTasksFiltered(gptcontract.TaskListFilter{Contact: "alice@example.com", Page: 1, PageSize: 10})
		require.NoError(t, err)
		require.EqualValues(t, 2, total)
		require.Len(t, tasks, 2)
		// 倒序：最新一条在前。
		require.Equal(t, uint(5003), tasks[0].ChildOrderID)
		require.Equal(t, uint(5001), tasks[1].ChildOrderID)
		// 明文联系方式不得落库（只存密文与哈希索引）。
		require.Empty(t, tasks[0].Contact)
		require.NotEmpty(t, tasks[0].ContactCiphertext)
		require.NotEmpty(t, tasks[0].ContactIndex)
		require.NotContains(t, tasks[0].ContactIndex, "alice")
	})

	t.Run("contact_filter_miss_returns_zero", func(t *testing.T) {
		tasks, total, err := store.ListTasksFiltered(gptcontract.TaskListFilter{Contact: "nobody@example.com", Page: 1, PageSize: 10})
		require.NoError(t, err)
		require.Zero(t, total)
		require.Empty(t, tasks)
	})

	t.Run("status_filter", func(t *testing.T) {
		_, total, err := store.ListTasksFiltered(gptcontract.TaskListFilter{Status: string(gptdomain.StatusProcessing), Page: 1, PageSize: 10})
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
	})

	t.Run("time_range_is_inclusive_and_count_matches_filter", func(t *testing.T) {
		from, to := base, base.Add(2*time.Hour)
		tasks, total, err := store.ListTasksFiltered(gptcontract.TaskListFilter{CreatedFrom: &from, CreatedTo: &to, Page: 1, PageSize: 10})
		require.NoError(t, err)
		require.EqualValues(t, 3, total, "闭区间应包含两端")
		require.Len(t, tasks, 3)
	})

	t.Run("paging_total_is_whole_result_and_pages_do_not_overlap", func(t *testing.T) {
		first, total, err := store.ListTasksFiltered(gptcontract.TaskListFilter{Page: 1, PageSize: 2})
		require.NoError(t, err)
		require.EqualValues(t, 3, total, "total 必须是全量结果数，不是本页条数")
		require.Len(t, first, 2)
		second, total2, err := store.ListTasksFiltered(gptcontract.TaskListFilter{Page: 2, PageSize: 2})
		require.NoError(t, err)
		require.EqualValues(t, 3, total2)
		require.Len(t, second, 1)
		require.NotEqual(t, first[0].ID, second[0].ID)
		require.Equal(t, uint(5003), first[0].ChildOrderID)
		require.Equal(t, uint(5002), first[1].ChildOrderID)
		require.Equal(t, uint(5001), second[0].ChildOrderID)
	})

	t.Run("page_size_clamped_and_invalid_page_normalized", func(t *testing.T) {
		tasks, total, err := store.ListTasksFiltered(gptcontract.TaskListFilter{Page: 0, PageSize: -5})
		require.NoError(t, err)
		require.EqualValues(t, 3, total)
		require.Len(t, tasks, 3, "非法页大小收敛为默认值，仍返回数据")
	})

	t.Run("plaintext_contact_never_persisted_and_tenant_preserved", func(t *testing.T) {
		// ListTasksFiltered 是后台只读端口，租户由鉴权层限定；这里只锁定
		// CreateTask 的落库形态：明文清空、密文与哈希索引在、租户列不丢。
		var reloaded gptdomain.Task
		require.NoError(t, db.First(&reloaded, alice1.ID).Error)
		require.Equal(t, "main.example.test", reloaded.TenantID)
		require.Empty(t, reloaded.Contact, "明文联系方式不得落库")
		require.NotEmpty(t, reloaded.ContactCiphertext)
		require.NotEmpty(t, reloaded.ContactIndex)
	})
}

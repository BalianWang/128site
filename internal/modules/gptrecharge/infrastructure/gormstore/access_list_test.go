package gormstore_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/crypto"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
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

// TestListReceiptsFilteredSQL 锁定后台收款行列表的 SQL 口径：处置态与渠道交易号精确过滤、
// 时间区间闭区间、COUNT 与分页同一 WHERE、按 id 倒序分页、软删行不可见。
func TestListReceiptsFilteredSQL(t *testing.T) {
	db := setupListDB(t)
	require.NoError(t, db.AutoMigrate(&gptdomain.Receipt{}))
	store := newListStore(t, db)

	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	seed := func(tradeNo, disposition string, created time.Time) *gptdomain.Receipt {
		receipt := &gptdomain.Receipt{
			Provider:        constants.PaymentProviderEpay,
			MerchantAccount: "M1001",
			ChannelTradeNo:  tradeNo,
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			Disposition:     disposition,
			CreatedAt:       created,
			UpdatedAt:       created,
		}
		require.NoError(t, db.Create(receipt).Error)
		return receipt
	}
	seed("T-1", gptdomain.ReceiptDispositionAttributed, base)
	seed("T-2", gptdomain.ReceiptDispositionException, base.Add(time.Hour))
	seed("T-3", gptdomain.ReceiptDispositionAttributed, base.Add(2*time.Hour))
	deleted := seed("T-4", gptdomain.ReceiptDispositionAttributed, base.Add(3*time.Hour))
	require.NoError(t, db.Delete(&gptdomain.Receipt{}, deleted.ID).Error)

	t.Run("disposition_filter", func(t *testing.T) {
		receipts, total, err := store.ListReceiptsFiltered(gptcontract.ReceiptListFilter{
			Disposition: gptdomain.ReceiptDispositionAttributed, Page: 1, PageSize: 10,
		})
		require.NoError(t, err)
		require.EqualValues(t, 2, total, "软删行不得计入")
		require.Len(t, receipts, 2)
		for _, receipt := range receipts {
			require.Equal(t, gptdomain.ReceiptDispositionAttributed, receipt.Disposition)
		}
	})

	t.Run("trade_no_is_exact_match", func(t *testing.T) {
		receipts, total, err := store.ListReceiptsFiltered(gptcontract.ReceiptListFilter{TradeNo: "T-2", Page: 1, PageSize: 10})
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Len(t, receipts, 1)
		require.Equal(t, "T-2", receipts[0].ChannelTradeNo)

		_, prefixTotal, err := store.ListReceiptsFiltered(gptcontract.ReceiptListFilter{TradeNo: "T-", Page: 1, PageSize: 10})
		require.NoError(t, err)
		require.Zero(t, prefixTotal, "渠道交易号必须精确匹配，不能前缀命中")
	})

	t.Run("time_range_inclusive", func(t *testing.T) {
		from, to := base, base.Add(2*time.Hour)
		_, total, err := store.ListReceiptsFiltered(gptcontract.ReceiptListFilter{CreatedFrom: &from, CreatedTo: &to, Page: 1, PageSize: 10})
		require.NoError(t, err)
		require.EqualValues(t, 3, total, "闭区间包含两端且排除软删行")
	})

	t.Run("paging_total_is_whole_result_and_pages_do_not_overlap", func(t *testing.T) {
		first, total, err := store.ListReceiptsFiltered(gptcontract.ReceiptListFilter{Page: 1, PageSize: 2})
		require.NoError(t, err)
		require.EqualValues(t, 3, total)
		require.Len(t, first, 2)
		second, total2, err := store.ListReceiptsFiltered(gptcontract.ReceiptListFilter{Page: 2, PageSize: 2})
		require.NoError(t, err)
		require.EqualValues(t, 3, total2)
		require.Len(t, second, 1)
		require.Equal(t, "T-3", first[0].ChannelTradeNo)
		require.Equal(t, "T-2", first[1].ChannelTradeNo)
		require.Equal(t, "T-1", second[0].ChannelTradeNo)
	})

	t.Run("empty_filter_lists_all_visible", func(t *testing.T) {
		_, total, err := store.ListReceiptsFiltered(gptcontract.ReceiptListFilter{})
		require.NoError(t, err)
		require.EqualValues(t, 3, total)
	})
}

// TestIssueRecoveryDigestStatusGate 锁定签发找回码的状态闸门：待付款单也能签发（付款前先
// 保存码），关单与履约终态一律拒绝；换绑浏览器仍由 TransferOnRecovery 单独把关（缺陷 24）。
func TestIssueRecoveryDigestStatusGate(t *testing.T) {
	db := setupListDB(t)
	store := newListStore(t, db)
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

	for i, status := range []gptdomain.Status{gptdomain.StatusPendingPayment, gptdomain.StatusClosed, gptdomain.StatusSucceeded} {
		task := seedListTask(t, store, struct {
			tenant   string
			contact  string
			status   gptdomain.Status
			child    uint
			created  time.Time
			attempt  int
			orderRef uint
		}{
			tenant: "main", contact: "buyer@example.com", status: status,
			child: uint(9100 + i), created: now, orderRef: uint(8100 + i),
		})
		err := store.IssueRecoveryDigest(task.ID, task.AccessVersion, "digest-"+string(status), now.Add(time.Hour), now)
		if status == gptdomain.StatusPendingPayment {
			require.NoError(t, err, "unpaid order must be able to save a recovery code")
			var after gptdomain.Task
			require.NoError(t, db.First(&after, task.ID).Error)
			require.NotNil(t, after.RecoveryDigest)
			require.Equal(t, "digest-"+string(status), *after.RecoveryDigest)
			continue
		}
		require.Error(t, err, "status %s must reject recovery code issue", status)
	}
}

// TestTransferOnRecoveryStatusGate 直测存储层换绑闸门的状态矩阵（纵深防御）：
// 只有"尚未外发"的 queued / awaiting_auth 允许换绑浏览器，待付款单即便已签发找回码
// 也必须拒绝（付款前可保存码、付款后方可转移，缺陷 24 N2）。
func TestTransferOnRecoveryStatusGate(t *testing.T) {
	db := setupListDB(t)
	require.NoError(t, db.AutoMigrate(&gptdomain.Event{}))
	store := newListStore(t, db)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	statuses := []gptdomain.Status{
		gptdomain.StatusPendingPayment,
		gptdomain.StatusAwaitingAuth,
		gptdomain.StatusQueued,
		gptdomain.StatusSubmitting,
		gptdomain.StatusProcessing,
		gptdomain.StatusVerification,
		gptdomain.StatusManualReview,
		gptdomain.StatusRefundPending,
		gptdomain.StatusSucceeded,
		gptdomain.StatusClosed,
	}
	wantTransfer := map[gptdomain.Status]bool{
		gptdomain.StatusAwaitingAuth: true,
		gptdomain.StatusQueued:       true,
	}

	for i, status := range statuses {
		task := seedListTask(t, store, struct {
			tenant   string
			contact  string
			status   gptdomain.Status
			child    uint
			created  time.Time
			attempt  int
			orderRef uint
		}{
			tenant: "main", contact: "buyer@example.com", status: status,
			child: uint(9200 + i), created: now, orderRef: uint(8200 + i),
		})
		require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("recovery_digest", "code-digest").Error)

		moved, err := store.TransferOnRecovery(task.ID, task.AccessVersion, "code-digest", "new-browser", now)
		require.NoError(t, err)
		require.Equal(t, wantTransfer[status], moved, "status %s transfer decision", status)
	}
}

// --- Task 3: 会话持久化（密文 + 带密钥摘要 + 1:1 绑定 + 擦除） ---

func setupSessionDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_session_%d?mode=memory&cache=shared", listDBSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&gptdomain.Session{}))
	return db
}

func newSessionStore(t *testing.T, db *gorm.DB) *gptgormstore.Store {
	t.Helper()
	return gptgormstore.NewWithKeys(db, gptgormstore.Keys{AESSecret: "a", IndexSecret: "i"})
}

func seedSession(t *testing.T, store *gptgormstore.Store, spec struct {
	tenant        string
	refDigest     string
	browserDigest string
	emailIndex    string
	state         gptdomain.SessionState
	expiresAt     time.Time
	orderID       *uint
}) *gptdomain.Session {
	t.Helper()
	plain := `{"email":"buyer@example.com","account_id":"acct-9","access_token":"tok-secret","session_token":"sess-secret"}`
	ciphertext, err := crypto.Encrypt(crypto.DeriveKey("a"), plain)
	require.NoError(t, err)
	session := &gptdomain.Session{
		TenantID:          spec.tenant,
		RefDigest:         spec.refDigest,
		BrowserDigest:     spec.browserDigest,
		PayloadCiphertext: ciphertext,
		EmailIndex:        spec.emailIndex,
		State:             spec.state,
		ExpiresAt:         spec.expiresAt,
		OrderID:           spec.orderID,
	}
	require.NoError(t, store.CreateSession(session))
	return session
}

// sessionRawCiphertext 绕过领域模型直读原始行，锁定落库形态：密文列不得残留会话明文。
func sessionRawCiphertexts(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var rows []string
	require.NoError(t, db.Raw("SELECT payload_ciphertext FROM gpt_recharge_sessions ORDER BY id ASC").Scan(&rows).Error)
	return rows
}

func TestSessionStoreRoundTripKeepsCiphertextOnly(t *testing.T) {
	db := setupSessionDB(t)
	store := newSessionStore(t, db)
	now := time.Now().UTC()

	refDigest, err := store.SessionRefDigest("  ref-9f3a  ")
	require.NoError(t, err)
	emailIndex, err := store.SessionEmailIndex("  Buyer@Example.COM  ")
	require.NoError(t, err)

	session := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", refDigest, "b1", emailIndex, gptdomain.SessionAttached, now.Add(gptdomain.SessionTTL), nil})

	require.NotEmpty(t, session.ID)
	require.NotEmpty(t, session.RefDigest)
	require.NotEmpty(t, session.EmailIndex)

	// 落库只能有密文列：原始行不得出现 accessToken / sessionToken 原文。
	rows := sessionRawCiphertexts(t, db)
	require.Len(t, rows, 1)
	require.NotContains(t, rows[0], "tok-secret")
	require.NotContains(t, rows[0], "sess-secret")

	// 摘要与明文 ref 不进入同一列：ref 与 email 两个域派生分离，同一输入摘要互不可比。
	require.NotEqual(t, refDigest, emailIndex)
	refSame, err := store.SessionRefDigest("alice@example.com")
	require.NoError(t, err)
	emailSame, err := store.SessionEmailIndex("alice@example.com")
	require.NoError(t, err)
	require.NotEqual(t, refSame, emailSame, "同一输入在 ref 与 email 域下不得得到同一摘要")
	// 邮箱索引按小写去空格归一化：大小写 / 首尾空格差异不产生第二个索引。
	emailMixed, err := store.SessionEmailIndex("  Alice@Example.COM  ")
	require.NoError(t, err)
	require.Equal(t, emailSame, emailMixed)

	byRef, err := store.GetSessionByRefDigest(refDigest)
	require.NoError(t, err)
	require.NotNil(t, byRef)
	require.Equal(t, session.ID, byRef.ID)

	byOrder, err := store.GetSessionByOrderID(1)
	require.NoError(t, err)
	require.Nil(t, byOrder)
}

func TestBindSessionToOrderIsExclusive(t *testing.T) {
	db := setupSessionDB(t)
	store := newSessionStore(t, db)
	now := time.Now().UTC()

	session := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-1", "b1", "ei-1", gptdomain.SessionAttached, now.Add(gptdomain.SessionTTL), nil})

	first, err := store.BindSessionToOrder(session.ID, 1001, now)
	require.NoError(t, err)
	require.True(t, first)

	var bound gptdomain.Session
	require.NoError(t, db.First(&bound, session.ID).Error)
	require.Equal(t, uint(1001), *bound.OrderID)

	// 第二方绑定必须被 CAS 拒绝：返回 false，且会话仍挂在第一单上、不产生第二行绑定。
	second, err := store.BindSessionToOrder(session.ID, 1002, now)
	require.ErrorIs(t, err, gptcontract.ErrSessionOrderConflict)
	require.False(t, second)

	var still gptdomain.Session
	require.NoError(t, db.First(&still, session.ID).Error)
	require.Equal(t, uint(1001), *still.OrderID)

	var count int64
	require.NoError(t, db.Model(&gptdomain.Session{}).Where("order_id = ?", 1002).Count(&count).Error)
	require.Zero(t, count)
}

func TestMarkSessionConsumedClearsCiphertext(t *testing.T) {
	db := setupSessionDB(t)
	store := newSessionStore(t, db)
	now := time.Now().UTC()

	session := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-1", "b1", "ei-1", gptdomain.SessionAttached, now.Add(gptdomain.SessionTTL), nil})

	consumed, err := store.MarkSessionConsumed(session.ID, now)
	require.NoError(t, err)
	require.True(t, consumed)

	var row gptdomain.Session
	require.NoError(t, db.First(&row, session.ID).Error)
	require.Equal(t, gptdomain.SessionConsumed, row.State)
	require.NotNil(t, row.ConsumedAt)
	require.WithinDuration(t, now, *row.ConsumedAt, time.Second)
	require.Equal(t, "", row.PayloadCiphertext, "密文必须清成空串，不得置 NULL 或残留")

	// 已消费的会话再次消费：CAS 不命中。
	again, err := store.MarkSessionConsumed(session.ID, now)
	require.ErrorIs(t, err, gptcontract.ErrSessionNotAttachable)
	require.False(t, again)
}

func TestEraseSessionClearsCiphertextAndRecordsReason(t *testing.T) {
	db := setupSessionDB(t)
	store := newSessionStore(t, db)
	now := time.Now().UTC()

	session := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-1", "b1", "ei-1", gptdomain.SessionAttached, now.Add(gptdomain.SessionTTL), ptr(uint(2001))})

	erased, err := store.EraseSession(session.ID, gptdomain.EraseReasonBuyerDestroyed, now)
	require.NoError(t, err)
	require.True(t, erased)

	var row gptdomain.Session
	require.NoError(t, db.First(&row, session.ID).Error)
	require.Equal(t, gptdomain.SessionErased, row.State)
	require.NotNil(t, row.ErasedAt)
	require.Equal(t, gptdomain.EraseReasonBuyerDestroyed, row.EraseReason)
	require.Equal(t, "", row.PayloadCiphertext, "擦除后密文必须清成空串")

	// 幂等：已擦除的行再次擦除不命中 CAS。
	again, err := store.EraseSession(session.ID, gptdomain.EraseReasonBuyerDestroyed, now)
	require.ErrorIs(t, err, gptcontract.ErrSessionNotAttachable)
	require.False(t, again)

	// 按订单 ID 反查擦除。
	other := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-2", "b1", "ei-2", gptdomain.SessionConsumed, now.Add(gptdomain.SessionTTL), ptr(uint(2002))})
	byOrder, err := store.GetSessionByOrderID(2002)
	require.NoError(t, err)
	require.NotNil(t, byOrder)
	require.Equal(t, other.ID, byOrder.ID)

	erasedByOrder, err := store.EraseSessionByOrderID(2002, gptdomain.EraseReasonOrderCancelled, now)
	require.NoError(t, err)
	require.True(t, erasedByOrder)
	var otherRow gptdomain.Session
	require.NoError(t, db.First(&otherRow, other.ID).Error)
	require.Equal(t, gptdomain.SessionErased, otherRow.State)
	require.Equal(t, gptdomain.EraseReasonOrderCancelled, otherRow.EraseReason)
	require.Equal(t, "", otherRow.PayloadCiphertext)

	// 二次按订单 ID 擦除：终态 miss 幂等 no-op，返回 (false, nil)，不报错、也不改写原擦除原因。
	againByOrder, err := store.EraseSessionByOrderID(2002, gptdomain.EraseReasonRefunded, now)
	require.NoError(t, err)
	require.False(t, againByOrder)
	var still gptdomain.Session
	require.NoError(t, db.First(&still, other.ID).Error)
	require.Equal(t, gptdomain.SessionErased, still.State)
	require.Equal(t, gptdomain.EraseReasonOrderCancelled, still.EraseReason, "二次 no-op 不得覆盖原擦除原因")
	require.Equal(t, "", still.PayloadCiphertext)

	// 未绑定订单 ID：miss 同样幂等返回 (false, nil)，不报错。
	miss, err := store.EraseSessionByOrderID(9999, gptdomain.EraseReasonRefunded, now)
	require.NoError(t, err)
	require.False(t, miss)
}

func TestListExpiredSessionsFiltersStateAndCursor(t *testing.T) {
	db := setupSessionDB(t)
	store := newSessionStore(t, db)
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	fresh := now.Add(10 * time.Minute)

	expiredAttached := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-a", "b1", "ei-a", gptdomain.SessionAttached, past, nil})
	expiredConsumed := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-b", "b1", "ei-b", gptdomain.SessionConsumed, past, nil})
	// 已到期但已是 expired / erased 终态，以及尚未到期的 attached，均不得被扫出。
	seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-c", "b1", "ei-c", gptdomain.SessionExpired, past, nil})
	seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-d", "b1", "ei-d", gptdomain.SessionErased, past, nil})
	seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-e", "b1", "ei-e", gptdomain.SessionAttached, fresh, nil})

	expired, err := store.ListExpiredSessions(now, 0, 10)
	require.NoError(t, err)
	require.Len(t, expired, 2)
	require.Equal(t, expiredAttached.ID, expired[0].ID)
	require.Equal(t, expiredConsumed.ID, expired[1].ID)

	// 游标分页：afterID 之后只返回下一页。
	page, err := store.ListExpiredSessions(now, expired[0].ID, 10)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, expiredConsumed.ID, page[0].ID)
}

func TestExpireSessionCASClearsCiphertextOnlyForActive(t *testing.T) {
	db := setupSessionDB(t)
	store := newSessionStore(t, db)
	now := time.Now().UTC()
	past := now.Add(-time.Minute)

	attached := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-x", "b1", "ei-x", gptdomain.SessionAttached, past, nil})
	consumed := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-y", "b1", "ei-y", gptdomain.SessionConsumed, past, nil})
	alreadyExpired := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-z", "b1", "ei-z", gptdomain.SessionExpired, past, nil})
	erased := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-w", "b1", "ei-w", gptdomain.SessionErased, past, nil})

	expired, err := store.ExpireSession(attached.ID, now)
	require.NoError(t, err)
	require.True(t, expired)
	expired, err = store.ExpireSession(consumed.ID, now)
	require.NoError(t, err)
	require.True(t, expired)

	for _, id := range []uint{attached.ID, consumed.ID} {
		var row gptdomain.Session
		require.NoError(t, db.First(&row, id).Error)
		require.Equal(t, gptdomain.SessionExpired, row.State)
		require.Equal(t, gptdomain.EraseReasonExpired, row.EraseReason)
		require.Equal(t, "", row.PayloadCiphertext)
		require.NotNil(t, row.ErasedAt)
	}

	// 已 expired / 已 erased 终态：CAS 不命中，返回 (false, nil)，行不被改写。
	missed, err := store.ExpireSession(alreadyExpired.ID, now)
	require.NoError(t, err)
	require.False(t, missed)
	var row gptdomain.Session
	require.NoError(t, db.First(&row, alreadyExpired.ID).Error)
	require.Equal(t, gptdomain.SessionExpired, row.State)
	require.NotEqual(t, "", row.PayloadCiphertext)

	missed, err = store.ExpireSession(erased.ID, now)
	require.NoError(t, err)
	require.False(t, missed)
	var erasedRow gptdomain.Session
	require.NoError(t, db.First(&erasedRow, erased.ID).Error)
	require.Equal(t, gptdomain.SessionErased, erasedRow.State)
	require.NotEqual(t, "", erasedRow.PayloadCiphertext)
}

func TestBindSessionToOrderRejectsNonAttached(t *testing.T) {
	db := setupSessionDB(t)
	store := newSessionStore(t, db)
	now := time.Now().UTC()

	session := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-1", "b1", "ei-1", gptdomain.SessionConsumed, now.Add(gptdomain.SessionTTL), nil})

	bound, err := store.BindSessionToOrder(session.ID, 3001, now)
	require.ErrorIs(t, err, gptcontract.ErrSessionOrderConflict)
	require.False(t, bound)

	var row gptdomain.Session
	require.NoError(t, db.First(&row, session.ID).Error)
	require.Nil(t, row.OrderID)
}

func TestSupersedeSessionForOrderReleasesBindingAndErasesActive(t *testing.T) {
	db := setupSessionDB(t)
	store := newSessionStore(t, db)
	now := time.Now().UTC()

	active := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-sup-1", "b1", "ei-sup-1", gptdomain.SessionAttached, now.Add(gptdomain.SessionTTL), ptr(uint(4001))})
	erased := seedSession(t, store, struct {
		tenant        string
		refDigest     string
		browserDigest string
		emailIndex    string
		state         gptdomain.SessionState
		expiresAt     time.Time
		orderID       *uint
	}{"1", "digest-sup-2", "b1", "ei-sup-2", gptdomain.SessionConsumed, now.Add(gptdomain.SessionTTL), ptr(uint(4002))})
	// 先把 4002 行擦除原因固定为 manual_review，验证已擦除行不会被改写。
	_, eraseErr := store.EraseSessionByOrderID(4002, gptdomain.EraseReasonManualReview, now)
	require.NoError(t, eraseErr)

	hit, err := store.SupersedeSessionForOrder(4001, now)
	require.NoError(t, err)
	require.True(t, hit)
	var activeRow gptdomain.Session
	require.NoError(t, db.First(&activeRow, active.ID).Error)
	require.Equal(t, gptdomain.SessionErased, activeRow.State)
	require.Equal(t, gptdomain.EraseReasonSuperseded, activeRow.EraseReason)
	require.Equal(t, "", activeRow.PayloadCiphertext)
	require.Nil(t, activeRow.OrderID)

	// 已擦除行只释放绑单位，不改写既有擦除原因。
	hitAgain, err := store.SupersedeSessionForOrder(4002, now)
	require.NoError(t, err)
	require.True(t, hitAgain)
	var erasedRow gptdomain.Session
	require.NoError(t, db.First(&erasedRow, erased.ID).Error)
	require.Equal(t, gptdomain.EraseReasonManualReview, erasedRow.EraseReason)
	require.Nil(t, erasedRow.OrderID)

	// 未命中订单幂等 no-op。
	miss, err := store.SupersedeSessionForOrder(4003, now)
	require.NoError(t, err)
	require.False(t, miss)
}

package credential_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// setupFactsDB 起内存 SQLite 并自动迁移会话等领域模型；供真实 store + 真实密文往返用例。
func setupFactsDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_facts_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}, &gptdomain.Session{}))
	return db
}

func newFactsStore(db *gorm.DB) *gptgormstore.Store {
	return gptgormstore.NewWithKeys(db, gptgormstore.Keys{
		AESSecret:   "facts-aes-secret-with-32-bytes-0123456789ab",
		IndexSecret: "facts-index-key-with-32-bytes-0000000000",
	})
}

func factsSessionRaw(t *testing.T, now time.Time) string {
	return `{"user":{"email":"Buyer@Example.com"},"account":{"id":"acct-9f3a"},"accessToken":"` +
		testJWT(t, now.Add(time.Hour)) + `","sessionToken":"sess-secret"}`
}

// TestListSessionFactsReadsPersistedMaskedColumns 走真实 store + 真实密文往返：
// 提交落库时展示列就地算好；列表事实只读展示列，不带出完整邮箱 / 账号 / 令牌原文。
func TestListSessionFactsReadsPersistedMaskedColumns(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := setupFactsDB(t)
	store := newFactsStore(db)
	svc := newTestService(store, now)

	res, err := svc.Submit(context.Background(), "tenant-1", "browser-a", factsSessionRaw(t, now))
	require.NoError(t, err)
	require.NotEmpty(t, res.SessionRef)

	var row gptdomain.Session
	require.NoError(t, db.First(&row).Error)
	require.Equal(t, "b***@e***.com", row.EmailMasked)
	require.Equal(t, "acc***", row.AccountMasked)
	require.NotEmpty(t, row.PayloadCiphertext)

	// 绑单后列表按父订单对齐事实。
	ok, err := store.BindSessionToOrder(row.ID, 7701, now)
	require.NoError(t, err)
	require.True(t, ok)

	facts, err := svc.ListSessionFacts(context.Background(), []uint{7701})
	require.NoError(t, err)
	require.Len(t, facts, 1)
	fact := facts[0]
	require.Equal(t, uint(7701), fact.OrderID)
	require.Equal(t, string(gptdomain.SessionAttached), fact.State)
	require.Equal(t, "b***@e***.com", fact.EmailMasked)
	require.Equal(t, "acc***", fact.AccountMasked)

	// 事实体不得含完整邮箱 / 本地部分 / 完整域名 / 账号原文 / 令牌。
	blob := fmt.Sprintf("%v", fact)
	for _, leak := range []string{"buyer", "Buyer", "example.com", "acct-9f3a", "acct-9", "sess-secret", "accessToken"} {
		if strings.Contains(blob, leak) {
			t.Fatalf("列表事实泄露 %q: %v", leak, fact)
		}
	}
}

// TestRevealForAdminReturnsControlledFruits 唯一解密读路径：attached 行可 reveal，
// 邮箱为受控明文，账号回掩码，指纹与 EvidenceFingerprint(email) 一致。
func TestRevealForAdminReturnsControlledFruits(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := setupFactsDB(t)
	store := newFactsStore(db)
	svc := newTestService(store, now)

	_, err := svc.Submit(context.Background(), "tenant-1", "browser-a", factsSessionRaw(t, now))
	require.NoError(t, err)
	var row gptdomain.Session
	require.NoError(t, db.First(&row).Error)
	ok, err := store.BindSessionToOrder(row.ID, 7702, now)
	require.NoError(t, err)
	require.True(t, ok)

	reveal, err := svc.RevealForAdmin(context.Background(), 7702)
	require.NoError(t, err)
	require.True(t, reveal.Revealable)
	require.Equal(t, "buyer@example.com", reveal.Email)
	require.Equal(t, "acc***", reveal.AccountID)
	require.Equal(t, gptcontract.EvidenceFingerprint("buyer@example.com"), reveal.Fingerprint)
	require.Equal(t, string(gptdomain.SessionAttached), reveal.State)
	// 账号掩码不得回显完整账号原文。
	if strings.Contains(reveal.AccountID, "acct-9f3a") {
		t.Fatalf("账号掩码回显原文: %q", reveal.AccountID)
	}
}

// TestRevealForAdminErasedIsNotRevealable 已擦除或带擦除原因的行不可 reveal；
// 展示列保留供后台识别，明文不被解出。
func TestRevealForAdminErasedIsNotRevealable(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := setupFactsDB(t)
	store := newFactsStore(db)
	svc := newTestService(store, now)

	_, err := svc.Submit(context.Background(), "tenant-1", "browser-a", factsSessionRaw(t, now))
	require.NoError(t, err)
	var row gptdomain.Session
	require.NoError(t, db.First(&row).Error)
	ok, err := store.BindSessionToOrder(row.ID, 7703, now)
	require.NoError(t, err)
	require.True(t, ok)

	// 模拟人工复核擦除：清密文、置 erased 与原因，展示列保留。
	ok, err = store.EraseSession(row.ID, gptdomain.EraseReasonManualReview, now)
	require.NoError(t, err)
	require.True(t, ok)

	facts, err := svc.ListSessionFacts(context.Background(), []uint{7703})
	require.NoError(t, err)
	require.Len(t, facts, 1)
	require.Equal(t, string(gptdomain.SessionErased), facts[0].State)
	require.Equal(t, "b***@e***.com", facts[0].EmailMasked, "展示列在擦除后必须保留")
	require.NotNil(t, facts[0].ErasedAt)

	reveal, err := svc.RevealForAdmin(context.Background(), 7703)
	require.NoError(t, err)
	require.False(t, reveal.Revealable)
	require.Empty(t, reveal.Email)
	require.Empty(t, reveal.AccountID)
	require.Empty(t, reveal.Fingerprint)
}

// TestListSessionFactsMissingOrderReturnsEmpty 无绑定会话的订单回空事实，不解密。
func TestListSessionFactsMissingOrderReturnsEmpty(t *testing.T) {
	db := setupFactsDB(t)
	store := newFactsStore(db)
	svc := newTestService(store, time.Now().UTC())

	facts, err := svc.ListSessionFacts(context.Background(), []uint{8801})
	require.NoError(t, err)
	require.Empty(t, facts)

	reveal, err := svc.RevealForAdmin(context.Background(), 8801)
	require.NoError(t, err)
	require.False(t, reveal.Revealable)
}

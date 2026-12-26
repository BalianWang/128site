package recharge_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

const (
	testGuestSecret = "order-guest-credential-secret-0123456789"
	testAESSecret   = "recharge-contact-aes-secret-abcdefghijklmnop"
	testIndexSecret = "recharge-contact-index-secret-qrstuvwxyz0123"
)

func setupRechargeTaskDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:order_recharge_keys_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

// rechargeTx 从订单事务端口取充值仓储，与订单应用层使用同一断言口径。
func rechargeTx(t *testing.T, tx ordercontract.Transaction) gptcontract.Store {
	t.Helper()
	port, ok := any(tx).(gptcontract.RechargeTx)
	if !ok {
		t.Fatal("order transaction does not implement gpt recharge tx port")
	}
	return port.Recharge()
}

func newRechargeKeys() gptgormstore.Keys {
	return gptgormstore.Keys{AESSecret: testAESSecret, IndexSecret: testIndexSecret}
}

// TestRechargeTaskWrittenInOrderTxIsReadableByRechargeKeys 是缺陷 09 的验收用例：
// 订单事务内创建的充值任务，必须能被读取侧（找回匹配、后台解密）用充值密钥读到并解回明文。
func TestRechargeTaskWrittenInOrderTxIsReadableByRechargeKeys(t *testing.T) {
	db := setupRechargeTaskDB(t)
	const contact = "buyer@example.com"

	orderStore := ordergormstore.New(db, testGuestSecret)
	writer := orderStore.WithRechargeTxStore(func(tx *gorm.DB) gptcontract.Store {
		return gptgormstore.NewWithKeys(tx, newRechargeKeys())
	})
	if err := writer.WithinTransaction(func(tx ordercontract.Transaction) error {
		return rechargeTx(t, tx).CreateTask(&gptdomain.Task{
			TenantID:     "default",
			RequestKey:   "req-1001",
			ChildOrderID: 1001,
			Contact:      contact,
			Status:       gptdomain.StatusQueued,
		})
	}); err != nil {
		t.Fatalf("create task in order tx failed: %v", err)
	}

	reader := gptgormstore.NewWithKeys(db, newRechargeKeys())
	tasks, _, err := reader.ListTasksFiltered(gptcontract.TaskListFilter{Contact: contact})
	if err != nil {
		t.Fatalf("list by contact index failed: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("tasks by contact index = %d, want 1（写读密钥不一致会让找回匹配失效）", len(tasks))
	}
	task := tasks[0]
	if task.ContactIndex == "" || task.ContactCiphertext == "" {
		t.Fatalf("task missing encrypted contact fields: %+v", task)
	}
	if task.ContactIndex == contact || strings.Contains(task.ContactIndex, "buyer") {
		t.Fatalf("contact index must be opaque, got %q", task.ContactIndex)
	}
	if task.ContactCiphertext == contact || strings.Contains(task.ContactCiphertext, "buyer") {
		t.Fatalf("contact ciphertext must not contain plaintext, got %q", task.ContactCiphertext)
	}
	if task.Contact != "" {
		t.Fatalf("plaintext contact must not be stored, got %q", task.Contact)
	}
	plaintext, err := reader.DecryptContactCiphertext(task.ContactCiphertext)
	if err != nil {
		t.Fatalf("decrypt with recharge keys failed: %v（写侧密钥与读侧不一致）", err)
	}
	if plaintext != contact {
		t.Fatalf("decrypted contact = %q, want %q", plaintext, contact)
	}
}

// TestRechargeTaskWrittenLegacySecretIsUnreadable 记录修复前的失败形态：
// 事务内沿用访客凭据密钥写入的任务，读取侧既匹配不到索引、也解不开密文。
func TestRechargeTaskWrittenLegacySecretIsUnreadable(t *testing.T) {
	db := setupRechargeTaskDB(t)
	const contact = "legacy@example.com"

	legacyStore := ordergormstore.New(db, testGuestSecret)
	if err := legacyStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		return rechargeTx(t, tx).CreateTask(&gptdomain.Task{
			TenantID:     "default",
			RequestKey:   "req-2002",
			ChildOrderID: 2002,
			Contact:      contact,
			Status:       gptdomain.StatusQueued,
		})
	}); err != nil {
		t.Fatalf("create task in order tx failed: %v", err)
	}

	reader := gptgormstore.NewWithKeys(db, newRechargeKeys())
	tasks, _, err := reader.ListTasksFiltered(gptcontract.TaskListFilter{Contact: contact})
	if err != nil {
		t.Fatalf("list by contact index failed: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("legacy-secret task matched recharge index unexpectedly: %d", len(tasks))
	}

	var stored gptdomain.Task
	if err := db.Where("child_order_id = ?", 2002).First(&stored).Error; err != nil {
		t.Fatalf("load stored task failed: %v", err)
	}
	if _, err := reader.DecryptContactCiphertext(stored.ContactCiphertext); err == nil {
		t.Fatal("legacy-secret ciphertext must not decrypt with recharge keys")
	}
}

// TestOrderStoreWithoutFactoryKeepsLegacyBehaviour 保护"未配置充值密钥"的测试装配：
// 没有工厂时事务内仍按访客凭据密钥构造，避免影响其他工作流。
func TestOrderStoreWithoutFactoryKeepsLegacyBehaviour(t *testing.T) {
	db := setupRechargeTaskDB(t)
	const contact = "plain@example.com"

	store := ordergormstore.New(db, testGuestSecret)
	if err := store.WithinTransaction(func(tx ordercontract.Transaction) error {
		return rechargeTx(t, tx).CreateTask(&gptdomain.Task{
			TenantID:     "default",
			RequestKey:   "req-3003",
			ChildOrderID: 3003,
			Contact:      contact,
			Status:       gptdomain.StatusQueued,
		})
	}); err != nil {
		t.Fatalf("create task failed: %v", err)
	}
	var stored gptdomain.Task
	if err := db.Where("child_order_id = ?", 3003).First(&stored).Error; err != nil {
		t.Fatalf("load stored task failed: %v", err)
	}
	if stored.ContactIndex == "" || stored.ContactCiphertext == "" {
		t.Fatalf("legacy path must still encrypt contact: %+v", stored)
	}
	if stored.Contact != "" {
		t.Fatalf("plaintext contact must not be stored, got %q", stored.Contact)
	}
}

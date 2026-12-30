package gormstore

import (
	"fmt"
	"strings"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"

	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	usercontract "github.com/dujiao-next/internal/modules/identity/user/contract"
	userstore "github.com/dujiao-next/internal/modules/identity/user/infrastructure/gormstore"

	userdomain "github.com/dujiao-next/internal/modules/identity/user/domain"

	externalidentitydomain "github.com/dujiao-next/internal/modules/identity/externalidentity/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupAdminSearchRepositoryTest(t *testing.T) (*userstore.Store, *Store, *gorm.DB) {
	t.Helper()
	dsn := fmt.Sprintf("file:admin_search_repo_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&userdomain.User{}, &externalidentitydomain.Identity{}, &orderdomain.Order{}, &orderdomain.OrderItem{}, &fulfillmentdomain.Fulfillment{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return userstore.New(db), New(db, "test-guest-credential-secret-with-32-bytes"), db
}

func TestUserRepositoryListSupportsOAuthKeyword(t *testing.T) {
	userRepo, _, db := setupAdminSearchRepositoryTest(t)

	user1 := userdomain.User{Email: "telegram_6059928735@login.local", PasswordHash: "hash", DisplayName: "TG Buyer", Status: "active"}
	user2 := userdomain.User{Email: "normal@example.com", PasswordHash: "hash", DisplayName: "Normal User", Status: "active"}
	if err := db.Create(&user1).Error; err != nil {
		t.Fatalf("create user1 failed: %v", err)
	}
	if err := db.Create(&user2).Error; err != nil {
		t.Fatalf("create user2 failed: %v", err)
	}
	if err := db.Create(&externalidentitydomain.Identity{
		UserID:         user1.ID,
		Provider:       "telegram",
		ProviderUserID: "6059928735",
		Username:       "tg_demo_user",
	}).Error; err != nil {
		t.Fatalf("create oauth identity failed: %v", err)
	}

	users, total, err := userRepo.List(usercontract.ListFilter{Page: 1, PageSize: 20, Keyword: "tg_demo_user"})
	if err != nil {
		t.Fatalf("list by username failed: %v", err)
	}
	if total != 1 || len(users) != 1 || users[0].ID != user1.ID {
		t.Fatalf("unexpected result by username: total=%d users=%+v", total, users)
	}

	users, total, err = userRepo.List(usercontract.ListFilter{Page: 1, PageSize: 20, Keyword: "6059928735"})
	if err != nil {
		t.Fatalf("list by provider user id failed: %v", err)
	}
	if total != 1 || len(users) != 1 || users[0].ID != user1.ID {
		t.Fatalf("unexpected result by provider user id: total=%d users=%+v", total, users)
	}

	users, total, err = userRepo.List(usercontract.ListFilter{Page: 1, PageSize: 20, UserID: user2.ID})
	if err != nil {
		t.Fatalf("list by user id failed: %v", err)
	}
	if total != 1 || len(users) != 1 || users[0].ID != user2.ID {
		t.Fatalf("unexpected result by user id: total=%d users=%+v", total, users)
	}
}

func TestOrderRepositoryListAdminSupportsUserKeyword(t *testing.T) {
	_, orderRepo, db := setupAdminSearchRepositoryTest(t)

	user := userdomain.User{Email: "telegram_6059928735@login.local", PasswordHash: "hash", DisplayName: "TG Buyer", Status: "active"}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("create user failed: %v", err)
	}
	if err := db.Create(&externalidentitydomain.Identity{
		UserID:         user.ID,
		Provider:       "telegram",
		ProviderUserID: "6059928735",
		Username:       "tg_demo_user",
	}).Error; err != nil {
		t.Fatalf("create oauth identity failed: %v", err)
	}

	order := orderdomain.Order{
		OrderNo:   "DJ-ORDER-TG-001",
		UserID:    user.ID,
		Status:    "paid",
		Currency:  "USD",
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	if err := db.Create(&order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	rows, total, err := orderRepo.ListAdmin(ordercontract.ListFilter{Page: 1, PageSize: 20, UserKeyword: "tg_demo_user"})
	if err != nil {
		t.Fatalf("list orders by oauth username failed: %v", err)
	}
	if total != 1 || len(rows) != 1 || rows[0].ID != order.ID {
		t.Fatalf("unexpected result by oauth username: total=%d rows=%+v", total, rows)
	}

	rows, total, err = orderRepo.ListAdmin(ordercontract.ListFilter{Page: 1, PageSize: 20, UserKeyword: "6059928735"})
	if err != nil {
		t.Fatalf("list orders by provider user id failed: %v", err)
	}
	if total != 1 || len(rows) != 1 || rows[0].ID != order.ID {
		t.Fatalf("unexpected result by provider user id: total=%d rows=%+v", total, rows)
	}
}

// createSKUAdminOrder 创建父单（parentID=nil）；当 childSKU 非空时同时创建一个
// 携带指定 SKU 快照的子单（充值父子单结构）。返回父单 ID。
func createSKUAdminOrder(t *testing.T, db *gorm.DB, orderNo, status, parentSKU, childSKU string) uint {
	t.Helper()
	now := time.Now().UTC()
	parent := orderdomain.Order{
		OrderNo:   orderNo,
		Status:    status,
		Currency:  "CNY",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(&parent).Error; err != nil {
		t.Fatalf("create parent order %s failed: %v", orderNo, err)
	}
	createItem := func(orderID uint, skuCode string) {
		if skuCode == "" {
			return
		}
		item := orderdomain.OrderItem{
			OrderID:         orderID,
			TitleJSON:       jsonmap.JSON{"zh-CN": skuCode},
			SKUSnapshotJSON: jsonmap.JSON{"sku_code": skuCode, "plan_type": "mock001"},
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := db.Create(&item).Error; err != nil {
			t.Fatalf("create order item for %s failed: %v", orderNo, err)
		}
	}
	createItem(parent.ID, parentSKU)
	if childSKU != "" {
		child := orderdomain.Order{
			OrderNo:   orderNo + "-C1",
			ParentID:  &parent.ID,
			Status:    status,
			Currency:  "CNY",
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := db.Create(&child).Error; err != nil {
			t.Fatalf("create child order %s failed: %v", orderNo, err)
		}
		createItem(child.ID, childSKU)
	}
	return parent.ID
}

func listAdminOrderIDs(t *testing.T, repo *Store, filter ordercontract.ListFilter) map[uint]bool {
	t.Helper()
	rows, total, err := repo.ListAdmin(filter)
	if err != nil {
		t.Fatalf("ListAdmin failed: %v", err)
	}
	if int64(len(rows)) != total {
		t.Fatalf("total=%d but returned %d rows", total, len(rows))
	}
	ids := make(map[uint]bool, len(rows))
	for _, row := range rows {
		ids[row.ID] = true
	}
	return ids
}

// 管理列表默认同时展示真实单与测试单；sku_code 精确命中，且兼容父/子单结构。
func TestOrderRepositoryListAdminFiltersBySKUCode(t *testing.T) {
	_, orderRepo, db := setupAdminSearchRepositoryTest(t)

	realParent := createSKUAdminOrder(t, db, "DJ-SKU-REAL-PARENT", "paid", "", "PLUS")
	mockDirect := createSKUAdminOrder(t, db, "DJ-SKU-MOCK-DIRECT", "pending_payment", gptcontract.TestSKUCode, "")
	mockChild := createSKUAdminOrder(t, db, "DJ-SKU-MOCK-CHILD", "paid", "", gptcontract.TestSKUCode)
	mockRefunded := createSKUAdminOrder(t, db, "DJ-SKU-MOCK-REFUND", "refunded", gptcontract.TestSKUCode, "")
	mockFailed := createSKUAdminOrder(t, db, "DJ-SKU-MOCK-FAILED", "failed", "", gptcontract.TestSKUCode)

	all := listAdminOrderIDs(t, orderRepo, ordercontract.ListFilter{Page: 1, PageSize: 50})
	for _, id := range []uint{realParent, mockDirect, mockChild, mockRefunded, mockFailed} {
		if !all[id] {
			t.Fatalf("default admin list must include order %d, got %v", id, all)
		}
	}
	if len(all) != 5 {
		t.Fatalf("default list want 5 parent orders, got %d", len(all))
	}

	mockOnly := listAdminOrderIDs(t, orderRepo, ordercontract.ListFilter{
		Page: 1, PageSize: 50, SKUCode: gptcontract.TestSKUCode,
	})
	if len(mockOnly) != 4 {
		t.Fatalf("mock filter want 4 orders, got %d: %v", len(mockOnly), mockOnly)
	}
	for _, id := range []uint{mockDirect, mockChild, mockRefunded, mockFailed} {
		if !mockOnly[id] {
			t.Fatalf("mock filter missing order %d, got %v", id, mockOnly)
		}
	}
	if mockOnly[realParent] {
		t.Fatalf("mock filter must exclude real parent %d", realParent)
	}

	realOnly := listAdminOrderIDs(t, orderRepo, ordercontract.ListFilter{
		Page: 1, PageSize: 50, SKUCode: "PLUS",
	})
	if len(realOnly) != 1 || !realOnly[realParent] {
		t.Fatalf("real filter want only parent %d, got %v", realParent, realOnly)
	}
}

// 小写或带首尾空格的 sku_code 筛选（后台历史输入/直写快照）仍按归一编码命中。
func TestOrderRepositoryListAdminSKUCodeFilterNormalizesCaseAndSpace(t *testing.T) {
	_, orderRepo, db := setupAdminSearchRepositoryTest(t)
	canonicalID := createSKUAdminOrder(t, db, "DJ-SKU-NORM-CANONICAL", "paid", gptcontract.TestSKUCode, "")
	lowerID := createSKUAdminOrder(t, db, "DJ-SKU-NORM-LOWER", "paid", "", "mock001")
	spacedID := createSKUAdminOrder(t, db, "DJ-SKU-NORM-SPACED", "paid", "", " Mock001 ")

	for _, filterCode := range []string{"mock001", " mock001 ", "MOCK001"} {
		ids := listAdminOrderIDs(t, orderRepo, ordercontract.ListFilter{
			Page: 1, PageSize: 50, SKUCode: filterCode,
		})
		for _, id := range []uint{canonicalID, lowerID, spacedID} {
			if !ids[id] {
				t.Fatalf("filter %q must match order %d, got %v", filterCode, id, ids)
			}
		}
		if len(ids) != 3 {
			t.Fatalf("filter %q want 3 orders, got %d: %v", filterCode, len(ids), ids)
		}
	}
}

// 未知/不存在的 SKU 编码返回空集（参数化匹配，不做模糊包含）。
func TestOrderRepositoryListAdminSKUCodeExactMatch(t *testing.T) {
	_, orderRepo, db := setupAdminSearchRepositoryTest(t)
	createSKUAdminOrder(t, db, "DJ-SKU-EXACT", "paid", gptcontract.TestSKUCode, "")

	ids := listAdminOrderIDs(t, orderRepo, ordercontract.ListFilter{
		Page: 1, PageSize: 50, SKUCode: "MOCK",
	})
	if len(ids) != 0 {
		t.Fatalf("partial sku code must not match, got %v", ids)
	}
}

// 方言 JSON 提取表达式：SQLite 使用 json_extract，Postgres 使用 ->>。
func TestOrderSKUExistsSQLDialect(t *testing.T) {
	sqlite := orderSKUExistsSQL("sqlite", "orders.id")
	if !containsAll(sqlite, "json_extract(oi.sku_snapshot_json, '$.sku_code')", "orders.id", "parent_id") {
		t.Fatalf("sqlite EXISTS expression missing expected fragments: %s", sqlite)
	}
	if countPlaceholders(sqlite) != 1 {
		t.Fatalf("sqlite expression must have exactly one parameter placeholder: %s", sqlite)
	}

	postgres := orderSKUExistsSQL("postgres", "payments.order_id")
	if !containsAll(postgres, "oi.sku_snapshot_json::jsonb->>'sku_code'", "payments.order_id", "parent_id") {
		t.Fatalf("postgres EXISTS expression missing expected fragments: %s", postgres)
	}
	if countPlaceholders(postgres) != 1 {
		t.Fatalf("postgres expression must have exactly one parameter placeholder: %s", postgres)
	}
}

func containsAll(value string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(value, part) {
			return false
		}
	}
	return true
}

func countPlaceholders(value string) int {
	return strings.Count(value, "?")
}

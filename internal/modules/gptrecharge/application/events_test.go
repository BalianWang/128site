package application_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/dujiao-next/internal/logger"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcredential "github.com/dujiao-next/internal/modules/gptrecharge/application/credential"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// 事件名一次定义，与生产发出的 message 逐字一致；后续检索口径不得改名。
const (
	eventSessionCreated      = "gpt_recharge_session_created"
	eventSessionErased       = "gpt_recharge_session_erased"
	eventSubmitAccepted      = "submit_accepted"
	eventSubmitUnknown       = "submit_unknown"
	eventManualReviewEntered = "manual_review_entered"
)

// attachObserver 把全局日志实例替换为 observer 内核，返回还原函数与捕获句柄。
// 与既有 receipt_test.go 同一装配口径：直接替换导出的 logger.L，生产代码经 logger.Infow/Warnw 取值。
func attachEventsObserver(t *testing.T) (*observer.ObservedLogs, func()) {
	t.Helper()
	core, logs := observer.New(zap.DebugLevel)
	original := logger.L
	logger.L = zap.New(core)
	return logs, func() { logger.L = original }
}

func eventsByMessage(logs *observer.ObservedLogs, name string) []observer.LoggedEntry {
	return logs.FilterMessage(name).All()
}

// eventBlob 汇总一条事件的 message 与上下文字段，供明文泄露扫描。
func eventBlob(e observer.LoggedEntry) string {
	parts := []string{e.Message}
	for k, v := range e.ContextMap() {
		parts = append(parts, fmt.Sprintf("%v=%v", k, v))
	}
	return strings.Join(parts, " ")
}

// assertEventsClean 扫描全部已捕获事件：敏感原文不得出现在 message 或任何字段值里。
func assertEventsClean(t *testing.T, logs *observer.ObservedLogs, leaks []string) {
	t.Helper()
	for _, e := range logs.All() {
		blob := eventBlob(e)
		for _, leak := range leaks {
			if strings.Contains(blob, leak) {
				t.Fatalf("事件 %q 泄露敏感原文 %q: %s", e.Message, leak, blob)
			}
		}
	}
}

// futureAccessTokenJWT 构造一个不签名、exp 在未来的测试 accessToken；本端只解析 exp。
func futureAccessTokenJWT(t *testing.T, now time.Time) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	payload, err := json.Marshal(map[string]any{"exp": now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + "."
}

func eventSessionRaw(t *testing.T, now time.Time) string {
	return `{"user":{"email":"Buyer@Example.com"},"account":{"id":"acct-9f3a"},"accessToken":"` +
		futureAccessTokenJWT(t, now) + `","sessionToken":"sess-secret"}`
}

// TestEvents_SessionCreated 买家提交会话后产生 session_created 事件：
// 只带 session_id / tenant_id / email_index_prefix，不含邮箱、账号、令牌原文。
func TestEvents_SessionCreated(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := setupEventsDB(t)
	store := gptgormstore.NewWithKeys(db, gptgormstore.Keys{
		AESSecret:   testSubmitSecret,
		IndexSecret: testSubmitSecret,
	})
	svc := gptcredential.NewService(gptcredential.Options{
		Store:     store,
		AESSecret: testSubmitSecret,
		Now:       func() time.Time { return now },
	})

	logs, restore := attachEventsObserver(t)
	defer restore()

	res, err := svc.Submit(context.Background(), "tenant-evt-1", "browser-evt", eventSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if res.SessionRef == "" {
		t.Fatal("SessionRef 不能为空")
	}

	entries := eventsByMessage(logs, eventSessionCreated)
	if len(entries) != 1 {
		t.Fatalf("%s 出现 %d 条, want 1", eventSessionCreated, len(entries))
	}
	fields := entries[0].ContextMap()
	for _, key := range []string{"session_id", "tenant_id", "email_index_prefix"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("%s 缺字段 %q; fields=%v", eventSessionCreated, key, fields)
		}
	}
	if fields["tenant_id"] != "tenant-evt-1" {
		t.Fatalf("tenant_id = %v", fields["tenant_id"])
	}
	prefix, _ := fields["email_index_prefix"].(string)
	if len(prefix) != 8 {
		t.Fatalf("email_index_prefix 应为 HMAC 截断前 8 位, got %q", prefix)
	}
	assertEventsClean(t, logs, []string{"sess-secret", "buyer@example.com", "Buyer@Example.com", "acct-9f3a"})
}

// TestEvents_SessionErased 买家销毁会话后产生 session_erased 事件：
// 带 session_id / order_id / reason，不落凭据原文。
func TestEvents_SessionErased(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := setupEventsDB(t)
	store := gptgormstore.NewWithKeys(db, gptgormstore.Keys{
		AESSecret:   testSubmitSecret,
		IndexSecret: testSubmitSecret,
	})
	svc := gptcredential.NewService(gptcredential.Options{
		Store:     store,
		AESSecret: testSubmitSecret,
		Now:       func() time.Time { return now },
	})

	res, err := svc.Submit(context.Background(), "tenant-evt-2", "browser-evt", eventSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	logs, restore := attachEventsObserver(t)
	defer restore()

	if err := svc.Destroy(context.Background(), "tenant-evt-2", res.SessionRef, "browser-evt"); err != nil {
		t.Fatalf("destroy: %v", err)
	}

	entries := eventsByMessage(logs, eventSessionErased)
	if len(entries) != 1 {
		t.Fatalf("%s 出现 %d 条, want 1", eventSessionErased, len(entries))
	}
	fields := entries[0].ContextMap()
	for _, key := range []string{"session_id", "order_id", "reason"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("%s 缺字段 %q; fields=%v", eventSessionErased, key, fields)
		}
	}
	if fields["reason"] != gptdomain.EraseReasonBuyerDestroyed {
		t.Fatalf("reason = %v", fields["reason"])
	}
	assertEventsClean(t, logs, []string{"sess-secret", "buyer@example.com", "acct-9f3a"})
}

// TestEvents_SubmitAccepted 上游受理后产生 submit_accepted 事件：
// 带 task_id / attempt_no / upstream_uuid；受理路径不产生 manual_review_entered。
func TestEvents_SubmitAccepted(t *testing.T) {
	ctx := context.Background()
	db := setupEventsDB(t)
	merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{
		UpstreamUUID: "UP-EVT-1", CardKey: "PLUS-cdk-evt", OrderType: "card_key", PlanType: "plus",
	}}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 31, SKUID: 21, CardKey: "PLUS-cdk-evt"}}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, cards, &fakeSubmitAlerts{})
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 3001, childID: 4001, grant: true, target: true})

	logs, restore := attachEventsObserver(t)
	defer restore()

	if err := svc.Submit(ctx, task.ID, 0); err != nil {
		t.Fatalf("submit: %v", err)
	}

	entries := eventsByMessage(logs, eventSubmitAccepted)
	if len(entries) != 1 {
		t.Fatalf("%s 出现 %d 条, want 1", eventSubmitAccepted, len(entries))
	}
	fields := entries[0].ContextMap()
	for _, key := range []string{"task_id", "attempt_no", "upstream_uuid"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("%s 缺字段 %q; fields=%v", eventSubmitAccepted, key, fields)
		}
	}
	if fields["upstream_uuid"] != "UP-EVT-1" {
		t.Fatalf("upstream_uuid = %v", fields["upstream_uuid"])
	}
	if len(eventsByMessage(logs, eventManualReviewEntered)) != 0 {
		t.Fatal("受理路径不得产生 manual_review_entered")
	}
	assertEventsClean(t, logs, []string{"sess-secret", "buyer@example.com", "PLUS-cdk-evt", "acct-9f3a"})
}

// TestEvents_SubmitUnknown 结局不明冻结后产生 submit_unknown 与 manual_review_entered：
// 各一条，字段为 task_id / attempt_no / reason；不携带上游原文。
func TestEvents_SubmitUnknown(t *testing.T) {
	ctx := context.Background()
	db := setupEventsDB(t)
	merchant := &fakeSubmitMerchant{err: &gptcontract.MerchantFailure{
		Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonNon2xx,
		HTTPStatus: 500, Code: 50001, Correlation: "corr-evt",
	}}
	cards := &fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 32, SKUID: 21, CardKey: "PLUS-cdk-evt-2"}}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true}, cards, &fakeSubmitAlerts{})
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 3002, childID: 4002, grant: true, target: true})

	logs, restore := attachEventsObserver(t)
	defer restore()

	if err := svc.Submit(ctx, task.ID, 0); err == nil {
		t.Fatal("结局不明必须向上返回错误")
	}

	unknown := eventsByMessage(logs, eventSubmitUnknown)
	if len(unknown) != 1 {
		t.Fatalf("%s 出现 %d 条, want 1", eventSubmitUnknown, len(unknown))
	}
	unknownFields := unknown[0].ContextMap()
	for _, key := range []string{"task_id", "attempt_no", "reason"} {
		if _, ok := unknownFields[key]; !ok {
			t.Fatalf("%s 缺字段 %q; fields=%v", eventSubmitUnknown, key, unknownFields)
		}
	}
	if unknownFields["reason"] != gptapplication.UnknownOutcomeReason {
		t.Fatalf("submit_unknown reason = %v", unknownFields["reason"])
	}

	reviewed := eventsByMessage(logs, eventManualReviewEntered)
	if len(reviewed) != 1 {
		t.Fatalf("%s 出现 %d 条, want 1", eventManualReviewEntered, len(reviewed))
	}
	reviewFields := reviewed[0].ContextMap()
	for _, key := range []string{"task_id", "attempt_no", "reason"} {
		if _, ok := reviewFields[key]; !ok {
			t.Fatalf("%s 缺字段 %q; fields=%v", eventManualReviewEntered, key, reviewFields)
		}
	}
	assertEventsClean(t, logs, []string{"sess-secret", "buyer@example.com", "PLUS-cdk-evt-2", "acct-9f3a", "corr-evt"})
}

// setupEventsDB 起内存 SQLite 并迁移任务 / 收款 / 事件 / 会话模型；供事件观察用例复用。
func setupEventsDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_events_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sqlDB failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}, &gptdomain.Session{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

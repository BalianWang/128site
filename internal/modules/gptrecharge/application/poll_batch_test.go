package application_test

// 缺陷 21 验收：批量查询结果只能推进**本批实际请求**的任务。
//
//   - 响应里出现本批没请求的 UUID（只查 A 返回 B）→ 不推进 B，只告警；
//   - 同一 UUID 多条结果结论冲突 → 转人工，不按到达顺序取首条核销；
//   - 代次 / 商户与请求侧不一致 → 不得推进；
//   - 漏项 → 任务事实不变。

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"gorm.io/gorm"
)

// seedBatchTask 造一张在途任务；RequestKey / 子单号按 UUID 区分，避免唯一索引冲突。
// seedBatchChildID 递增子单号，避免 child_order_id 唯一索引冲突。
func seedBatchChildID() uint {
	return uint(atomic.AddUint64(&seedBatchChild, 1) + 5000)
}

var seedBatchChild uint64

func seedBatchTask(t *testing.T, db *gorm.DB, status gptdomain.Status, uuid string) *gptdomain.Task {
	t.Helper()
	key := "RK-" + uuid
	task := &gptdomain.Task{
		TenantID:      "test",
		RequestKey:    key,
		ChildOrderID:  seedBatchChildID(),
		Status:        status,
		AttemptNo:     0,
		BrowserDigest: "digest-1",
		UpstreamUUID:  &uuid,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed task %s failed: %v", uuid, err)
	}
	return task
}

// newBatchPollService 构造带告警记录器的查询服务。
func newBatchPollService(t *testing.T, db *gorm.DB, results []gptcontract.Result) (*gptapplication.PollService, *fakePollAlerts) {
	t.Helper()
	alerts := &fakePollAlerts{}
	svc := gptapplication.NewPollService(gptapplication.PollOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: &fakePollMerchant{results: results},
		Cards:    &fakePollCards{},
		Gate:     &fakePollGate{enabled: true, slot: true},
		Alerts:   alerts,
	})
	return svc, alerts
}

// TestReviewBatchResultsDoNotAdvanceUnrequestedTasks 只查 A 却返回 B：B 不得被推进。
func TestReviewBatchResultsDoNotAdvanceUnrequestedTasks(t *testing.T) {
	db := setupPollDB(t)
	requested := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-A")
	unrequested := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-B")

	svc, alerts := newBatchPollService(t, db, nil)
	expected := []gptcontract.QueryExpectation{{
		UUID: "uuid-A", TaskID: requested.ID, Version: requested.Version, AttemptNo: requested.AttemptNo,
	}}
	results := []gptcontract.Result{{
		UpstreamUUID: "uuid-B", Status: gptcontract.MerchantStatusFailed, FailureReason: "boom",
	}}
	if err := svc.ApplyResults(context.Background(), expected, results); err != nil {
		t.Fatalf("apply results failed: %v", err)
	}

	after := reloadPollTask(t, db, unrequested.ID)
	if after.Status != gptdomain.StatusProcessing || after.FrozenReason != "" {
		t.Fatalf("unrequested task must not be advanced, got status=%s frozen=%q", after.Status, after.FrozenReason)
	}
	if !alerts.has("result_unrequested") {
		t.Fatalf("unrequested result must alert, got %v", alerts.kinds)
	}
}

// TestReviewBatchConflictGoesToReview 同 UUID 成败冲突：转人工，不按首条核销。
func TestReviewBatchConflictGoesToReview(t *testing.T) {
	db := setupPollDB(t)
	task := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-A")

	// 冲突包顺序相反两种排列，结果必须一致（与到达顺序无关）。
	orders := [][]gptcontract.Result{
		{
			{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusFailed, FailureReason: "boom"},
			{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusPendingVerification},
		},
		{
			{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusPendingVerification},
			{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusFailed, FailureReason: "boom"},
		},
	}
	for i, results := range orders {
		if i > 0 {
			db = setupPollDB(t)
			task = seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-A")
		}
		svc, _ := newBatchPollService(t, db, nil)
		expected := []gptcontract.QueryExpectation{{
			UUID: "uuid-A", TaskID: task.ID, Version: task.Version, AttemptNo: task.AttemptNo,
		}}
		if err := svc.ApplyResults(context.Background(), expected, results); err != nil {
			t.Fatalf("order %d: apply results failed: %v", i, err)
		}
		after := reloadPollTask(t, db, task.ID)
		if after.Status != gptdomain.StatusManualReview || after.FrozenReason != "result_conflict" {
			t.Fatalf("order %d: conflict must freeze for review, got status=%s frozen=%q", i, after.Status, after.FrozenReason)
		}
	}
}

// TestReviewBatchConflictErasesBoundSession 批量冲突转人工与单笔冲突走同一擦除口径：
// CAS 命中后兜底擦除绑定会话（manual_review），不保留残留凭据。
func TestReviewBatchConflictErasesBoundSession(t *testing.T) {
	db := setupPollDB(t)
	parentID := uint(7701)
	task := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-A")
	if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
		Update("parent_order_id", parentID).Error; err != nil {
		t.Fatalf("bind parent order: %v", err)
	}
	session := seedPollSession(t, db, parentID, "payload-ciphertext-9")

	svc, _ := newBatchPollService(t, db, nil)
	expected := []gptcontract.QueryExpectation{{
		UUID: "uuid-A", TaskID: task.ID, Version: task.Version, AttemptNo: task.AttemptNo,
	}}
	results := []gptcontract.Result{
		{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusFailed, FailureReason: "boom"},
		{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusPendingVerification},
	}
	if err := svc.ApplyResults(context.Background(), expected, results); err != nil {
		t.Fatalf("apply results failed: %v", err)
	}

	after := reloadPollTask(t, db, task.ID)
	if after.Status != gptdomain.StatusManualReview || after.FrozenReason != "result_conflict" {
		t.Fatalf("conflict must freeze for review, got status=%s frozen=%q", after.Status, after.FrozenReason)
	}
	var stored gptdomain.Session
	if err := db.First(&stored, session.ID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if stored.PayloadCiphertext != "" {
		t.Fatal("batch conflict must clear bound session ciphertext")
	}
	if stored.State != gptdomain.SessionErased || stored.EraseReason != gptdomain.EraseReasonManualReview {
		t.Fatalf("session = %s/%q, want erased/manual_review", stored.State, stored.EraseReason)
	}
}

// TestReviewBatchIdenticalDuplicatesAccepted 完全重复的结果去重后正常推进。
func TestReviewBatchIdenticalDuplicatesAccepted(t *testing.T) {
	db := setupPollDB(t)
	task := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-A")
	dup := gptcontract.Result{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusFailed, FailureReason: "boom"}

	svc, _ := newBatchPollService(t, db, nil)
	expected := []gptcontract.QueryExpectation{{
		UUID: "uuid-A", TaskID: task.ID, Version: task.Version, AttemptNo: task.AttemptNo,
	}}
	if err := svc.ApplyResults(context.Background(), expected, []gptcontract.Result{dup, dup}); err != nil {
		t.Fatalf("apply results failed: %v", err)
	}
	after := reloadPollTask(t, db, task.ID)
	if after.Status != gptdomain.StatusManualReview || !strings.HasPrefix(after.FrozenReason, "upstream_failed:unclassified:") {
		t.Fatalf("identical duplicates must dispatch once, got status=%s frozen=%q", after.Status, after.FrozenReason)
	}
	if strings.Contains(after.FrozenReason, "boom") {
		t.Fatalf("upstream failure text must not be persisted: %q", after.FrozenReason)
	}
}

// TestReviewBatchRejectsStaleAttemptAndMerchant 代次 / 商户与请求侧不一致：不得推进。
func TestReviewBatchRejectsStaleAttemptAndMerchant(t *testing.T) {
	cases := []struct {
		name  string
		build func(task *gptdomain.Task) gptcontract.QueryExpectation
	}{
		{name: "stale_attempt", build: func(task *gptdomain.Task) gptcontract.QueryExpectation {
			return gptcontract.QueryExpectation{UUID: "uuid-A", TaskID: task.ID, Version: task.Version, AttemptNo: task.AttemptNo + 1}
		}},
		{name: "merchant_mismatch", build: func(task *gptdomain.Task) gptcontract.QueryExpectation {
			return gptcontract.QueryExpectation{UUID: "uuid-A", TaskID: task.ID, Version: task.Version, AttemptNo: task.AttemptNo, MerchantID: 9}
		}},
		{name: "uuid_rewritten", build: func(task *gptdomain.Task) gptcontract.QueryExpectation {
			return gptcontract.QueryExpectation{UUID: "uuid-A", TaskID: task.ID, Version: task.Version, AttemptNo: task.AttemptNo}
		}},
	}
	for _, tc := range cases {
		db := setupPollDB(t)
		task := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-A")
		svc, alerts := newBatchPollService(t, db, nil)
		expected := []gptcontract.QueryExpectation{tc.build(task)}
		uuid := "uuid-A"
		if tc.name == "uuid_rewritten" {
			// 请求侧 UUID 与任务当前 UUID 不一致（代次内被改写）。
			uuid = "uuid-other"
			expected[0].UUID = uuid
		}
		results := []gptcontract.Result{{UpstreamUUID: uuid, Status: gptcontract.MerchantStatusFailed, FailureReason: "boom"}}
		if err := svc.ApplyResults(context.Background(), expected, results); err != nil {
			t.Fatalf("%s: apply results failed: %v", tc.name, err)
		}
		after := reloadPollTask(t, db, task.ID)
		if after.Status != gptdomain.StatusProcessing {
			t.Fatalf("%s: task must stay processing, got %s", tc.name, after.Status)
		}
		if !alerts.has("result_stale_batch") {
			t.Fatalf("%s: stale batch must alert, got %v", tc.name, alerts.kinds)
		}
	}
}

// TestReviewBatchMissingResultKeepsTask 漏项：任务事实不变（不冻结、不推进）。
func TestReviewBatchMissingResultKeepsTask(t *testing.T) {
	db := setupPollDB(t)
	task := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-A")
	svc, alerts := newBatchPollService(t, db, nil)
	expected := []gptcontract.QueryExpectation{{
		UUID: "uuid-A", TaskID: task.ID, Version: task.Version, AttemptNo: task.AttemptNo,
	}}
	if err := svc.ApplyResults(context.Background(), expected, nil); err != nil {
		t.Fatalf("apply results failed: %v", err)
	}
	after := reloadPollTask(t, db, task.ID)
	if after.Status != gptdomain.StatusProcessing || after.FrozenReason != "" {
		t.Fatalf("missing result must keep task, got status=%s frozen=%q", after.Status, after.FrozenReason)
	}
	if len(alerts.kinds) != 0 {
		t.Fatalf("missing result must not alert, got %v", alerts.kinds)
	}
}

// TestReviewBatchTaskIDBindingRejectsCrossTask 期望里的任务 ID 与本批实际请求不一致
// （响应 UUID 恰好命中另一张单）时，不得推进任何一方。
func TestReviewBatchTaskIDBindingRejectsCrossTask(t *testing.T) {
	db := setupPollDB(t)
	taskA := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-A")
	taskB := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-B")

	svc, alerts := newBatchPollService(t, db, nil)
	// 白名单登记的是 A 的 UUID，但任务 ID 错绑到 B。
	expected := []gptcontract.QueryExpectation{{
		UUID: "uuid-A", TaskID: taskB.ID, Version: taskB.Version, AttemptNo: taskB.AttemptNo,
	}}
	results := []gptcontract.Result{{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusFailed, FailureReason: "boom"}}
	if err := svc.ApplyResults(context.Background(), expected, results); err != nil {
		t.Fatalf("apply results failed: %v", err)
	}
	if after := reloadPollTask(t, db, taskA.ID); after.Status != gptdomain.StatusProcessing {
		t.Fatalf("requested task must not be advanced on a mis-bound batch, got %s", after.Status)
	}
	if after := reloadPollTask(t, db, taskB.ID); after.Status != gptdomain.StatusProcessing {
		t.Fatalf("wrongly bound task must not be advanced, got %s", after.Status)
	}
	if !alerts.has("result_stale_batch") {
		t.Fatalf("mis-bound batch must alert, got %v", alerts.kinds)
	}
}

// TestReviewBatchConflictCoversCardAndPlan 同 UUID 两条"都成功"但卡号 / 套餐不同，
// 同样属于结论冲突，不得择一核销。
func TestReviewBatchConflictCoversCardAndPlan(t *testing.T) {
	cases := []struct {
		name  string
		other gptcontract.Result
	}{
		{name: "card_key_differs", other: gptcontract.Result{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusSuccess, PaymentConfirmed: true, CardKey: "PLUS-CDK-2", OrderType: "plus", PlanType: "plus", Email: "a@b.com"}},
		{name: "plan_type_differs", other: gptcontract.Result{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusSuccess, PaymentConfirmed: true, CardKey: "PLUS-CDK-1", OrderType: "plus", PlanType: "pro", Email: "a@b.com"}},
		{name: "email_differs", other: gptcontract.Result{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusSuccess, PaymentConfirmed: true, CardKey: "PLUS-CDK-1", OrderType: "plus", PlanType: "plus", Email: "c@d.com"}},
	}
	base := gptcontract.Result{UpstreamUUID: "uuid-A", Status: gptcontract.MerchantStatusSuccess, PaymentConfirmed: true, CardKey: "PLUS-CDK-1", OrderType: "plus", PlanType: "plus", Email: "a@b.com"}
	for _, tc := range cases {
		db := setupPollDB(t)
		task := seedBatchTask(t, db, gptdomain.StatusProcessing, "uuid-A")
		svc, _ := newBatchPollService(t, db, nil)
		expected := []gptcontract.QueryExpectation{{
			UUID: "uuid-A", TaskID: task.ID, Version: task.Version, AttemptNo: task.AttemptNo,
		}}
		if err := svc.ApplyResults(context.Background(), expected, []gptcontract.Result{base, tc.other}); err != nil {
			t.Fatalf("%s: apply results failed: %v", tc.name, err)
		}
		after := reloadPollTask(t, db, task.ID)
		if after.Status != gptdomain.StatusManualReview || after.FrozenReason != "result_conflict" {
			t.Fatalf("%s: divergent success payload must go to review, got status=%s frozen=%q", tc.name, after.Status, after.FrozenReason)
		}
	}
}

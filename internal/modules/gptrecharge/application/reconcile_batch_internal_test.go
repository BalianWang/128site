package application

// 缺陷 21 编排侧验收：合并查询必须把"请求侧白名单"交给结果分流，
// 响应里不属于本批的 UUID 不得通过补查被推进。

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// fakeBatchPoller 记录编排层交给结果分流的白名单。
type fakeBatchPoller struct {
	expected []gptcontract.QueryExpectation
	results  [][]gptcontract.Result
}

func (f *fakeBatchPoller) Poll(context.Context, uint, uint64) error { return nil }

func (f *fakeBatchPoller) ApplyResults(_ context.Context, expected []gptcontract.QueryExpectation, results []gptcontract.Result) error {
	f.expected = append(f.expected, expected...)
	f.results = append(f.results, results)
	return nil
}

// fakeBatchMerchant 返回固定查询结果，并记录实际发出的 UUID 列表。
type fakeBatchMerchant struct {
	results []gptcontract.Result
	queried []string
	err     error
}

func (f *fakeBatchMerchant) VerifyGrant(context.Context, string) (gptcontract.Grant, error) {
	return gptcontract.Grant{}, gptcontract.ErrMerchantGrantNotConfigured
}

func (f *fakeBatchMerchant) Create(context.Context, gptcontract.CreateInput) (gptcontract.Accepted, error) {
	return gptcontract.Accepted{}, nil
}

func (f *fakeBatchMerchant) Query(_ context.Context, ids []string) ([]gptcontract.Result, error) {
	f.queried = append(f.queried, ids...)
	if f.err != nil {
		return nil, f.err
	}
	return f.results, nil
}

// batchQueryStore 只实现 queryChunk 需要的落地方法；其余方法由 nil 接口兜底，
// 一旦被调用即 panic，保证用例只覆盖白名单构造这一段。
type batchQueryStore struct {
	gptcontract.Store
	scheduled []uint
}

func (f *batchQueryStore) ScheduleNextAction(id uint, _ uint64, _, _ time.Time) (bool, error) {
	f.scheduled = append(f.scheduled, id)
	return true, nil
}

// fakeReconcileAlerts 记录编排层告警。
type fakeReconcileAlerts struct {
	kinds   []string
	details []string
}

func (f *fakeReconcileAlerts) AlertRecharge(kind string, _ uint, _ int, detail string) {
	f.kinds = append(f.kinds, kind)
	f.details = append(f.details, detail)
}

// fakeBatchCoordinator 额度恒可用。
type fakeBatchCoordinator struct{}

func (fakeBatchCoordinator) EnqueueSubmit(uint, int, time.Duration) error { return nil }
func (fakeBatchCoordinator) EnqueueQuery(uint, int, time.Duration) error  { return nil }
func (fakeBatchCoordinator) EnqueueReconcile() error                      { return nil }
func (fakeBatchCoordinator) SubmissionAllowed() bool                      { return true }
func (fakeBatchCoordinator) TakeMerchantSlot(context.Context, string) (bool, error) {
	return true, nil
}
func (fakeBatchCoordinator) ReleaseMerchantSlot(context.Context) {}
func (fakeBatchCoordinator) MarkAlive(context.Context) error     { return nil }
func (fakeBatchCoordinator) LastAlive(context.Context) (time.Time, error) {
	return time.Now().UTC(), nil
}
func (fakeBatchCoordinator) QueueEnabled() bool { return true }
func (fakeBatchCoordinator) RateLimiterAvailable(context.Context) (bool, error) {
	return true, nil
}

// TestReviewQueryChunkPassesRequestWhitelist 编排层必须把本批实际请求的
// (UUID, 任务, 版本, 代次, 商户) 交给结果分流，且只为这些 UUID 发查询。
func TestReviewQueryChunkPassesRequestWhitelist(t *testing.T) {
	merchant := &fakeBatchMerchant{results: []gptcontract.Result{
		// 上游多回一条本批没请求的单。
		{UpstreamUUID: "uuid-foreign", Status: gptcontract.MerchantStatusFailed},
	}}
	poller := &fakeBatchPoller{}
	// 直接构造服务：本用例只覆盖 queryChunk 的白名单构造与转交，
	// 额度 / 查询 / 分流三个协作者都用替身，不触库。
	store := &batchQueryStore{}
	svc := &ReconcileService{
		store:       store,
		coordinator: fakeBatchCoordinator{},
		merchant:    merchant,
		poller:      poller,
		alerts:      &fakeReconcileAlerts{},
		now:         utcNow,
		rng:         rand.New(rand.NewSource(1)),
	}

	merchantID := uint(7)
	uuid := "uuid-A"
	task := &gptdomain.Task{
		ID:            42,
		MerchantID:    &merchantID,
		UpstreamUUID:  &uuid,
		Status:        gptdomain.StatusProcessing,
		AttemptNo:     3,
		Version:       9,
		BrowserDigest: "digest-A",
	}
	svc.queryChunk(context.Background(), []*gptdomain.Task{task}, time.Now().UTC())

	if len(merchant.queried) != 1 || merchant.queried[0] != uuid {
		t.Fatalf("query must only request the batch UUIDs, got %v", merchant.queried)
	}
	if len(poller.expected) != 1 {
		t.Fatalf("expected exactly one whitelist entry, got %d", len(poller.expected))
	}
	got := poller.expected[0]
	want := gptcontract.QueryExpectation{UUID: uuid, TaskID: 42, Version: 9, AttemptNo: 3, MerchantID: merchantID}
	if got != want {
		t.Fatalf("whitelist entry mismatch: got %+v want %+v", got, want)
	}
	if len(poller.results) != 1 || len(poller.results[0]) != 1 || poller.results[0][0].UpstreamUUID != "uuid-foreign" {
		t.Fatalf("results must be forwarded verbatim for whitelist filtering, got %+v", poller.results)
	}
}

// TestReviewReconcileAlertDetailIsSanitized 编排层查询失败的告警只能带上游安全描述
// （类别 + 白名单标签 + 数值码 + 关联号），绝不带上游 message 原文（缺陷 28）。
func TestReviewReconcileAlertDetailIsSanitized(t *testing.T) {
	const secret = "PLUS-SECRET-CARDKEY"
	const email = "buyer@example.com"
	merchant := &fakeBatchMerchant{err: fmt.Errorf("%w: upstream echo %s / %s", gptcontract.ErrMerchantRejected, secret, email)}
	alerts := &fakeReconcileAlerts{}
	svc := &ReconcileService{
		store:       &batchQueryStore{},
		coordinator: fakeBatchCoordinator{},
		merchant:    merchant,
		poller:      &fakeBatchPoller{},
		alerts:      alerts,
		now:         utcNow,
		rng:         rand.New(rand.NewSource(1)),
	}

	merchantID := uint(7)
	uuid := "uuid-A"
	task := &gptdomain.Task{
		ID:            43,
		MerchantID:    &merchantID,
		UpstreamUUID:  &uuid,
		Status:        gptdomain.StatusProcessing,
		AttemptNo:     1,
		Version:       2,
		BrowserDigest: "digest-A",
	}
	svc.queryChunk(context.Background(), []*gptdomain.Task{task}, time.Now().UTC())

	if len(alerts.kinds) != 1 || alerts.kinds[0] != "reconcile_query_failed" {
		t.Fatalf("query failure must raise reconcile_query_failed, got %v", alerts.kinds)
	}
	detail := alerts.details[0]
	for _, forbidden := range []string{secret, email, "upstream echo"} {
		if strings.Contains(detail, forbidden) {
			t.Fatalf("alert detail must not echo upstream content %q, got %q", forbidden, detail)
		}
	}
	if !strings.Contains(detail, gptcontract.ErrMerchantRejected.Error()) {
		t.Fatalf("alert detail must keep the safe classification, got %q", detail)
	}
}

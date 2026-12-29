package application

// 缺陷 21 编排侧验收：合并查询必须把"请求侧白名单"交给结果分流，
// 响应里不属于本批的 UUID 不得通过补查被推进。

import (
	"context"
	"errors"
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
	svc.queryChunk(context.Background(), []*gptdomain.Task{task}, time.Now().UTC(), gptcontract.ChannelReal)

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
	svc.queryChunk(context.Background(), []*gptdomain.Task{task}, time.Now().UTC(), gptcontract.ChannelReal)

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

type task10InternalReader struct {
	sku    string
	err    error
	calls  int
	lastID uint
}

func (r *task10InternalReader) GetRechargeOrderSnapshot(orderID uint) (gptcontract.OrderSnapshot, error) {
	r.calls++
	r.lastID = orderID
	if r.err != nil {
		return gptcontract.OrderSnapshot{}, r.err
	}
	return gptcontract.OrderSnapshot{SKUCode: r.sku, BizType: "gpt_recharge"}, nil
}

func task10UintPtr(v uint) *uint { return &v }

func TestMerchantEgressByChannel(t *testing.T) {
	id := uint(88)
	cases := []struct {
		name    string
		channel gptcontract.Channel
		id      *uint
		want    string
	}{
		{"real numeric", gptcontract.ChannelReal, &id, "merchant-88"},
		{"real default", gptcontract.ChannelReal, nil, "merchant-default"},
		{"empty defaults real", "", &id, "merchant-88"},
		{"mock numeric", gptcontract.ChannelMock, &id, "mock-merchant-88"},
		{"mock default", gptcontract.ChannelMock, nil, "mock-merchant-default"},
		{"unknown numeric", gptcontract.ChannelUnknown, &id, "unknown-merchant-88"},
		{"unknown default", gptcontract.ChannelUnknown, nil, "unknown-merchant-default"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := merchantEgress(tc.channel, tc.id); got != tc.want {
				t.Fatalf("merchantEgress(%q, %v)=%q want %q", tc.channel, tc.id, got, tc.want)
			}
		})
	}
}

func TestResolveTaskChannel(t *testing.T) {
	mockUUID := "  " + gptcontract.MockOrderUUIDPrefix + "abcdef123456"
	realUUID := "11111111-1111-4111-8111-000000000001"

	t.Run("mock uuid prefix is definitive without snapshot", func(t *testing.T) {
		// reader 缺失、父单缺失、读取报错都不得推翻保留前缀。
		ch, snap, err := resolveTaskChannel(nil, nil, mockUUID)
		if err != nil {
			t.Fatalf("prefix must short-circuit before reader errors, got %v", err)
		}
		if ch != gptcontract.ChannelMock {
			t.Fatalf("channel=%q want mock", ch)
		}
		if snap.SKUCode != "" {
			t.Fatalf("prefix path must not read snapshot, got %+v", snap)
		}
	})

	t.Run("internal test sku maps to mock", func(t *testing.T) {
		r := &task10InternalReader{sku: " mock001 "}
		ch, snap, err := resolveTaskChannel(r, task10UintPtr(42), realUUID)
		if err != nil {
			t.Fatal(err)
		}
		if ch != gptcontract.ChannelMock {
			t.Fatalf("channel=%q want mock", ch)
		}
		if snap.SKUCode != " mock001 " {
			t.Fatalf("snapshot must be returned for reuse, got %+v", snap)
		}
		if r.calls != 1 || r.lastID != 42 {
			t.Fatalf("reader calls=%d lastID=%d want 1/42", r.calls, r.lastID)
		}
	})

	t.Run("real sku maps to real", func(t *testing.T) {
		r := &task10InternalReader{sku: "PLUS"}
		ch, _, err := resolveTaskChannel(r, task10UintPtr(7), realUUID)
		if err != nil {
			t.Fatal(err)
		}
		if ch != gptcontract.ChannelReal {
			t.Fatalf("channel=%q want real", ch)
		}
	})

	t.Run("nil reader is unknown", func(t *testing.T) {
		ch, _, err := resolveTaskChannel(nil, task10UintPtr(7), realUUID)
		if !errors.Is(err, errChannelSnapshotUnavailable) {
			t.Fatalf("err=%v want errChannelSnapshotUnavailable", err)
		}
		if ch != gptcontract.ChannelUnknown {
			t.Fatalf("channel=%q want unknown", ch)
		}
	})

	t.Run("nil parent is unknown", func(t *testing.T) {
		r := &task10InternalReader{sku: "PLUS"}
		ch, _, err := resolveTaskChannel(r, nil, realUUID)
		if !errors.Is(err, errChannelSnapshotUnavailable) {
			t.Fatalf("err=%v want unavailable sentinel", err)
		}
		if ch != gptcontract.ChannelUnknown {
			t.Fatalf("channel=%q want unknown", ch)
		}
		if r.calls != 0 {
			t.Fatalf("reader must not be called without parent id, calls=%d", r.calls)
		}
	})

	t.Run("snapshot read error is unknown and does not leak raw error", func(t *testing.T) {
		raw := errors.New("dial tcp 10.0.0.1:5432: connect refused")
		r := &task10InternalReader{sku: "PLUS", err: raw}
		ch, _, err := resolveTaskChannel(r, task10UintPtr(9), realUUID)
		if !errors.Is(err, errChannelSnapshotUnavailable) {
			t.Fatalf("err must be normalized to sentinel, got %v", err)
		}
		if errors.Is(err, raw) {
			t.Fatal("raw storage error must not be wrapped into channel resolution error")
		}
		if ch != gptcontract.ChannelUnknown {
			t.Fatalf("channel=%q want unknown", ch)
		}
	})
}

// task10SlotCoordinator 记录每个对账子批的 egress 槽键；其余协调能力复用既有替身。
type task10SlotCoordinator struct {
	fakeBatchCoordinator
	egress []string
}

func (c *task10SlotCoordinator) TakeMerchantSlot(_ context.Context, egress string) (bool, error) {
	c.egress = append(c.egress, egress)
	return true, nil
}

// task10QueryMerchant 按每次 Query 调用分别记录 UUID，并为每个被请求 UUID 回一条结果。
type task10QueryMerchant struct {
	calls [][]string
}

func (m *task10QueryMerchant) Create(context.Context, gptcontract.CreateInput) (gptcontract.Accepted, error) {
	return gptcontract.Accepted{}, nil
}

func (m *task10QueryMerchant) Query(_ context.Context, ids []string) ([]gptcontract.Result, error) {
	m.calls = append(m.calls, append([]string(nil), ids...))
	results := make([]gptcontract.Result, 0, len(ids))
	for _, id := range ids {
		results = append(results, gptcontract.Result{
			UpstreamUUID: id,
			Status:       gptcontract.MerchantStatusSuccess,
		})
	}
	return results, nil
}

type task10VersionResolver struct{ version string }

func (r task10VersionResolver) RechargeMerchantVersion(uint) (string, error) {
	return r.version, nil
}

func task10ReconcileTask(id, parent uint, merchant uint, uuid string) *gptdomain.Task {
	return &gptdomain.Task{
		ID:            id,
		ParentOrderID: &parent,
		MerchantID:    &merchant,
		UpstreamUUID:  &uuid,
		Status:        gptdomain.StatusProcessing,
		AttemptNo:     1,
		Version:       1,
	}
}

// TestReconcileSplitsMixedChannelBatchIntoIndependentSlotsAndCalls：
// 输入 [realUUID, mockUUID, realDuplicateUUID]，商户/版本/到期窗口完全相同。
func TestReconcileSplitsMixedChannelBatchIntoIndependentSlotsAndCalls(t *testing.T) {
	const merchantID = uint(7)
	realUUID := "33333333-3333-4333-8333-000000000003"
	mockUUID := gptcontract.MockOrderUUIDPrefix + "reconcile-mock-0001"

	tasks := []*gptdomain.Task{
		task10ReconcileTask(101, 9001, merchantID, realUUID),
		task10ReconcileTask(102, 9002, merchantID, mockUUID),
		task10ReconcileTask(103, 9003, merchantID, realUUID), // 同 UUID 的重复查询子任务
	}

	reader := &task10InternalReader{sku: "PLUS"}
	merchant := &task10QueryMerchant{}
	poller := &fakeBatchPoller{}
	coordinator := &task10SlotCoordinator{}
	alerts := &fakeReconcileAlerts{}
	svc := &ReconcileService{
		store:       &batchQueryStore{},
		merchant:    merchant,
		poller:      poller,
		coordinator: coordinator,
		versions:    task10VersionResolver{version: "v1"},
		alerts:      alerts,
		reader:      reader,
		now:         func() time.Time { return time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC) },
		rng:         rand.New(rand.NewSource(1)),
	}

	svc.reconcileQueries(context.Background(), tasks, svc.now())

	// 两个通道分组 → 两次独立取槽，且 egress 前缀正确。
	if len(coordinator.egress) != 2 {
		t.Fatalf("want 2 slot acquisitions, got %v", coordinator.egress)
	}
	wantEgress := map[string]bool{"merchant-7": false, "mock-merchant-7": false}
	for _, key := range coordinator.egress {
		if _, ok := wantEgress[key]; !ok {
			t.Fatalf("unexpected egress %q in %v", key, coordinator.egress)
		}
		wantEgress[key] = true
	}
	for key, seen := range wantEgress {
		if !seen {
			t.Fatalf("missing egress %q; all=%v", key, coordinator.egress)
		}
	}

	// 两次独立 Query：mock 调用只含 mock UUID；真实调用含两个真实 UUID（含重复单）。
	if len(merchant.calls) != 2 {
		t.Fatalf("want 2 merchant Query calls, got %d (%v)", len(merchant.calls), merchant.calls)
	}
	var mockCall, realCall []string
	for _, call := range merchant.calls {
		switch {
		case len(call) == 1 && call[0] == mockUUID:
			mockCall = call
		case len(call) == 2:
			realCall = call
		default:
			t.Fatalf("unexpected query batch %v", call)
		}
	}
	if mockCall == nil {
		t.Fatalf("mock-only query batch not found: %v", merchant.calls)
	}
	if realCall == nil {
		t.Fatalf("real batch with duplicate UUID not found: %v", merchant.calls)
	}
	wantReal := map[string]int{realUUID: 2}
	for _, id := range realCall {
		wantReal[id]--
	}
	for id, left := range wantReal {
		if left != 0 {
			t.Fatalf("real batch %v must contain %s twice (remaining=%d)", realCall, id, left)
		}
	}

	// 结果合并：三个任务各有一条白名单与一条上游结果；重复 UUID 对应两个不同 TaskID。
	if len(poller.expected) != 3 {
		t.Fatalf("want 3 QueryExpectation entries, got %d", len(poller.expected))
	}
	expectedByTask := map[uint]string{}
	for _, e := range poller.expected {
		expectedByTask[e.TaskID] = e.UUID
	}
	if expectedByTask[101] != realUUID || expectedByTask[102] != mockUUID || expectedByTask[103] != realUUID {
		t.Fatalf("task→uuid mapping wrong: %#v", expectedByTask)
	}
	var resultUUIDs []string
	for _, chunk := range poller.results {
		for _, r := range chunk {
			resultUUIDs = append(resultUUIDs, r.UpstreamUUID)
		}
	}
	if len(resultUUIDs) != 3 {
		t.Fatalf("want 3 merged results, got %v", resultUUIDs)
	}
	counts := map[string]int{}
	for _, id := range resultUUIDs {
		counts[id]++
	}
	if counts[realUUID] != 2 || counts[mockUUID] != 1 {
		t.Fatalf("merged result counts wrong: %v", counts)
	}

	// Mock 前缀确定性优先：不应读取父单快照（真实任务各读一次，且无缓存）。
	if reader.calls != 2 {
		t.Fatalf("reader calls=%d want 2 (one per non-prefix task, no bulk cache)", reader.calls)
	}
	if len(alerts.kinds) != 0 {
		t.Fatalf("mock prefix must not raise channel unavailable alert, got %v", alerts.kinds)
	}
}

// TestReconcileNilReaderUnknownEgress：未注入 Reader 且 UUID 无 Mock 前缀时，
// 通道为 unknown，使用独立 unknown 槽；只读查询仍执行并上报固定告警。
func TestReconcileNilReaderUnknownEgress(t *testing.T) {
	const merchantID = uint(9)
	uuid := "44444444-4444-4444-8444-000000000004"
	task := task10ReconcileTask(201, 9101, merchantID, uuid)

	coordinator := &task10SlotCoordinator{}
	merchant := &task10QueryMerchant{}
	alerts := &fakeReconcileAlerts{}
	svc := &ReconcileService{
		store:       &batchQueryStore{},
		merchant:    merchant,
		poller:      &fakeBatchPoller{},
		coordinator: coordinator,
		versions:    task10VersionResolver{version: "v1"},
		alerts:      alerts,
		reader:      nil,
		now:         time.Now,
		rng:         rand.New(rand.NewSource(2)),
	}

	svc.reconcileQueries(context.Background(), []*gptdomain.Task{task}, time.Now().UTC())

	if len(coordinator.egress) != 1 || coordinator.egress[0] != "unknown-merchant-9" {
		t.Fatalf("unknown egress=%v want [unknown-merchant-9]", coordinator.egress)
	}
	if len(merchant.calls) != 1 || len(merchant.calls[0]) != 1 || merchant.calls[0][0] != uuid {
		t.Fatalf("unknown channel query should still target the task UUID, got %v", merchant.calls)
	}
	var alerted bool
	for _, kind := range alerts.kinds {
		if kind == alertTaskChannelUnavailable {
			alerted = true
		}
	}
	if !alerted {
		t.Fatalf("expected %s alert for nil reader, got %v", alertTaskChannelUnavailable, alerts.kinds)
	}
}

// TestReconcileMockPrefixDefinitiveDespiteSnapshotError：快照读取报错但 UUID 是
// Mock 前缀时，仍按 mock 分区，且不产生通道不可用告警、不调用读取端口。
func TestReconcileMockPrefixDefinitiveDespiteSnapshotError(t *testing.T) {
	const merchantID = uint(11)
	mockUUID := gptcontract.MockOrderUUIDPrefix + "snapshot-fail-mock"
	task := task10ReconcileTask(301, 9201, merchantID, mockUUID)

	reader := &task10InternalReader{err: errors.New("snapshot db down")}
	coordinator := &task10SlotCoordinator{}
	alerts := &fakeReconcileAlerts{}
	svc := &ReconcileService{
		store:       &batchQueryStore{},
		merchant:    &task10QueryMerchant{},
		poller:      &fakeBatchPoller{},
		coordinator: coordinator,
		versions:    task10VersionResolver{version: "v1"},
		alerts:      alerts,
		reader:      reader,
		now:         time.Now,
		rng:         rand.New(rand.NewSource(3)),
	}

	svc.reconcileQueries(context.Background(), []*gptdomain.Task{task}, time.Now().UTC())

	if reader.calls != 0 {
		t.Fatalf("mock prefix must short-circuit snapshot read, calls=%d", reader.calls)
	}
	if len(coordinator.egress) != 1 || coordinator.egress[0] != "mock-merchant-11" {
		t.Fatalf("mock egress=%v", coordinator.egress)
	}
	for _, kind := range alerts.kinds {
		if kind == alertTaskChannelUnavailable {
			t.Fatalf("prefix-definitive mock must not alert channel unavailable: %v", alerts.kinds)
		}
	}
}

// TestReconcileGroupKeyIncludesChannel：同商户 / 版本 / 窗口的真实与 Mock 分组键
// 首段通道不同；未知通道也参与分区。
func TestReconcileGroupKeyIncludesChannel(t *testing.T) {
	svc := &ReconcileService{}
	id := uint(7)
	task := &gptdomain.Task{MerchantID: &id}
	realKey := svc.groupKey(task, "v1", gptcontract.ChannelReal)
	mockKey := svc.groupKey(task, "v1", gptcontract.ChannelMock)
	unknownKey := svc.groupKey(task, "v1", gptcontract.ChannelUnknown)
	if realKey == mockKey || realKey == unknownKey || mockKey == unknownKey {
		t.Fatalf("channel must be part of group key: %q %q %q", realKey, mockKey, unknownKey)
	}
	if realKey != "real|7|v1|none" {
		t.Fatalf("unexpected real group key %q", realKey)
	}
	if mockKey != "mock|7|v1|none" {
		t.Fatalf("unexpected mock group key %q", mockKey)
	}
}

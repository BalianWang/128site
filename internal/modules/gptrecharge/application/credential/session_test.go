package credential_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	credential "github.com/dujiao-next/internal/modules/gptrecharge/application/credential"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// fakeQueue 是入队端口的内存替身：记录任务 ID 与代次，供断言"CAS 成功后仅入队一次"。
type fakeQueue struct {
	enqueued   []uint
	attemptNo  []int
	enqueueErr error
}

func (f *fakeQueue) EnqueueSubmit(taskID uint, attempt int, _ time.Duration) error {
	f.enqueued = append(f.enqueued, taskID)
	f.attemptNo = append(f.attemptNo, attempt)
	return f.enqueueErr
}

func (f *fakeQueue) EnqueueQuery(_ uint, _ int, _ time.Duration) error { return nil }
func (f *fakeQueue) EnqueueReconcile() error                           { return nil }

// fakeSessionStore 是凭据服务持久化窄端口的内存替身：记录调用次数与写入行，
// 供失败前置校验（落库前拒绝）与归属双条件断言使用。
type fakeSessionStore struct {
	sessions     []*gptdomain.Session
	tasks        map[uint]*gptdomain.Task
	createCalls  int
	bindCalls    int
	eraseCalls   int
	claimCalls   int
	resumeCalls  int
	releaseCalls int
	claimMiss    bool
	resumeMiss   bool
	nextID       uint
}

func (f *fakeSessionStore) CreateSession(session *gptdomain.Session) error {
	f.nextID++
	session.ID = f.nextID
	f.createCalls++
	f.sessions = append(f.sessions, session)
	return nil
}

func (f *fakeSessionStore) GetSessionByRefDigest(refDigest string) (*gptdomain.Session, error) {
	for _, s := range f.sessions {
		if s.RefDigest == refDigest {
			return s, nil
		}
	}
	return nil, nil
}

func (f *fakeSessionStore) GetSessionByOrderID(orderID uint) (*gptdomain.Session, error) {
	for _, s := range f.sessions {
		if s.OrderID != nil && *s.OrderID == orderID {
			return s, nil
		}
	}
	return nil, nil
}

func (f *fakeSessionStore) ListSessionsByOrderIDs(orderIDs []uint) ([]*gptdomain.Session, error) {
	byOrder := make(map[uint]*gptdomain.Session, len(orderIDs))
	for _, s := range f.sessions {
		if s.OrderID != nil {
			byOrder[*s.OrderID] = s
		}
	}
	out := make([]*gptdomain.Session, 0, len(orderIDs))
	for _, id := range orderIDs {
		if s, ok := byOrder[id]; ok {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeSessionStore) BindSessionToOrder(sessionID, orderID uint, now time.Time) (bool, error) {
	for _, s := range f.sessions {
		if s.ID != sessionID {
			continue
		}
		if s.State != gptdomain.SessionAttached || s.OrderID != nil {
			return false, gptcontract.ErrSessionOrderConflict
		}
		s.OrderID = &orderID
		f.bindCalls++
		return true, nil
	}
	return false, gptcontract.ErrSessionOrderConflict
}

func (f *fakeSessionStore) EraseSession(sessionID uint, reason string, now time.Time) (bool, error) {
	for _, s := range f.sessions {
		if s.ID != sessionID {
			continue
		}
		if s.State != gptdomain.SessionAttached && s.State != gptdomain.SessionConsumed && s.State != gptdomain.SessionExpired {
			return false, gptcontract.ErrSessionNotAttachable
		}
		s.PayloadCiphertext = ""
		s.State = gptdomain.SessionErased
		s.ErasedAt = &now
		s.EraseReason = reason
		f.eraseCalls++
		return true, nil
	}
	return false, gptcontract.ErrSessionNotAttachable
}

func (f *fakeSessionStore) GetTaskByParentOrderID(parentOrderID uint) (*gptdomain.Task, error) {
	if f.tasks == nil {
		return nil, nil
	}
	task, ok := f.tasks[parentOrderID]
	if !ok {
		return nil, nil
	}
	return task, nil
}

// Claim 内存 CAS：按版本 + 原状态复核，命中后推进状态与版本。
func (f *fakeSessionStore) Claim(id uint, version uint64, from, to gptdomain.Status, _ time.Time) (bool, error) {
	if f.claimMiss {
		return false, nil
	}
	task, ok := f.tasks[id]
	if !ok || task.Version != version || task.Status != from {
		return false, nil
	}
	task.Status = to
	task.Version = version + 1
	f.claimCalls++
	return true, nil
}

// ResumeExpiredReview 内存 CAS：仅 manual_review 且冻结原因为会话过期类时，
// 清冻结原因回到 awaiting_auth。
func (f *fakeSessionStore) ResumeExpiredReview(id uint, version uint64, _ time.Time) (bool, error) {
	if f.resumeMiss {
		return false, nil
	}
	task, ok := f.tasks[id]
	if !ok || task.Version != version || task.Status != gptdomain.StatusManualReview ||
		task.FrozenReason != gptdomain.FrozenReasonSessionExpired {
		return false, nil
	}
	task.Status = gptdomain.StatusAwaitingAuth
	task.FrozenReason = ""
	task.Version = version + 1
	f.resumeCalls++
	return true, nil
}

// SupersedeSessionForOrder 内存替身：释放旧会话绑单；未擦除的旧行按 superseded 擦除。
func (f *fakeSessionStore) SupersedeSessionForOrder(orderID uint, now time.Time) (bool, error) {
	for _, s := range f.sessions {
		if s.OrderID == nil || *s.OrderID != orderID {
			continue
		}
		if s.State != gptdomain.SessionErased {
			s.PayloadCiphertext = ""
			s.State = gptdomain.SessionErased
			s.ErasedAt = &now
			s.EraseReason = gptdomain.EraseReasonSuperseded
		}
		s.OrderID = nil
		f.releaseCalls++
		return true, nil
	}
	return false, nil
}

func (f *fakeSessionStore) SessionRefDigest(ref string) (string, error) {
	return "digest:" + strings.TrimSpace(ref), nil
}

func (f *fakeSessionStore) SessionEmailIndex(email string) (string, error) {
	return "email:" + strings.ToLower(strings.TrimSpace(email)), nil
}

func (f *fakeSessionStore) byID(id uint) *gptdomain.Session {
	for _, s := range f.sessions {
		if s.ID == id {
			return s
		}
	}
	return nil
}

func newTestService(store credential.SessionStore, now time.Time) *credential.Service {
	return credential.NewService(credential.Options{
		Store:     store,
		AESSecret: "test-aes-secret",
		Now:       func() time.Time { return now },
	})
}

func newTestServiceWithQueue(store credential.SessionStore, queue *fakeQueue, now time.Time) *credential.Service {
	return credential.NewService(credential.Options{
		Store:     store,
		Queue:     queue,
		AESSecret: "test-aes-secret",
		Now:       func() time.Time { return now },
	})
}

// newFakeStore 预置订单 9001、9002 归属当前 actor（tenant 1 / browser owner），
// 其余订单无任务行；待授权态是补交/换号的合法目标。
func newFakeStore() *fakeSessionStore {
	return &fakeSessionStore{tasks: map[uint]*gptdomain.Task{
		9001: {ID: 9001, TenantID: "1", BrowserDigest: "owner", Status: gptdomain.StatusAwaitingAuth},
		9002: {ID: 9002, TenantID: "1", BrowserDigest: "owner", Status: gptdomain.StatusAwaitingAuth},
	}}
}

// leakingSessionRaw 构造一段含受控凭据原文的会话 JSON；断言只检查原文不进
// 响应 / 错误串 / 密文列，JWT 中段只带 exp。
func leakingSessionRaw(t *testing.T, now time.Time) string {
	return `{"user":{"email":"Buyer@Example.com"},"account":{"id":"acct-9"},"accessToken":"` +
		testJWT(t, now.Add(time.Hour)) + `","sessionToken":"sess-secret"}`
}

func TestSubmitStoresOnlyCiphertextAndReturnsRef(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	raw := leakingSessionRaw(t, now)

	res, err := svc.Submit(context.Background(), "1", "b1", raw)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	if len(res.SessionRef) < 43 {
		t.Fatalf("SessionRef 长度 = %d, want >= 43", len(res.SessionRef))
	}
	if res.EmailMasked != "b***@e***.com" {
		t.Fatalf("EmailMasked = %q", res.EmailMasked)
	}
	if res.AccountIDMasked != "acc***" {
		t.Fatalf("AccountIDMasked = %q", res.AccountIDMasked)
	}
	ttl := res.ExpiresAt.Sub(now)
	if ttl < gptdomain.SessionTTL-time.Second || ttl > gptdomain.SessionTTL+time.Second {
		t.Fatalf("TTL = %v, want 30m ±1s", ttl)
	}

	if store.createCalls != 1 {
		t.Fatalf("CreateSession 调用次数 = %d, want 1", store.createCalls)
	}
	row := store.byID(1)
	if row == nil {
		t.Fatal("落库行缺失")
	}
	if row.PayloadCiphertext == "" {
		t.Fatal("密文列为空")
	}
	if strings.Contains(row.PayloadCiphertext, "sess-secret") {
		t.Fatalf("密文列出现会话令牌原文: %s", row.PayloadCiphertext)
	}
	if row.RefDigest == res.SessionRef {
		t.Fatal("明文 ref 不得落库为 RefDigest")
	}
	if row.TenantID != "1" || row.BrowserDigest != "b1" {
		t.Fatalf("归属字段错误: tenant=%q browser=%q", row.TenantID, row.BrowserDigest)
	}
	if row.State != gptdomain.SessionAttached {
		t.Fatalf("state = %q", row.State)
	}
}

func TestSubmitRejectsExpiredTokenBeforeStoring(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	raw := `{"user":{"email":"Buyer@Example.com"},"account":{"id":"acct-9"},"accessToken":"` +
		testJWT(t, now.Add(-time.Hour)) + `","sessionToken":"sess-secret"}`

	_, err := svc.Submit(context.Background(), "1", "b1", raw)
	if !errors.Is(err, gptcontract.ErrSessionAccessTokenExpired) {
		t.Fatalf("err = %v, want ErrSessionAccessTokenExpired", err)
	}
	if store.createCalls != 0 {
		t.Fatalf("过期令牌不得先落库后拒绝：CreateSession 调用次数 = %d", store.createCalls)
	}
}

func TestSubmitRejectsMalformedBeforeStoring(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)

	_, err := svc.Submit(context.Background(), "1", "b1", `{"user":`)
	if !errors.Is(err, gptcontract.ErrSessionMalformed) {
		t.Fatalf("err = %v, want ErrSessionMalformed", err)
	}
	if store.createCalls != 0 {
		t.Fatalf("畸形 JSON 不得落库：CreateSession 调用次数 = %d", store.createCalls)
	}
}

func TestDestroyRequiresSameBrowser(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	// 另一浏览器销毁：取不到别人的会话，返回 ErrSessionNotFound，原行不动。
	err = svc.Destroy(context.Background(), "1", res.SessionRef, "intruder")
	if !errors.Is(err, gptcontract.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
	row := store.byID(1)
	if row.PayloadCiphertext == "" || row.State == gptdomain.SessionErased {
		t.Fatal("跨浏览器销毁不得改动原行")
	}

	// 本人销毁：密文清零、置 erased、写 buyer_destroyed。
	if err := svc.Destroy(context.Background(), "1", res.SessionRef, "owner"); err != nil {
		t.Fatalf("owner destroy: %v", err)
	}
	row = store.byID(1)
	if row.PayloadCiphertext != "" {
		t.Fatal("销毁后密文列未清零")
	}
	if row.State != gptdomain.SessionErased {
		t.Fatalf("state = %q, want erased", row.State)
	}
	if row.EraseReason != gptdomain.EraseReasonBuyerDestroyed {
		t.Fatalf("erase_reason = %q", row.EraseReason)
	}
}

func TestAttachToOrderBindsAttachedUnboundSession(t *testing.T) {
	now := time.Now().UTC()
	store := newFakeStore()
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	if err := svc.AttachToOrder(context.Background(), "1", 9001, res.SessionRef, "owner"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if store.bindCalls != 1 {
		t.Fatalf("BindSessionToOrder 调用次数 = %d", store.bindCalls)
	}
	row := store.byID(1)
	if row.OrderID == nil || *row.OrderID != 9001 {
		t.Fatalf("绑定订单 ID = %v", row.OrderID)
	}
}

func TestAttachToOrderRejectsForeignBrowser(t *testing.T) {
	now := time.Now().UTC()
	store := newFakeStore()
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	err = svc.AttachToOrder(context.Background(), "1", 9001, res.SessionRef, "intruder")
	if !errors.Is(err, gptcontract.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
	if store.bindCalls != 0 {
		t.Fatal("跨浏览器不得绑定")
	}
}

func TestAttachToOrderRejectsAlreadyBoundSession(t *testing.T) {
	now := time.Now().UTC()
	store := newFakeStore()
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if err := svc.AttachToOrder(context.Background(), "1", 9001, res.SessionRef, "owner"); err != nil {
		t.Fatalf("first attach: %v", err)
	}

	err = svc.AttachToOrder(context.Background(), "1", 9002, res.SessionRef, "owner")
	if !errors.Is(err, gptcontract.ErrSessionOrderConflict) {
		t.Fatalf("err = %v, want ErrSessionOrderConflict", err)
	}
}

// S1：目标订单归属其他买家时，持自有有效 Cookie 也不可把会话绑到他人订单，
// 订单行不产生绑定。
func TestAttachToOrderRejectsOrderOwnedByAnotherBuyer(t *testing.T) {
	now := time.Now().UTC()
	store := newFakeStore()
	store.tasks[9003] = &gptdomain.Task{TenantID: "2", BrowserDigest: "other"}
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	err = svc.AttachToOrder(context.Background(), "1", 9003, res.SessionRef, "owner")
	if !errors.Is(err, gptcontract.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
	if store.bindCalls != 0 {
		t.Fatal("跨买家订单不得产生绑定")
	}
	row := store.byID(1)
	if row.OrderID != nil {
		t.Fatal("会话行不得被绑定")
	}
}

// S3：会话已过本地 TTL 不可补交绑定；过期判定在绑定之前，不产生绑定行。
func TestAttachToOrderRejectsExpiredSession(t *testing.T) {
	now := time.Now().UTC()
	store := newFakeStore()
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	row := store.byID(1)
	row.ExpiresAt = now.Add(-time.Minute)

	err = svc.AttachToOrder(context.Background(), "1", 9001, res.SessionRef, "owner")
	if !errors.Is(err, gptcontract.ErrSessionNotAttachable) {
		t.Fatalf("err = %v, want ErrSessionNotAttachable", err)
	}
	if store.bindCalls != 0 {
		t.Fatal("过期会话不得产生绑定")
	}
	if row.OrderID != nil {
		t.Fatal("会话行不得被绑定")
	}
}

func TestLoadForSubmitDecryptsOnlyBoundSession(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	_, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	row := store.byID(1)
	orderID := uint(9001)
	row.OrderID = &orderID

	cred, sessionID, err := svc.LoadForSubmit(context.Background(), orderID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if sessionID != row.ID {
		t.Fatalf("sessionID = %d, want %d", sessionID, row.ID)
	}
	if cred.AccessToken == "" || cred.SessionToken != "sess-secret" {
		t.Fatalf("凭据解密不完整: %+v", cred)
	}
	if cred.Email != "buyer@example.com" || cred.AccountID != "acct-9" {
		t.Fatalf("凭据目标账号错误: %+v", cred)
	}

	// 未绑定的会话不得被提交边界读取。
	if _, _, err := svc.LoadForSubmit(context.Background(), 8888); !errors.Is(err, gptcontract.ErrSessionNotFound) {
		t.Fatalf("missing order load err = %v", err)
	}
}

func TestEraseAfterSubmitIsIdempotent(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	_, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	row := store.byID(1)

	if err := svc.EraseAfterSubmit(context.Background(), row.ID, gptdomain.EraseReasonConsumed); err != nil {
		t.Fatalf("erase: %v", err)
	}
	// 二次擦除（已擦除行）幂等，不报错。
	if err := svc.EraseAfterSubmit(context.Background(), row.ID, gptdomain.EraseReasonConsumed); err != nil {
		t.Fatalf("second erase: %v", err)
	}
	if store.eraseCalls != 1 {
		t.Fatalf("eraseCalls = %d, want 1", store.eraseCalls)
	}
}

func TestSubmitErrorDoesNotLeakCredential(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	raw := `{"user":{"email":"secret@example.com"},"accessToken":"leak-access-token","sessionToken":"leak-session-token"}`
	_, err := svc.Submit(context.Background(), "1", "b1", raw)
	if err == nil {
		t.Fatal("非法输入应返回错误")
	}
	msg := err.Error()
	if strings.Contains(msg, "leak-access-token") || strings.Contains(msg, "leak-session-token") {
		t.Fatalf("错误串泄露凭据原文: %v", msg)
	}
}

// T17：待授权任务补交新会话后，CAS 成功推进到 queued 并仅入队一次。
func TestAttachToOrderRequeriesAwaitingAuthTask(t *testing.T) {
	now := time.Now().UTC()
	store := newFakeStore()
	queue := &fakeQueue{}
	svc := newTestServiceWithQueue(store, queue, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if err := svc.AttachToOrder(context.Background(), "1", 9001, res.SessionRef, "owner"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	task := store.tasks[9001]
	if task.Status != gptdomain.StatusQueued {
		t.Fatalf("status = %q, want queued", task.Status)
	}
	if len(queue.enqueued) != 1 || queue.enqueued[0] != task.ID {
		t.Fatalf("enqueue = %v, want 1x task %d", queue.enqueued, task.ID)
	}
	if queue.attemptNo[0] != task.AttemptNo {
		t.Fatalf("attempt = %d, want %d", queue.attemptNo[0], task.AttemptNo)
	}
	row := store.byID(1)
	if row.OrderID == nil || *row.OrderID != 9001 {
		t.Fatalf("绑定订单 ID = %v", row.OrderID)
	}
}

// T17：会话过期类冻结的人工复核单，补交后经合法边 manual_review → awaiting_auth → queued，
// 冻结原因清空，仅入队一次；结局不明 / 其他可裁决失败一律不得重新推出。
func TestAttachToOrderRecoversFromSessionExpiredManualReview(t *testing.T) {
	now := time.Now().UTC()
	store := newFakeStore()
	store.tasks[9002].Status = gptdomain.StatusManualReview
	store.tasks[9002].FrozenReason = gptdomain.FrozenReasonSessionExpired
	queue := &fakeQueue{}
	svc := newTestServiceWithQueue(store, queue, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if err := svc.AttachToOrder(context.Background(), "1", 9002, res.SessionRef, "owner"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	task := store.tasks[9002]
	if task.Status != gptdomain.StatusQueued {
		t.Fatalf("status = %q, want queued", task.Status)
	}
	if task.FrozenReason != "" {
		t.Fatalf("frozen_reason = %q, want cleared", task.FrozenReason)
	}
	if store.resumeCalls != 1 {
		t.Fatalf("ResumeExpiredReview 调用次数 = %d, want 1", store.resumeCalls)
	}
	if len(queue.enqueued) != 1 || queue.enqueued[0] != task.ID {
		t.Fatalf("enqueue = %v, want 1x task %d", queue.enqueued, task.ID)
	}
}

// T17 防线：queued / submitting / processing / verification / 终态，以及 manual_review 下
// 除会话过期类以外的所有冻结原因（结局不明、卡不可用、业务拒绝、协议错误、冲突、错卡、歧义、
// upstream_failed:*）一律拒绝；拒绝路径不得绑定、不得入队、不得改动任务事实。
// T17-R1/S-I2：并发导致 Claim CAS 未命中时，必须返回 ErrSessionNotAttachable、零入队，
// 任务 status/version/frozen_reason 不变；本次刚绑定的新会话就地让位擦除（密文清零、
// 擦除时间落库、绑单位释放），不留驻留密文与悬挂绑定。
func TestAttachToOrderClaimMissRollsBackNewBindAndSkipsQueue(t *testing.T) {
	now := time.Now().UTC()
	store := newFakeStore()
	store.claimMiss = true
	queue := &fakeQueue{}
	svc := newTestServiceWithQueue(store, queue, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	releaseBefore := store.releaseCalls
	versionBefore := store.tasks[9001].Version
	err = svc.AttachToOrder(context.Background(), "1", 9001, res.SessionRef, "owner")
	if !errors.Is(err, gptcontract.ErrSessionNotAttachable) {
		t.Fatalf("err = %v, want ErrSessionNotAttachable", err)
	}
	if len(queue.enqueued) != 0 {
		t.Fatalf("CAS 未命中不得入队: enqueue=%d", len(queue.enqueued))
	}
	reloaded := store.tasks[9001]
	if reloaded.Status != gptdomain.StatusAwaitingAuth || reloaded.Version != versionBefore || reloaded.FrozenReason != "" {
		t.Fatalf("任务事实被改动: status=%q version=%d reason=%q", reloaded.Status, reloaded.Version, reloaded.FrozenReason)
	}
	if store.bindCalls != 1 || store.releaseCalls != releaseBefore+1 {
		t.Fatalf("绑定/让位计数异常: bind=%d release=%d", store.bindCalls, store.releaseCalls)
	}
	rolled := store.byID(1)
	if rolled == nil {
		t.Fatal("新会话行缺失")
	}
	if rolled.PayloadCiphertext != "" {
		t.Fatal("CAS 未命中后新会话密文必须清零")
	}
	if rolled.ErasedAt == nil {
		t.Fatal("CAS 未命中后必须落 erased_at")
	}
	if rolled.OrderID != nil {
		t.Fatalf("新会话绑单位必须释放: order_id=%v", *rolled.OrderID)
	}
	if rolled.State != gptdomain.SessionErased {
		t.Fatalf("state = %q, want erased", rolled.State)
	}
}

// T17-R1/S-I2：恢复步骤（manual_review → awaiting_auth）CAS 未命中同样回滚新会话、零入队、
// 任务事实不变。
func TestAttachToOrderResumeMissRollsBackNewBindAndSkipsQueue(t *testing.T) {
	now := time.Now().UTC()
	store := newFakeStore()
	store.tasks[9002].Status = gptdomain.StatusManualReview
	store.tasks[9002].FrozenReason = gptdomain.FrozenReasonSessionExpired
	store.resumeMiss = true
	queue := &fakeQueue{}
	svc := newTestServiceWithQueue(store, queue, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	versionBefore := store.tasks[9002].Version
	err = svc.AttachToOrder(context.Background(), "1", 9002, res.SessionRef, "owner")
	if !errors.Is(err, gptcontract.ErrSessionNotAttachable) {
		t.Fatalf("err = %v, want ErrSessionNotAttachable", err)
	}
	if len(queue.enqueued) != 0 {
		t.Fatalf("CAS 未命中不得入队: enqueue=%d", len(queue.enqueued))
	}
	reloaded := store.tasks[9002]
	if reloaded.Status != gptdomain.StatusManualReview || reloaded.Version != versionBefore ||
		reloaded.FrozenReason != gptdomain.FrozenReasonSessionExpired {
		t.Fatalf("任务事实被改动: status=%q version=%d reason=%q", reloaded.Status, reloaded.Version, reloaded.FrozenReason)
	}
	rolled := store.byID(1)
	if rolled == nil || rolled.PayloadCiphertext != "" || rolled.ErasedAt == nil || rolled.OrderID != nil {
		t.Fatalf("新会话必须回滚擦除: state=%q cipher=%q erased_at=%v order_id=%v",
			rolled.State, rolled.PayloadCiphertext, rolled.ErasedAt, rolled.OrderID)
	}
}

func TestAttachToOrderRejectsFrozenTargetTask(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		status gptdomain.Status
		reason string
	}{
		{gptdomain.StatusQueued, ""},
		{gptdomain.StatusSubmitting, ""},
		{gptdomain.StatusProcessing, ""},
		{gptdomain.StatusVerification, ""},
		{gptdomain.StatusRefundPending, ""},
		{gptdomain.StatusPendingPayment, ""},
		{gptdomain.StatusSucceeded, ""},
		{gptdomain.StatusClosed, ""},
		{gptdomain.StatusManualReview, "upstream_unknown"},
		{gptdomain.StatusManualReview, "failure_card_unusable"},
		{gptdomain.StatusManualReview, "failure_business_rejected"},
		{gptdomain.StatusManualReview, "failure_protocol"},
		{gptdomain.StatusManualReview, "result_conflict"},
		{gptdomain.StatusManualReview, "card_key_mismatch"},
		{gptdomain.StatusManualReview, "verification_ambiguous"},
		{gptdomain.StatusManualReview, "upstream_failed:unclassified:abc123"},
		{gptdomain.StatusManualReview, ""},
		{gptdomain.StatusAwaitingAuth, "failure_session_expired"},
		{gptdomain.StatusAwaitingAuth, "upstream_unknown"},
	}
	for _, tc := range cases {
		store := newFakeStore()
		store.tasks[9001].Status = tc.status
		store.tasks[9001].FrozenReason = tc.reason
		queue := &fakeQueue{}
		svc := newTestServiceWithQueue(store, queue, now)
		res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
		if err != nil {
			t.Fatalf("%s/%s: submit: %v", tc.status, tc.reason, err)
		}
		bindBefore := store.bindCalls
		releaseBefore := store.releaseCalls
		versionBefore := store.tasks[9001].Version
		err = svc.AttachToOrder(context.Background(), "1", 9001, res.SessionRef, "owner")
		if !errors.Is(err, gptcontract.ErrSessionNotAttachable) {
			t.Errorf("%s/%s: err = %v, want ErrSessionNotAttachable", tc.status, tc.reason, err)
		}
		if store.bindCalls != bindBefore || len(queue.enqueued) != 0 {
			t.Errorf("%s/%s: 拒绝路径不得绑定/入队（bind=%d enqueue=%d）", tc.status, tc.reason, store.bindCalls, len(queue.enqueued))
		}
		if store.releaseCalls != releaseBefore {
			t.Errorf("%s/%s: 拒绝路径不得让位旧会话（release=%d）", tc.status, tc.reason, store.releaseCalls)
		}
		reloaded := store.tasks[9001]
		if reloaded.Status != tc.status || reloaded.FrozenReason != tc.reason {
			t.Errorf("%s/%s: 任务事实被改动: status=%q reason=%q", tc.status, tc.reason, reloaded.Status, reloaded.FrozenReason)
		}
		if reloaded.Version != versionBefore {
			t.Errorf("%s/%s: 任务版本被推进: version=%d, want %d", tc.status, tc.reason, reloaded.Version, versionBefore)
		}
		rejected := store.byID(1)
		if rejected == nil {
			t.Fatalf("%s/%s: 新会话行缺失", tc.status, tc.reason)
		}
		if rejected.OrderID != nil {
			t.Errorf("%s/%s: 被拒绝的新会话不得悬挂绑单: order_id=%v", tc.status, tc.reason, *rejected.OrderID)
		}
		if rejected.PayloadCiphertext == "" {
			t.Errorf("%s/%s: 拒绝路径不应擦除新会话密文", tc.status, tc.reason)
		}
	}
}

// TestSubmitDefaultClockUsesCurrentTime 默认时钟下 Submit 的 ExpiresAt 必须落在
// "提交时刻 + TTL" 邻域，且紧随其后的 PeekByRef 仍能读到未过期会话。
// 回归背景：默认时钟曾写成 `time.Now().UTC`（漏括号），被冻结在服务构造瞬间；
// 进程存活超过 TTL 后每个新会话一落库就已过期，下单链路全量不可走。
func TestSubmitDefaultClockUsesCurrentTime(t *testing.T) {
	store := &fakeSessionStore{}
	svc := credential.NewService(credential.Options{Store: store, AESSecret: "test-clock-secret"})
	// 拉开构造与提交的时间差：冻结时钟下 ExpiresAt 会正好等于构造时刻 + TTL。
	time.Sleep(60 * time.Millisecond)

	before := time.Now().UTC()
	res, err := svc.Submit(context.Background(), "1", "b1", leakingSessionRaw(t, before))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	after := time.Now().UTC()

	lo := before.Add(gptdomain.SessionTTL - 2*time.Second)
	hi := after.Add(gptdomain.SessionTTL + 2*time.Second)
	if res.ExpiresAt.Before(lo) || res.ExpiresAt.After(hi) {
		t.Fatalf("ExpiresAt = %s, want 落在 [%s, %s]（默认时钟不得停在构造瞬间）",
			res.ExpiresAt, lo, hi)
	}
	if _, err := svc.PeekByRef(context.Background(), "1", "b1", res.SessionRef); err != nil {
		t.Fatalf("刚提交的会话应可读：%v", err)
	}
}

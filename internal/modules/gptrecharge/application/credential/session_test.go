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

// fakeSessionStore 是凭据服务持久化窄端口的内存替身：记录调用次数与写入行，
// 供失败前置校验（落库前拒绝）与归属双条件断言使用。
type fakeSessionStore struct {
	sessions    []*gptdomain.Session
	tasks       map[uint]*gptdomain.Task
	createCalls int
	bindCalls   int
	eraseCalls  int
	nextID      uint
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

// newFakeStore 预置订单 9001、9002 归属当前 actor（tenant 1 / browser owner），
// 其余订单无任务行。
func newFakeStore() *fakeSessionStore {
	return &fakeSessionStore{tasks: map[uint]*gptdomain.Task{
		9001: {TenantID: "1", BrowserDigest: "owner"},
		9002: {TenantID: "1", BrowserDigest: "owner"},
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
	if res.EmailMasked != "b***@example.com" {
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

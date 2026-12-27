package credential_test

import (
	"context"
	"errors"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// PeekByRef 只读解出凭据：不推进状态、不落库；attached 且未过期才返回。
func TestPeekByRefReturnsCredential(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	cred, err := svc.PeekByRef(context.Background(), "1", "owner", res.SessionRef)
	if err != nil {
		t.Fatalf("peek: %v", err)
	}
	if cred.AccessToken == "" || cred.SessionToken != "sess-secret" {
		t.Fatalf("凭据解密不完整: %+v", cred)
	}
	if cred.Email != "buyer@example.com" || cred.AccountID != "acct-9" {
		t.Fatalf("凭据目标错误: %+v", cred)
	}

	// 只读语义：会话仍 attached、未绑单，状态不被推进。
	row := store.byID(1)
	if row.State != gptdomain.SessionAttached || row.OrderID != nil {
		t.Fatalf("peek 推进了会话状态: state=%q order=%v", row.State, row.OrderID)
	}
}

func TestPeekByRefRejectsForeignBrowser(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	if _, err := svc.PeekByRef(context.Background(), "1", "intruder", res.SessionRef); !errors.Is(err, gptcontract.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
}

func TestPeekByRefRejectsExpired(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	store.byID(1).ExpiresAt = now.Add(-time.Minute)

	if _, err := svc.PeekByRef(context.Background(), "1", "owner", res.SessionRef); !errors.Is(err, gptcontract.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
}

func TestPeekByRefRejectsErased(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)
	res, err := svc.Submit(context.Background(), "1", "owner", leakingSessionRaw(t, now))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	store.byID(1).State = gptdomain.SessionErased

	if _, err := svc.PeekByRef(context.Background(), "1", "owner", res.SessionRef); !errors.Is(err, gptcontract.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
}

func TestPeekByRefMissingRef(t *testing.T) {
	now := time.Now().UTC()
	store := &fakeSessionStore{}
	svc := newTestService(store, now)

	if _, err := svc.PeekByRef(context.Background(), "1", "owner", ""); !errors.Is(err, gptcontract.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
}

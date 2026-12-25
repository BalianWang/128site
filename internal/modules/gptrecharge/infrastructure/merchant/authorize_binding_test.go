package merchant_test

// 缺陷 20 验收：挑战与预览严格绑定。
//
//   - 上游不回显 challenge_id（或回显别的挑战）→ 不可比对，拒绝且不绑定；
//   - 重签挑战后，旧挑战的迟到预览与迟到确认都必须被拒；
//   - 挑战摘要绑定订单，别的订单签发的挑战不能拿来预览本单。

import (
	"context"
	"errors"
	"testing"
	"time"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// TestReviewPreviewGrantRequiresChallengeEcho 上游未回显挑战时无法证明授权是针对
// 本次挑战签发的，必须 fail-closed，且不得留下任何绑定。
func TestReviewPreviewGrantRequiresChallengeEcho(t *testing.T) {
	db := setupMerchantDB(t)
	task := seedMerchantTask(t, db, struct {
		contact   string
		digest    string
		status    gptdomain.Status
		parentID  uint
		childID   uint
		accessVer uint64
	}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3201, childID: 4201})

	merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
		"ref-silent": {Ref: "ref-silent", Target: gptcontract.MaskedTarget{Email: "plus@buyer.example", AccountID: "acct-plus"}, ExpiresAt: time.Now().Add(time.Hour)},
		"ref-other":  {Ref: "ref-other", Target: gptcontract.MaskedTarget{Email: "plus@buyer.example", AccountID: "acct-plus"}, ExpiresAt: time.Now().Add(time.Hour), ChallengeID: "ch-from-elsewhere"},
	}}
	svc := newAuthorizeService(db, merch, time.Now().UTC)
	actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}
	challenge, err := svc.StartAuthorization(context.Background(), *task.ParentOrderID, actor)
	if err != nil {
		t.Fatalf("start authorization failed: %v", err)
	}

	for _, ref := range []string{"ref-silent", "ref-other"} {
		if _, err := svc.PreviewGrant(context.Background(), *task.ParentOrderID, actor, challenge.ID, ref); !errors.Is(err, gptcontract.ErrGrantUncomparable) {
			t.Fatalf("%s: err=%v, want ErrGrantUncomparable", ref, err)
		}
	}
	after := loadAuthorizeTask(t, db, task.ID)
	if after.GrantRefCiphertext != "" || after.TargetAccountID != nil || after.TargetEmailCiphertext != "" {
		t.Fatalf("grant without challenge echo must not bind: %+v", after)
	}
}

// TestReviewStaleChallengePreviewAndConfirmRejected 重签挑战后，旧挑战的迟到预览不得
// 写进新挑战上下文，B 也不能用 A 的挑战确认。
func TestReviewStaleChallengePreviewAndConfirmRejected(t *testing.T) {
	db := setupMerchantDB(t)
	task := seedMerchantTask(t, db, struct {
		contact   string
		digest    string
		status    gptdomain.Status
		parentID  uint
		childID   uint
		accessVer uint64
	}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3202, childID: 4202})

	merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
		"ref-ok": {Ref: "ref-ok", Target: gptcontract.MaskedTarget{Email: "plus@buyer.example", AccountID: "acct-plus"}, ExpiresAt: time.Now().Add(time.Hour)},
	}}
	svc := newAuthorizeService(db, merch, time.Now().UTC)
	actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}

	before := loadAuthorizeTask(t, db, task.ID)
	stale, err := svc.StartAuthorization(context.Background(), *task.ParentOrderID, actor)
	if err != nil {
		t.Fatalf("start A failed: %v", err)
	}
	// 重签（B）：新挑战推进挑战版本与摘要。
	fresh, err := svc.StartAuthorization(context.Background(), *task.ParentOrderID, actor)
	if err != nil {
		t.Fatalf("reissue B failed: %v", err)
	}
	if fresh.ID == stale.ID {
		t.Fatal("reissued challenge must not reuse the previous challenge id")
	}
	reissued := loadAuthorizeTask(t, db, task.ID)
	if reissued.ChallengeDigest == nil {
		t.Fatal("reissue must persist a challenge digest")
	}
	// 重签必须推进乐观版本，否则旧版本的迟到写入仍能命中 CAS。
	if reissued.Version < before.Version+2 {
		t.Fatalf("reissue must advance version twice, got %d -> %d", before.Version, reissued.Version)
	}

	// 旧挑战的迟到预览：摘要已过期，必须拒绝且不绑定。
	echoChallenge(merch, stale.ID, "ref-ok")
	if _, err := svc.PreviewGrant(context.Background(), *task.ParentOrderID, actor, stale.ID, "ref-ok"); !errors.Is(err, gptapplication.ErrChallengeInvalid) {
		t.Fatalf("stale preview err=%v, want ErrChallengeInvalid", err)
	}
	if after := loadAuthorizeTask(t, db, task.ID); after.GrantRefCiphertext != "" || after.TargetAccountID != nil {
		t.Fatalf("stale preview must not bind: %+v", after)
	}

	// 用 B 预览通过；A 仍不能确认 B 的授权。
	echoChallenge(merch, fresh.ID, "ref-ok")
	if _, err := svc.PreviewGrant(context.Background(), *task.ParentOrderID, actor, fresh.ID, "ref-ok"); err != nil {
		t.Fatalf("fresh preview failed: %v", err)
	}
	if err := svc.ConfirmGrant(context.Background(), *task.ParentOrderID, actor, stale.ID); !errors.Is(err, gptapplication.ErrChallengeInvalid) {
		t.Fatalf("confirm with stale challenge err=%v, want ErrChallengeInvalid", err)
	}
	if after := loadAuthorizeTask(t, db, task.ID); after.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("rejected confirm must keep awaiting_auth, got %s", after.Status)
	}
	if err := svc.ConfirmGrant(context.Background(), *task.ParentOrderID, actor, fresh.ID); err != nil {
		t.Fatalf("confirm with fresh challenge failed: %v", err)
	}
	if after := loadAuthorizeTask(t, db, task.ID); after.Status != gptdomain.StatusQueued {
		t.Fatalf("status=%s, want queued", after.Status)
	}
}

// TestReviewChallengeDigestIsOrderBound 挑战摘要绑定订单：别的订单签发的挑战不能
// 用来预览本单。
func TestReviewChallengeDigestIsOrderBound(t *testing.T) {
	db := setupMerchantDB(t)
	mine := seedMerchantTask(t, db, struct {
		contact   string
		digest    string
		status    gptdomain.Status
		parentID  uint
		childID   uint
		accessVer uint64
	}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3203, childID: 4203})
	other := seedMerchantTask(t, db, struct {
		contact   string
		digest    string
		status    gptdomain.Status
		parentID  uint
		childID   uint
		accessVer uint64
	}{contact: "buyer@b.com", digest: "digest-B", status: gptdomain.StatusAwaitingAuth, parentID: 3204, childID: 4204})

	merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
		"ref-ok": {Ref: "ref-ok", Target: gptcontract.MaskedTarget{Email: "plus@buyer.example", AccountID: "acct-plus"}, ExpiresAt: time.Now().Add(time.Hour)},
	}}
	svc := newAuthorizeService(db, merch, time.Now().UTC)
	actorMine := gptcontract.Actor{TenantID: mine.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}
	actorOther := gptcontract.Actor{TenantID: other.TenantID, BrowserDigest: "digest-B", AccessVersion: 0}

	foreign, err := svc.StartAuthorization(context.Background(), *other.ParentOrderID, actorOther)
	if err != nil {
		t.Fatalf("start on other order failed: %v", err)
	}
	if _, err := svc.StartAuthorization(context.Background(), *mine.ParentOrderID, actorMine); err != nil {
		t.Fatalf("start on my order failed: %v", err)
	}
	echoChallenge(merch, foreign.ID, "ref-ok")
	if _, err := svc.PreviewGrant(context.Background(), *mine.ParentOrderID, actorMine, foreign.ID, "ref-ok"); !errors.Is(err, gptapplication.ErrChallengeInvalid) {
		t.Fatalf("cross-order challenge err=%v, want ErrChallengeInvalid", err)
	}
	if after := loadAuthorizeTask(t, db, mine.ID); after.GrantRefCiphertext != "" {
		t.Fatalf("cross-order challenge must not bind: %+v", after)
	}
}

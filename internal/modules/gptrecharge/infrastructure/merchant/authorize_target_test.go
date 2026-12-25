package merchant_test

// 缺陷 19 验收（授权侧）：充值目标来自已核验授权，联系方式不参与。
//
//   - 联系方式是手机号 / 与账号邮箱不同 → 预览与确认仍必须成功；
//   - 预览响应必须真脱敏（原文、账号 ID、摘要都不外泄）；
//   - 授权目标缺失或形态不可比对 → ErrGrantUncomparable，不得退回联系方式。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	gptcrypto "github.com/dujiao-next/internal/crypto"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
)

// TestReviewPreviewGrantIgnoresContactChannel 手机号联系方式不得妨碍授权目标预览与确认。
func TestReviewPreviewGrantIgnoresContactChannel(t *testing.T) {
	for _, contact := range []string{"13800138000", "another@mail.example"} {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: contact, digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3101, childID: 4101})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-ok": {
				Ref:       "ref-ok",
				Target:    gptcontract.MaskedTarget{Email: "plus@buyer.example", AccountID: "acct-plus"},
				ExpiresAt: time.Now().Add(time.Hour),
			},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}

		challenge, err := svc.StartAuthorization(context.Background(), *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("contact %q: start authorization failed: %v", contact, err)
		}
		echoChallenge(merch, challenge.ID, "ref-ok")
		masked, err := svc.PreviewGrant(context.Background(), *task.ParentOrderID, actor, challenge.ID, "ref-ok")
		if err != nil {
			t.Fatalf("contact %q: preview failed: %v", contact, err)
		}
		if masked.Email != "p***@buyer.example" {
			t.Fatalf("contact %q: masked email=%q, want p***@buyer.example", contact, masked.Email)
		}
		if strings.Contains(masked.Email, "plus") || masked.AccountID != "a***" || masked.Digest != "" {
			t.Fatalf("contact %q: preview leaks raw target: %+v", contact, masked)
		}
		if err := svc.ConfirmGrant(context.Background(), *task.ParentOrderID, actor, challenge.ID); err != nil {
			t.Fatalf("contact %q: confirm failed: %v", contact, err)
		}

		after := loadAuthorizeTask(t, db, task.ID)
		if after.Status != gptdomain.StatusQueued {
			t.Fatalf("contact %q: status=%s, want queued", contact, after.Status)
		}
		// 授权目标以密文留痕，供提交阶段作为上游 email 使用。
		if after.TargetEmailCiphertext == "" {
			t.Fatalf("contact %q: authorized target email must be persisted encrypted", contact)
		}
		plain, err := gptcrypto.Decrypt(gptcrypto.DeriveKey(testMerchantSecret), after.TargetEmailCiphertext)
		if err != nil {
			t.Fatalf("contact %q: decrypt target failed: %v", contact, err)
		}
		if plain != "plus@buyer.example" {
			t.Fatalf("contact %q: stored target=%q, want plus@buyer.example", contact, plain)
		}
	}
}

// TestReviewPreviewGrantRejectsUnusableTarget 授权目标缺失或不是邮箱形态时不可比对，
// 必须 fail-closed，而不是拿联系方式凑一个目标。
func TestReviewPreviewGrantRejectsUnusableTarget(t *testing.T) {
	cases := []struct {
		name   string
		target gptcontract.MaskedTarget
	}{
		{name: "missing_email", target: gptcontract.MaskedTarget{AccountID: "acct-1"}},
		{name: "email_is_phone", target: gptcontract.MaskedTarget{Email: "13800138000", AccountID: "acct-1"}},
		{name: "email_no_domain", target: gptcontract.MaskedTarget{Email: "buyer@localhost", AccountID: "acct-1"}},
		{name: "missing_account", target: gptcontract.MaskedTarget{Email: "plus@buyer.example"}},
	}
	for _, tc := range cases {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@example.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3102, childID: 4102})
		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-bad": {Ref: "ref-bad", Target: tc.target, ExpiresAt: time.Now().Add(time.Hour)},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}
		challenge, err := svc.StartAuthorization(context.Background(), *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("%s: start failed: %v", tc.name, err)
		}
		echoChallenge(merch, challenge.ID, "ref-bad")
		if _, err := svc.PreviewGrant(context.Background(), *task.ParentOrderID, actor, challenge.ID, "ref-bad"); !errors.Is(err, gptcontract.ErrGrantUncomparable) {
			t.Fatalf("%s: err=%v, want ErrGrantUncomparable", tc.name, err)
		}
		after := loadAuthorizeTask(t, db, task.ID)
		if after.GrantRefCiphertext != "" || after.TargetAccountID != nil || after.TargetEmailCiphertext != "" {
			t.Fatalf("%s: unusable target must not bind: %+v", tc.name, after)
		}
	}
}

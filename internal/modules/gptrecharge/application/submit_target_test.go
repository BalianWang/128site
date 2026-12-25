package application_test

// 缺陷 19 验收（提交侧）：充值目标只能来自已核验授权，不得回退买家联系方式。
//
// 联系信息只用于找回与售后：它可能是手机号，也可能是与账号邮箱不同的地址。
// 一旦把它当作上游 email / 目标摘要，手机号买家或异邮箱买家必然无法充值。

import (
	"context"
	"errors"
	"strings"
	"testing"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"gorm.io/gorm"
)

// seedTargetSubmitTask 种一个已授权任务，并把联系方式与授权目标邮箱改写成指定值。
func seedTargetSubmitTask(t *testing.T, contact, targetEmail string) (*gptdomain.Task, *gorm.DB, *gptapplication.SubmitService, *fakeSubmitMerchant, *fakeSubmitAlerts) {
	t.Helper()
	db := setupSubmitDB(t)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 7101, childID: 8101, grant: true, target: true})

	// 改写联系方式与授权目标邮箱：联系方式用手机号，目标邮箱与它完全不同。
	if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).Updates(map[string]any{
		"contact_ciphertext":      encryptSubmitTargetEmail(t, contact),
		"target_email_ciphertext": encryptSubmitTargetEmail(t, targetEmail),
	}).Error; err != nil {
		t.Fatalf("rewrite contact/target failed: %v", err)
	}

	merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-19", CardKey: "PLUS-cdk-19", OrderType: "card_key", PlanType: "plus"}}
	alerts := &fakeSubmitAlerts{}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true},
		&fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 19, SKUID: 29, CardKey: "PLUS-cdk-19"}}, alerts)
	return task, db, svc, merchant, alerts
}

// TestReviewSubmitTargetComesFromGrant 手机号联系方式 + 与联系方式不同的授权邮箱：
// 上游 email 必须是授权邮箱，绝不能是联系方式。
func TestReviewSubmitTargetComesFromGrant(t *testing.T) {
	task, _, svc, merchant, _ := seedTargetSubmitTask(t, "13800138000", "plus@buyer.example")

	if err := svc.Submit(context.Background(), task.ID, 0); err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	if merchant.calls() != 1 {
		t.Fatalf("merchant calls=%d, want 1", merchant.calls())
	}
	if merchant.lastInput.Email != "plus@buyer.example" {
		t.Fatalf("upstream email=%q, want authorized target plus@buyer.example", merchant.lastInput.Email)
	}
	if strings.Contains(merchant.lastInput.Email, "13800138000") {
		t.Fatalf("contact phone leaked into upstream target: %q", merchant.lastInput.Email)
	}
	if merchant.lastInput.AccountID != "acct-1" {
		t.Fatalf("account id=%q, want acct-1", merchant.lastInput.AccountID)
	}
}

// TestReviewSubmitRequeuesWhenAuthorizedTargetMissing 授权目标缺失时不得用联系方式顶替：
// 受控退回待授权并推进代次，绝不出站建单。
func TestReviewSubmitRequeuesWhenAuthorizedTargetMissing(t *testing.T) {
	task, db, svc, merchant, alerts := seedTargetSubmitTask(t, "buyer@example.com", "plus@buyer.example")

	if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
		Update("target_email_ciphertext", "").Error; err != nil {
		t.Fatalf("clear target email failed: %v", err)
	}

	if err := svc.Submit(context.Background(), task.ID, 0); !errors.Is(err, gptapplication.ErrSubmitInvalid) {
		t.Fatalf("err=%v, want ErrSubmitInvalid", err)
	}
	if merchant.calls() != 0 {
		t.Fatalf("merchant calls=%d, must not submit without authorized target", merchant.calls())
	}
	if kinds := alerts.kinds(); len(kinds) == 0 || kinds[0] != "requeue_authorization" {
		t.Fatalf("alerts=%v, want requeue_authorization", kinds)
	}
	after := reloadSubmitTask(t, db, task.ID)
	if after.Status != gptdomain.StatusAwaitingAuth || after.AttemptNo != 1 {
		t.Fatalf("status=%s attempt=%d, want awaiting_auth/1", after.Status, after.AttemptNo)
	}
}

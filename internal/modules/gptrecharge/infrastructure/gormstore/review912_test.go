package gormstore_test

import (
	"fmt"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gs "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"strings"
	"testing"
	"time"
)

// TestReAuditRefundRequeueRevokesGrant 缺陷 N06 存储层验收：退款解冻退回 awaiting_auth
// 必须连同旧授权一起作废——挑战 / 目标 / 引用 / 期限全清、代次推进，旧挑战在新代次
// 下再也消费不了，买家只能重新预览确认。
func TestReAuditRefundRequeueRevokesGrant(t *testing.T) {
	db := setupReleaseDB(t)
	task := seedChallengeTask(t, db)
	s := gs.New(db, "test")
	now := time.Now().UTC()
	if err := s.IssueChallenge(task.ID, task.Version, "old-challenge", now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := s.BindGrantPreview(task.ID, task.Version+1, "old-challenge", "old-grant", "old-target", "old-account", "old@example.com", now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	reload := func() *gptdomain.Task {
		var got gptdomain.Task
		if err := db.First(&got, task.ID).Error; err != nil {
			t.Fatal(err)
		}
		return &got
	}
	cur := reload()
	if ok, err := s.ClaimRefundTransition(cur, cur.Status, gptdomain.StatusRefundPending, "7", now); err != nil || !ok {
		t.Fatalf("enter refund pending: ok=%v err=%v", ok, err)
	}
	cur = reload()
	attempt := cur.AttemptNo
	if ok, err := s.ClaimRefundTransition(cur, gptdomain.StatusRefundPending, gptdomain.StatusAwaitingAuth, "7", now); err != nil || !ok {
		t.Fatalf("restore awaiting auth: ok=%v err=%v", ok, err)
	}
	after := reload()
	if after.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("status = %s, want awaiting_auth", after.Status)
	}
	if after.GrantRefCiphertext != "" || after.ChallengeDigest != nil || after.ChallengeExpiresAt != nil ||
		after.TargetDigest != nil || after.TargetAccountID != nil || after.TargetEmailCiphertext != "" ||
		after.GrantExpiresAt != nil || after.NextActionAt != nil {
		t.Fatalf("revoked grant survived refund release: %+v", after)
	}
	if after.AttemptNo != attempt+1 {
		t.Fatalf("attempt_no = %d, want %d", after.AttemptNo, attempt+1)
	}
	if ok, err := s.ConsumeChallengeAndQueue(after.ID, after.Version, "old-challenge", "old-target", now); err != nil || ok {
		t.Fatalf("stale challenge consumed after refund release: ok=%v err=%v", ok, err)
	}
}

func TestReAuditDoublePreview(t *testing.T) {
	db := setupChallengeDB(t)
	task := seedChallengeTask(t, db)
	s := gs.New(db, "test")
	now := time.Now().UTC()
	if err := s.IssueChallenge(task.ID, 0, "challenge", now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"A", "B"} {
		err := s.BindGrantPreview(task.ID, 1, "challenge", "grant"+user, "digest"+user, user, "email"+user, now.Add(time.Minute), now)
		if user == "A" && err != nil {
			t.Fatal(err)
		}
		if user == "B" && err == nil {
			t.Error("both stale-version previews accepted")
		}
	}
}
func TestReAuditPostgresBindings(t *testing.T) {
	db, err := gorm.Open(postgres.Open("host=localhost dbname=unused sslmode=disable"), &gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	var query string
	var n int
	if err := db.Callback().Query().After("gorm:query").Register("audit:sql", func(tx *gorm.DB) { query = tx.Statement.SQL.String(); n = len(tx.Statement.Vars) }); err != nil {
		t.Fatal(err)
	}
	if _, err := gs.New(db, "test").ListExpiredQueued(time.Now(), 0, 25); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("no SQL captured")
	}
	for i := 1; i <= n; i++ {
		if !strings.Contains(query, fmt.Sprintf("$%d", i)) {
			t.Fatalf("unused argument %d of %d in %s", i, n, query)
		}
	}
}

func TestReAuditExpiredClaim(t *testing.T) {
	db := setupReleaseDB(t)
	now := time.Now().UTC()
	task := seedQueuedTask(t, db, 701, nil, now.Add(-time.Second))
	ok, err := gs.New(db, "test").ClaimSubmit(task.ID, task.Version, task.AttemptNo, "claim-expired", now.Add(time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("expired queued grant accepted at claim time")
	}
}

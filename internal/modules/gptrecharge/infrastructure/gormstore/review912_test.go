package gormstore_test

import (
	"fmt"
	gs "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"strings"
	"testing"
	"time"
)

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

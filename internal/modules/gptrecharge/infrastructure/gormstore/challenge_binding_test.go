package gormstore_test

// 缺陷 20 存储层验收：挑战的签发与预览绑定必须用摘要 + 版本做 CAS，
// 一旦重签推进版本，旧挑战上的迟到绑定（预览）必须命中 0 行被拒。

import (
	"fmt"
	"testing"
	"time"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupChallengeDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_challenge_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&gptdomain.Task{}); err != nil {
		t.Fatalf("auto migrate challenge schema failed: %v", err)
	}
	return db
}

func seedChallengeTask(t *testing.T, db *gorm.DB) *gptdomain.Task {
	t.Helper()
	now := time.Now().UTC()
	parentID := uint(5101)
	task := &gptdomain.Task{
		TenantID:      "tenant-challenge",
		ParentOrderID: &parentID,
		ChildOrderID:  6101,
		RequestKey:    "req-challenge",
		Status:        gptdomain.StatusAwaitingAuth,
		BrowserDigest: "digest-A",
		AccessVersion: 0,
		AttemptNo:     0,
		Version:       0,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("create task failed: %v", err)
	}
	return task
}

// TestReviewIssueChallengeAdvancesVersion 重签必须推进版本，否则旧挑战的迟到绑定
// 仍能命中版本 CAS。
func TestReviewIssueChallengeAdvancesVersion(t *testing.T) {
	db := setupChallengeDB(t)
	task := seedChallengeTask(t, db)
	store := gptgormstore.New(db, "challenge-secret")
	now := time.Now().UTC()

	if err := store.IssueChallenge(task.ID, 0, "digest-ch-1", now.Add(5*time.Minute), now); err != nil {
		t.Fatalf("first issue failed: %v", err)
	}
	var first gptdomain.Task
	if err := db.First(&first, task.ID).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if first.Version != 1 || first.ChallengeDigest == nil || *first.ChallengeDigest != "digest-ch-1" {
		t.Fatalf("first issue must advance version to 1 with digest, got version=%d digest=%v", first.Version, first.ChallengeDigest)
	}

	if err := store.IssueChallenge(task.ID, first.Version, "digest-ch-2", now.Add(5*time.Minute), now); err != nil {
		t.Fatalf("reissue failed: %v", err)
	}
	var second gptdomain.Task
	if err := db.First(&second, task.ID).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if second.Version != 2 || second.ChallengeDigest == nil || *second.ChallengeDigest != "digest-ch-2" {
		t.Fatalf("reissue must advance version to 2 with new digest, got version=%d digest=%v", second.Version, second.ChallengeDigest)
	}

	// 旧版本号重试签发：CAS 未命中即拒。
	if err := store.IssueChallenge(task.ID, 0, "digest-ch-3", now.Add(5*time.Minute), now); err == nil {
		t.Fatal("issue with stale version must be rejected")
	}
}

// TestReviewBindGrantPreviewRequiresChallengeDigest 预览绑定必须以挑战摘要参与 CAS：
// 摘要不符（重签后旧挑战迟到预览）命中 0 行被拒，不得写进新挑战上下文。
func TestReviewBindGrantPreviewRequiresChallengeDigest(t *testing.T) {
	db := setupChallengeDB(t)
	task := seedChallengeTask(t, db)
	store := gptgormstore.New(db, "challenge-secret")
	now := time.Now().UTC()

	if err := store.IssueChallenge(task.ID, 0, "digest-ch-1", now.Add(5*time.Minute), now); err != nil {
		t.Fatalf("issue failed: %v", err)
	}
	var issued gptdomain.Task
	if err := db.First(&issued, task.ID).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}

	// 其它挑战的摘要：拒绝。
	if err := store.BindGrantPreview(issued.ID, issued.Version, "digest-from-other-challenge",
		"grant-ct", "target-digest", "acct-1", "email-ct", now.Add(time.Hour), now); err == nil {
		t.Fatal("bind with foreign challenge digest must be rejected")
	}
	var afterReject gptdomain.Task
	if err := db.First(&afterReject, task.ID).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if afterReject.GrantRefCiphertext != "" || afterReject.TargetAccountID != nil {
		t.Fatalf("rejected bind must not mutate: %+v", afterReject)
	}

	// 当前挑战摘要：通过。
	if err := store.BindGrantPreview(issued.ID, issued.Version, "digest-ch-1",
		"grant-ct", "target-digest", "acct-1", "email-ct", now.Add(time.Hour), now); err != nil {
		t.Fatalf("bind with current challenge digest failed: %v", err)
	}
	var bound gptdomain.Task
	if err := db.First(&bound, task.ID).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if bound.TargetAccountID == nil || *bound.TargetAccountID != "acct-1" {
		t.Fatalf("expected bound target account, got %+v", bound.TargetAccountID)
	}
}

// TestReviewBindGrantPreviewLocksTargetOnce 守住缺陷 N05：同一挑战内目标只锁定一次。
// 首次预览写目标并推进版本；同目标重复预览幂等；异目标（无论先后顺序）命中 0 行被拒，
// 不得让买家看到 A 的预览却用 B 的目标确认。
func TestReviewBindGrantPreviewLocksTargetOnce(t *testing.T) {
	for _, order := range []struct {
		name      string
		first     string
		second    string
		secondErr bool
	}{
		{name: "a_then_b", first: "digest-A", second: "digest-B", secondErr: true},
		{name: "b_then_a", first: "digest-B", second: "digest-A", secondErr: true},
		{name: "same_target_replay", first: "digest-A", second: "digest-A", secondErr: false},
	} {
		t.Run(order.name, func(t *testing.T) {
			db := setupChallengeDB(t)
			task := seedChallengeTask(t, db)
			store := gptgormstore.New(db, "challenge-secret")
			now := time.Now().UTC()
			if err := store.IssueChallenge(task.ID, 0, "digest-ch-1", now.Add(5*time.Minute), now); err != nil {
				t.Fatalf("issue failed: %v", err)
			}
			var issued gptdomain.Task
			if err := db.First(&issued, task.ID).Error; err != nil {
				t.Fatalf("reload: %v", err)
			}
			if err := store.BindGrantPreview(issued.ID, issued.Version, "digest-ch-1",
				"grant-ct-1", order.first, "acct-1", "email-ct-1", now.Add(time.Hour), now); err != nil {
				t.Fatalf("first preview failed: %v", err)
			}
			var bound gptdomain.Task
			if err := db.First(&bound, task.ID).Error; err != nil {
				t.Fatalf("reload: %v", err)
			}
			if bound.Version != issued.Version+1 {
				t.Fatalf("version=%d, want %d：首次绑定必须推进版本", bound.Version, issued.Version+1)
			}
			if bound.TargetDigest == nil || *bound.TargetDigest != order.first {
				t.Fatalf("target digest=%v, want %q", bound.TargetDigest, order.first)
			}

			// 关键点：第二次预览用库里的最新版本（模拟客户端重读后重试），
			// 只靠版本 CAS 挡不住它，必须由"目标已锁定"条件拒绝异目标。
			err := store.BindGrantPreview(bound.ID, bound.Version, "digest-ch-1",
				"grant-ct-2", order.second, "acct-2", "email-ct-2", now.Add(time.Hour), now)
			if order.secondErr {
				if err == nil {
					t.Fatalf("second preview with different target must be rejected")
				}
				var after gptdomain.Task
				if err := db.First(&after, task.ID).Error; err != nil {
					t.Fatalf("reload: %v", err)
				}
				if after.TargetDigest == nil || *after.TargetDigest != order.first {
					t.Fatalf("target digest=%v, want first target preserved", after.TargetDigest)
				}
				if after.TargetAccountID == nil || *after.TargetAccountID != "acct-1" {
					t.Fatalf("account=%v, want acct-1 preserved", after.TargetAccountID)
				}
				return
			}
			if err != nil {
				t.Fatalf("idempotent replay of same target must pass: %v", err)
			}
		})
	}
}

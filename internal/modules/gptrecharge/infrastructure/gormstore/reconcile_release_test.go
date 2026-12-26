package gormstore_test

// 缺陷 22 存储层验收：过期授权的排队单必须能被原子回收（回到 awaiting_auth、推进
// 版本与代次、清授权与目标），已外发的任务不得被回收；补查证据只留痕不改状态。

import (
	"fmt"
	"testing"
	"time"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupReleaseDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_release_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Event{}); err != nil {
		t.Fatalf("auto migrate release schema failed: %v", err)
	}
	return db
}

// seedQueuedTask 造一条已授权入队但未外发的任务；grantExpires 决定授权是否已过期。
func seedQueuedTask(t *testing.T, db *gorm.DB, childID uint, upstreamUUID *string, grantExpires time.Time) *gptdomain.Task {
	t.Helper()
	now := time.Now().UTC()
	parentID := childID + 1000
	grantRef := "grant-ct"
	targetDigest := "target-digest"
	targetAccount := "acct-1"
	targetEmail := "email-ct"
	challengeDigest := "challenge-digest"
	challengeExpires := now.Add(5 * time.Minute)
	task := &gptdomain.Task{
		TenantID:              "tenant-release",
		ParentOrderID:         &parentID,
		ChildOrderID:          childID,
		RequestKey:            fmt.Sprintf("RK-REL-%d", childID),
		Status:                gptdomain.StatusQueued,
		AttemptNo:             1,
		Version:               3,
		BrowserDigest:         "digest-A",
		UpstreamUUID:          upstreamUUID,
		ChallengeDigest:       &challengeDigest,
		ChallengeExpiresAt:    &challengeExpires,
		TargetDigest:          &targetDigest,
		TargetAccountID:       &targetAccount,
		TargetEmailCiphertext: targetEmail,
		GrantRefCiphertext:    grantRef,
		GrantExpiresAt:        &grantExpires,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed queued task failed: %v", err)
	}
	return task
}

// TestReviewReleaseExpiredQueued 过期授权的排队单被原子回收：回到 awaiting_auth、
// 推进版本与代次、清空挑战 / 授权 / 目标，并留事件。
func TestReviewReleaseExpiredQueued(t *testing.T) {
	db := setupReleaseDB(t)
	store := gptgormstore.New(db, "release-secret")
	now := time.Now().UTC()
	task := seedQueuedTask(t, db, 7001, nil, now.Add(-time.Minute))

	page, err := store.ListExpiredQueued(now, 0, 10)
	if err != nil {
		t.Fatalf("list expired queued failed: %v", err)
	}
	if len(page) != 1 || page[0].ID != task.ID {
		t.Fatalf("expired queued must be listed, got %d rows", len(page))
	}

	released, err := store.ReleaseExpiredQueued(task.ID, task.Version, now)
	if err != nil || !released {
		t.Fatalf("release failed: released=%v err=%v", released, err)
	}

	var after gptdomain.Task
	if err := db.First(&after, task.ID).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	if after.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("status=%s, want awaiting_auth", after.Status)
	}
	if after.Version != task.Version+1 || after.AttemptNo != task.AttemptNo+1 {
		t.Fatalf("release must advance version and attempt, got version=%d attempt=%d", after.Version, after.AttemptNo)
	}
	if after.GrantRefCiphertext != "" || after.GrantExpiresAt != nil || after.TargetAccountID != nil ||
		after.TargetDigest != nil || after.TargetEmailCiphertext != "" ||
		after.ChallengeDigest != nil || after.ChallengeExpiresAt != nil {
		t.Fatalf("release must clear grant/challenge/target, got %+v", after)
	}
	var events int64
	if err := db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", task.ID, "grant_expired_release").Count(&events).Error; err != nil {
		t.Fatalf("count events failed: %v", err)
	}
	if events != 1 {
		t.Fatalf("grant_expired_release event count=%d, want 1", events)
	}

	// 已回收：再次扫描不到，重复回收也不再命中。
	if page, err = store.ListExpiredQueued(now, 0, 10); err != nil {
		t.Fatalf("list after release failed: %v", err)
	}
	if len(page) != 0 {
		t.Fatalf("released task must not be rescanned, got %d", len(page))
	}
	if released, err = store.ReleaseExpiredQueued(task.ID, after.Version, now); err != nil || released {
		t.Fatalf("second release must be a no-op, got released=%v err=%v", released, err)
	}
}

// TestReviewReleaseExpiredQueuedSkipsExported 已外发（有上游 UUID）的任务不得被回收：
// 外发之后只能查原请求，不能靠"授权过期"把它退回 awaiting_auth 重发。
func TestReviewReleaseExpiredQueuedSkipsExported(t *testing.T) {
	db := setupReleaseDB(t)
	store := gptgormstore.New(db, "release-secret")
	now := time.Now().UTC()
	uuid := "UP-EXPORTED"
	task := seedQueuedTask(t, db, 7002, &uuid, now.Add(-time.Minute))

	if page, err := store.ListExpiredQueued(now, 0, 10); err != nil || len(page) != 0 {
		t.Fatalf("exported task must not be listed, got %d rows err=%v", len(page), err)
	}
	released, err := store.ReleaseExpiredQueued(task.ID, task.Version, now)
	if err != nil {
		t.Fatalf("release returned error: %v", err)
	}
	if released {
		t.Fatal("exported task must not be released")
	}
	var after gptdomain.Task
	if err := db.First(&after, task.ID).Error; err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if after.Status != gptdomain.StatusQueued || after.Version != task.Version || after.GrantRefCiphertext == "" {
		t.Fatalf("exported task must stay untouched, got %+v", after)
	}
}

// TestReviewReleaseExpiredQueuedLosesCAS 领取并发 / 版本推进后回收必须放弃（返回 false，
// 任务不变），由并发的那一轮负责。
func TestReviewReleaseExpiredQueuedLosesCAS(t *testing.T) {
	db := setupReleaseDB(t)
	store := gptgormstore.New(db, "release-secret")
	now := time.Now().UTC()
	task := seedQueuedTask(t, db, 7003, nil, now.Add(-time.Minute))

	released, err := store.ReleaseExpiredQueued(task.ID, task.Version+1, now)
	if err != nil {
		t.Fatalf("release returned error: %v", err)
	}
	if released {
		t.Fatal("stale version must not release")
	}
	var after gptdomain.Task
	if err := db.First(&after, task.ID).Error; err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if after.Status != gptdomain.StatusQueued || after.GrantRefCiphertext == "" {
		t.Fatalf("stale version must not mutate task, got %+v", after)
	}
}

// TestReviewRecordRequeryEvidenceLeavesTask 补查证据只追加事件，不改状态 / 版本 / 代次。
func TestReviewRecordRequeryEvidenceLeavesTask(t *testing.T) {
	db := setupReleaseDB(t)
	store := gptgormstore.New(db, "release-secret")
	now := time.Now().UTC()
	uuid := "UP-1"
	task := seedQueuedTask(t, db, 7004, &uuid, now.Add(time.Hour))

	if err := store.RecordRequeryEvidence(task.ID, task.AttemptNo, "manual_requery:success:deliverable", now); err != nil {
		t.Fatalf("record evidence failed: %v", err)
	}
	var after gptdomain.Task
	if err := db.First(&after, task.ID).Error; err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if after.Status != task.Status || after.Version != task.Version || after.AttemptNo != task.AttemptNo ||
		after.GrantRefCiphertext != task.GrantRefCiphertext {
		t.Fatalf("requery evidence must not mutate task, got %+v", after)
	}
	var event gptdomain.Event
	if err := db.Where("task_id = ? AND event = ?", task.ID, "manual_requery").First(&event).Error; err != nil {
		t.Fatalf("requery evidence event missing: %v", err)
	}
	if event.EvidenceRef != "manual_requery:success:deliverable" || event.Operator != "admin" {
		t.Fatalf("unexpected evidence event: %+v", event)
	}

	// 同一任务同代次、同一秒内连续两次补查是两次独立人工动作：两次都必须留证据，
	// 不得因去重键撞唯一索引把第二条丢成错误（复审 N1）。
	sameSecond := now.Truncate(time.Second)
	for i := 0; i < 2; i++ {
		if err := store.RecordRequeryEvidence(task.ID, task.AttemptNo, "manual_requery:missing", sameSecond); err != nil {
			t.Fatalf("consecutive evidence #%d failed: %v", i+1, err)
		}
	}
	var missing int64
	if err := db.Model(&gptdomain.Event{}).
		Where("task_id = ? AND event = ? AND evidence_ref = ?", task.ID, "manual_requery", "manual_requery:missing").
		Count(&missing).Error; err != nil {
		t.Fatalf("count evidence failed: %v", err)
	}
	if missing != 2 {
		t.Fatalf("same-second requeries lost evidence: got %d rows, want 2", missing)
	}
}

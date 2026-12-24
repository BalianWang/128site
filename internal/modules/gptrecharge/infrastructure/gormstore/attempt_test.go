package gormstore_test

import (
	"fmt"
	"testing"
	"time"

	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

const attemptTestSecret = "test-attempt-secret-with-32-bytes-0123456789ab"

func setupAttemptDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_attempt_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

func seedAttemptTask(t *testing.T, db *gorm.DB, spec struct {
	status       gptdomain.Status
	attemptNo    int
	version      uint64
	frozen       bool
	upstreamUUID string
}) gptdomain.Task {
	t.Helper()
	now := time.Now().UTC()
	task := gptdomain.Task{
		TenantID:      "main.example.test",
		ParentOrderID: ptr(uint(3001)),
		ChildOrderID:  3101,
		RequestKey:    "req-attempt-001",
		Status:        spec.status,
		AttemptNo:     spec.attemptNo,
		Version:       spec.version,
		BrowserDigest: "digest-A",
		Contact:       "buyer@example.com",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if spec.frozen {
		task.FrozenReason = "manual_review"
	}
	if spec.upstreamUUID != "" {
		task.UpstreamUUID = ptr(spec.upstreamUUID)
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	return task
}

func reloadAttemptTask(t *testing.T, db *gorm.DB, id uint) gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	if err := db.First(&task, id).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	return task
}

func TestClaimSubmitCASMatrix(t *testing.T) {
	now := time.Now().UTC()

	t.Run("happy_claim_persists_intent_and_blocks_second_claim", func(t *testing.T) {
		db := setupAttemptDB(t)
		store := gptgormstore.New(db, attemptTestSecret)
		seed := seedAttemptTask(t, db, struct {
			status       gptdomain.Status
			attemptNo    int
			version      uint64
			frozen       bool
			upstreamUUID string
		}{status: gptdomain.StatusQueued, attemptNo: 0, version: 0})

		leaseAt := now.Add(5 * time.Minute)
		ok, err := store.ClaimSubmit(seed.ID, 0, 0, "idem-0-1", leaseAt, now)
		if err != nil || !ok {
			t.Fatalf("happy claim must win, ok=%v err=%v", ok, err)
		}
		reloaded := reloadAttemptTask(t, db, seed.ID)
		if reloaded.Status != gptdomain.StatusSubmitting {
			t.Fatalf("must be submitting, got %s", reloaded.Status)
		}
		if reloaded.Version != 1 {
			t.Fatalf("version must advance to 1, got %d", reloaded.Version)
		}
		if reloaded.IdempotencyKey == nil || *reloaded.IdempotencyKey != "idem-0-1" {
			t.Fatalf("idempotency key must persist, got %+v", reloaded.IdempotencyKey)
		}
		if reloaded.NextActionAt == nil || !reloaded.NextActionAt.Equal(leaseAt) {
			t.Fatalf("lease must persist, got %+v", reloaded.NextActionAt)
		}

		// 已领取（租约持有中）不得被再次领取。
		second, err := store.ClaimSubmit(seed.ID, 1, 0, "idem-0-2", now.Add(time.Minute), now)
		if err != nil || second {
			t.Fatalf("second claim must lose, ok=%v err=%v", second, err)
		}
		reloaded = reloadAttemptTask(t, db, seed.ID)
		if reloaded.Status != gptdomain.StatusSubmitting || reloaded.Version != 1 {
			t.Fatalf("second claim must not rewrite row: %+v", reloaded)
		}
	})

	matrix := []struct {
		name     string
		status   gptdomain.Status
		attempt  int
		version  uint64
		frozen   bool
		uuid     string
		claimVer uint64
		claimAtt int
	}{
		{name: "version_mismatch", status: gptdomain.StatusQueued, attempt: 0, version: 0, claimVer: 2, claimAtt: 0},
		{name: "status_not_queued", status: gptdomain.StatusAwaitingAuth, attempt: 0, version: 0, claimVer: 0, claimAtt: 0},
		{name: "frozen", status: gptdomain.StatusQueued, attempt: 0, version: 0, frozen: true, claimVer: 0, claimAtt: 0},
		{name: "upstream_uuid_bound", status: gptdomain.StatusQueued, attempt: 0, version: 0, uuid: "UP-x", claimVer: 0, claimAtt: 0},
		{name: "attempt_no_mismatch", status: gptdomain.StatusQueued, attempt: 3, version: 0, claimVer: 0, claimAtt: 1},
	}

	t.Run("late_evidence_persists_and_dedupes_regardless_of_freeze_cas", func(t *testing.T) {
		db := setupAttemptDB(t)
		store := gptgormstore.New(db, attemptTestSecret)
		seed := seedAttemptTask(t, db, struct {
			status       gptdomain.Status
			attemptNo    int
			version      uint64
			frozen       bool
			upstreamUUID string
		}{status: gptdomain.StatusProcessing, attemptNo: 2, version: 0, upstreamUUID: "UP-9"})

		frozen, err := store.FreezeLateEvidence(seed.ID, 1, "late_success", "UP-1-old", now)
		if err != nil {
			t.Fatalf("freeze must not error: %v", err)
		}
		if !frozen {
			t.Fatalf("first freeze should succeed")
		}
		reloaded := reloadAttemptTask(t, db, seed.ID)
		if reloaded.UpstreamUUID == nil || *reloaded.UpstreamUUID != "UP-9" {
			t.Fatalf("current UUID must not be overwritten, got %+v", reloaded.UpstreamUUID)
		}
		if reloaded.FrozenReason == "" {
			t.Fatalf("frozen reason must be written")
		}

		var events []gptdomain.Event
		if err := db.Where("task_id = ?", seed.ID).Order("id").Find(&events).Error; err != nil {
			t.Fatalf("query events failed: %v", err)
		}
		if len(events) != 1 || events[0].Event != "late_evidence" || events[0].AttemptNo != 1 {
			t.Fatalf("one redacted late evidence event expected, got %+v", events)
		}
		if events[0].EvidenceRef != "UP-1-old" {
			t.Fatalf("evidence ref persisted, got %q", events[0].EvidenceRef)
		}

		// 重复迟到回执去重：不重复写事件，不报错。
		if _, err := store.FreezeLateEvidence(seed.ID, 1, "late_success", "UP-1-old", now); err != nil {
			t.Fatalf("duplicate must not error: %v", err)
		}
		var count int64
		if err := db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", seed.ID, "late_evidence").Count(&count).Error; err != nil {
			t.Fatalf("count events failed: %v", err)
		}
		if count != 1 {
			t.Fatalf("duplicate late event must be deduped, count=%d", count)
		}
	})

	for _, tc := range matrix {
		t.Run(tc.name, func(t *testing.T) {
			db := setupAttemptDB(t)
			store := gptgormstore.New(db, attemptTestSecret)
			seed := seedAttemptTask(t, db, struct {
				status       gptdomain.Status
				attemptNo    int
				version      uint64
				frozen       bool
				upstreamUUID string
			}{status: tc.status, attemptNo: tc.attempt, version: tc.version, frozen: tc.frozen, upstreamUUID: tc.uuid})

			ok, err := store.ClaimSubmit(seed.ID, tc.claimVer, tc.claimAtt, "idem-matrix", now.Add(time.Minute), now)
			if err != nil {
				t.Fatalf("claim must not error: %v", err)
			}
			if ok {
				t.Fatalf("claim must lose under %s", tc.name)
			}
			reloaded := reloadAttemptTask(t, db, seed.ID)
			if reloaded.Version != tc.version || reloaded.Status != tc.status || reloaded.AttemptNo != tc.attempt {
				t.Fatalf("row must remain unchanged: %+v", reloaded)
			}
			if reloaded.UpstreamUUID == nil && tc.uuid != "" {
				t.Fatalf("uuid must remain bound")
			}
			if reloaded.IdempotencyKey != nil {
				t.Fatalf("idempotency key must not be written")
			}
		})
	}
}

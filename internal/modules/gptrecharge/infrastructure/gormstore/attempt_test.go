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
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}, &gptdomain.Session{}); err != nil {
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
	// queued 任务必然带一条在途授权（引用 + 目标账号 + 有效期）：领取要原子复核这些
	// 字段（缺陷 N08），夹具不设就只能领到一个真实环境里不存在的空授权任务。
	grantExpires := now.Add(10 * time.Minute)
	targetAccount := "acct-1"
	task := gptdomain.Task{
		TenantID:           "main.example.test",
		ParentOrderID:      ptr(uint(3001)),
		ChildOrderID:       3101,
		RequestKey:         "req-attempt-001",
		Status:             spec.status,
		AttemptNo:          spec.attemptNo,
		Version:            spec.version,
		BrowserDigest:      "digest-A",
		Contact:            "buyer@example.com",
		GrantRefCiphertext: "grant-ref",
		GrantExpiresAt:     &grantExpires,
		TargetAccountID:    &targetAccount,
		CreatedAt:          now,
		UpdatedAt:          now,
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

// seedRecoveryTask 造一张可转移的任务：带找回码摘要与（可选）已授权链路。
func seedRecoveryTask(t *testing.T, db *gorm.DB, status gptdomain.Status, attemptNo int, version uint64, codeDigest string, withGrant bool) gptdomain.Task {
	t.Helper()
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	parent, child := uint(4001), uint(4101)
	task := gptdomain.Task{
		TenantID:          "main.example.test",
		ParentOrderID:     &parent,
		ChildOrderID:      child,
		RequestKey:        "req-recovery-001",
		Status:            status,
		AttemptNo:         attemptNo,
		Version:           version,
		BrowserDigest:     "digest-A",
		AccessVersion:     0,
		Contact:           "buyer@example.com",
		RecoveryDigest:    &codeDigest,
		RecoveryExpiresAt: &expires,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if withGrant {
		task.GrantRefCiphertext = "grant-ciphertext"
		task.GrantExpiresAt = &expires
		task.TargetAccountID = ptr("acct-1")
		task.TargetDigest = ptr("target-digest")
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatalf("seed recovery task failed: %v", err)
	}
	return task
}

// TestTransferOnRecoveryRejectsStaleCodeAndAdvancesGeneration 守住缺陷 07：
// ①重发找回码后被覆盖的旧码不得再被消费（事务内比较原码摘要）；
// ②转移要推进版本与提交代次，并把已排队任务退回待授权，旧代次不得再领取。
func TestTransferOnRecoveryRejectsStaleCodeAndAdvancesGeneration(t *testing.T) {
	now := time.Now().UTC()

	t.Run("stale_digest_rejected_without_side_effect", func(t *testing.T) {
		db := setupAttemptDB(t)
		store := gptgormstore.New(db, attemptTestSecret)
		task := seedRecoveryTask(t, db, gptdomain.StatusAwaitingAuth, 1, 0, "digest-current", false)

		ok, err := store.TransferOnRecovery(task.ID, 0, "digest-superseded", "digest-B", now)
		if err != nil {
			t.Fatalf("transfer err=%v", err)
		}
		if ok {
			t.Fatal("superseded code must not be consumed")
		}
		after := reloadAttemptTask(t, db, task.ID)
		if after.BrowserDigest != "digest-A" || after.AccessVersion != 0 || after.Status != gptdomain.StatusAwaitingAuth {
			t.Fatalf("stale attempt must not mutate task: %+v", after)
		}

		ok, err = store.TransferOnRecovery(task.ID, 0, "digest-current", "digest-B", now)
		if err != nil || !ok {
			t.Fatalf("current code must transfer, ok=%v err=%v", ok, err)
		}
		after = reloadAttemptTask(t, db, task.ID)
		if after.BrowserDigest != "digest-B" || after.AccessVersion != 1 {
			t.Fatalf("transfer must move digest and bump access version: %+v", after)
		}
	})

	t.Run("queued_transfer_requeues_and_blocks_old_generation_claim", func(t *testing.T) {
		db := setupAttemptDB(t)
		store := gptgormstore.New(db, attemptTestSecret)
		task := seedRecoveryTask(t, db, gptdomain.StatusQueued, 2, 4, "digest-current", true)
		// 转移必须连目标邮箱密文一起擦除（复审 R02-O1 同类出口）。
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("target_email_ciphertext", "cipher-target").Error; err != nil {
			t.Fatal(err)
		}

		ok, err := store.TransferOnRecovery(task.ID, 0, "digest-current", "digest-B", now)
		if err != nil || !ok {
			t.Fatalf("transfer ok=%v err=%v", ok, err)
		}

		after := reloadAttemptTask(t, db, task.ID)
		if after.Status != gptdomain.StatusAwaitingAuth {
			t.Fatalf("status=%q, want awaiting_auth", after.Status)
		}
		if after.AttemptNo != 3 || after.Version != 5 || after.AccessVersion != 1 {
			t.Fatalf("generation/version must advance: attempt=%d version=%d access=%d",
				after.AttemptNo, after.Version, after.AccessVersion)
		}
		if after.GrantRefCiphertext != "" || after.GrantExpiresAt != nil ||
			after.TargetAccountID != nil || after.TargetDigest != nil ||
			after.TargetEmailCiphertext != "" {
			t.Fatalf("transfer must revoke grant/target: %+v", after)
		}

		// 旧代次（转移前读到的 version=4 / attempt=2）不得再领取。
		claimed, err := store.ClaimSubmit(task.ID, 4, 2, "key-old", now.Add(time.Minute), now)
		if err != nil {
			t.Fatalf("claim err=%v", err)
		}
		if claimed {
			t.Fatal("stale generation must not be claimed after transfer")
		}
	})

	t.Run("concurrent_transfer_only_one_wins", func(t *testing.T) {
		db := setupAttemptDB(t)
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatalf("get sqlDB failed: %v", err)
		}
		sqlDB.SetMaxOpenConns(1)
		store := gptgormstore.New(db, attemptTestSecret)
		task := seedRecoveryTask(t, db, gptdomain.StatusAwaitingAuth, 1, 0, "digest-current", false)

		const workers = 6
		barrier := make(chan struct{})
		results := make(chan bool, workers)
		for i := 0; i < workers; i++ {
			go func() {
				<-barrier
				ok, err := store.TransferOnRecovery(task.ID, 0, "digest-current", "digest-B", now)
				if err != nil {
					results <- false
					return
				}
				results <- ok
			}()
		}
		close(barrier)
		wins := 0
		for i := 0; i < workers; i++ {
			if <-results {
				wins++
			}
		}
		if wins != 1 {
			t.Fatalf("wins=%d, want exactly 1 transfer", wins)
		}
		after := reloadAttemptTask(t, db, task.ID)
		if after.AccessVersion != 1 {
			t.Fatalf("access version=%d, want 1 (single transfer)", after.AccessVersion)
		}
	})
}

// TestTransferOnRecoveryKeepsDispatchedOrders 守住"已外发保留原单核查"：
// 已提交上游（有 upstream_uuid）或处于外发后状态的任务不得被换绑浏览器。
func TestTransferOnRecoveryKeepsDispatchedOrders(t *testing.T) {
	now := time.Now().UTC()

	cases := []struct {
		name   string
		status gptdomain.Status
		uuid   string
	}{
		{name: "submitting_with_uuid", status: gptdomain.StatusSubmitting, uuid: "UP-9"},
		{name: "manual_review_with_uuid", status: gptdomain.StatusManualReview, uuid: "UP-9"},
		{name: "awaiting_auth_with_uuid", status: gptdomain.StatusAwaitingAuth, uuid: "UP-9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupAttemptDB(t)
			store := gptgormstore.New(db, attemptTestSecret)
			task := seedRecoveryTask(t, db, tc.status, 2, 3, "digest-current", true)
			if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
				Update("upstream_uuid", tc.uuid).Error; err != nil {
				t.Fatalf("set upstream uuid failed: %v", err)
			}

			ok, err := store.TransferOnRecovery(task.ID, 0, "digest-current", "digest-B", now)
			if err != nil {
				t.Fatalf("transfer err=%v", err)
			}
			if ok {
				t.Fatal("dispatched order must not be rebound to another browser")
			}
			after := reloadAttemptTask(t, db, task.ID)
			if after.BrowserDigest != "digest-A" || after.AccessVersion != 0 || after.Status != tc.status {
				t.Fatalf("dispatched order must stay untouched: %+v", after)
			}
		})
	}
}

// R02-O1 同类出口：安全换号撤销旧挑战与授权时，也必须擦除授权目标邮箱密文。
func TestRevokeAndAdvanceAttemptClearsTargetEmailCiphertext(t *testing.T) {
	db := setupAttemptDB(t)
	store := gptgormstore.New(db, attemptTestSecret)
	now := time.Now().UTC()
	task := seedRecoveryTask(t, db, gptdomain.StatusQueued, 2, 0, "digest-current", true)
	if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
		Update("target_email_ciphertext", "cipher-target").Error; err != nil {
		t.Fatal(err)
	}

	ok, err := store.RevokeAndAdvanceAttempt(task.ID, task.Version, now)
	if err != nil || !ok {
		t.Fatalf("revoke ok=%v err=%v", ok, err)
	}
	after := reloadAttemptTask(t, db, task.ID)
	if after.Status != gptdomain.StatusAwaitingAuth {
		t.Errorf("status=%s, want awaiting_auth", after.Status)
	}
	if after.TargetEmailCiphertext != "" {
		t.Errorf("target email ciphertext survived revoke: %q", after.TargetEmailCiphertext)
	}
	if after.GrantRefCiphertext != "" || after.GrantExpiresAt != nil || after.TargetAccountID != nil {
		t.Errorf("grant not revoked: %+v", after)
	}
}

// TestReviewS02ReleaseExpiredGrantCASMatrix 缺陷 2 / N08 复审补例（S02-O1/O2/O3）：撤销领取是
// "外发前最后一道闸门"的反向动作，它的条件与清理列必须被独立钉住——版本错位、代次错位、
// 已冻结、已绑定上游 UUID 四种行一律 0 行且不被改写；命中时版本与提交代次前进、在途授权材料
// 与幂等键一并作废、写 requeue_authorization 事件。仓储层任一处放宽或被删列，本用例必红。
func TestReviewS02ReleaseExpiredGrantCASMatrix(t *testing.T) {
	now := time.Now().UTC()
	db := setupAttemptDB(t)
	s := gptgormstore.New(db, attemptTestSecret)
	seq := 0
	prep := func(t *testing.T, version uint64, attemptNo int, frozen bool, uuid string) gptdomain.Task {
		t.Helper()
		seq++
		grantExpires := now.Add(10 * time.Minute)
		nextAction := now.Add(5 * time.Minute)
		target := fmt.Sprintf("acct-%d", seq)
		idem := fmt.Sprintf("idem-%d", seq)
		challenge := fmt.Sprintf("digest-challenge-%d", seq)
		item := gptdomain.Task{
			TenantID:              "main.example.test",
			ChildOrderID:          uint(4000 + seq),
			RequestKey:            fmt.Sprintf("req-s02-%d", seq),
			Status:                gptdomain.StatusSubmitting,
			AttemptNo:             attemptNo,
			Version:               version,
			BrowserDigest:         "digest-A",
			Contact:               "buyer@example.com",
			GrantRefCiphertext:    "grant-ref",
			GrantExpiresAt:        &grantExpires,
			TargetAccountID:       &target,
			TargetEmailCiphertext: "cipher-target",
			IdempotencyKey:        &idem,
			ChallengeDigest:       &challenge,
			NextActionAt:          &nextAction,
			CreatedAt:             now,
			UpdatedAt:             now,
		}
		if frozen {
			item.FrozenReason = "manual_review"
		}
		if uuid != "" {
			item.UpstreamUUID = &uuid
		}
		if err := db.Create(&item).Error; err != nil {
			t.Fatalf("seed submitting task failed: %v", err)
		}
		return item
	}

	t.Run("released", func(t *testing.T) {
		task := prep(t, 1, 0, false, "")
		ok, err := s.ReleaseSubmitForExpiredGrant(task.ID, 1, 0, "grant_expired", now)
		if err != nil || !ok {
			t.Fatalf("release must hit: ok=%v err=%v", ok, err)
		}
		got := reloadAttemptTask(t, db, task.ID)
		if got.Status != gptdomain.StatusAwaitingAuth || got.Version != 2 || got.AttemptNo != 1 {
			t.Fatalf("released task must be awaiting_auth v2 a1: %+v", got)
		}
		if got.GrantExpiresAt != nil || got.GrantRefCiphertext != "" || got.TargetEmailCiphertext != "" ||
			got.ChallengeDigest != nil || got.NextActionAt != nil {
			t.Fatalf("release must clear in-flight authorization material: %+v", got)
		}
		if got.IdempotencyKey != nil && *got.IdempotencyKey != "" {
			t.Fatalf("release must void the claim idempotency key: %q", *got.IdempotencyKey)
		}
		var events int64
		if err := db.Model(&gptdomain.Event{}).
			Where("task_id = ? AND event = ?", task.ID, "requeue_authorization").Count(&events).Error; err != nil {
			t.Fatal(err)
		}
		if events != 1 {
			t.Fatalf("release must record exactly one requeue_authorization event, got %d", events)
		}
	})

	t.Run("stale version", func(t *testing.T) {
		task := prep(t, 1, 0, false, "")
		ok, err := s.ReleaseSubmitForExpiredGrant(task.ID, 0, 0, "grant_expired", now)
		if err != nil || ok {
			t.Fatalf("stale version must not release: ok=%v err=%v", ok, err)
		}
		got := reloadAttemptTask(t, db, task.ID)
		if got.Status != gptdomain.StatusSubmitting || got.Version != 1 || got.AttemptNo != 0 {
			t.Fatalf("stale-version row must be untouched: %+v", got)
		}
		if got.IdempotencyKey == nil || *got.IdempotencyKey == "" || got.GrantExpiresAt == nil {
			t.Fatalf("stale-version row must keep its claim: %+v", got)
		}
	})

	t.Run("stale attempt", func(t *testing.T) {
		task := prep(t, 1, 0, false, "")
		ok, err := s.ReleaseSubmitForExpiredGrant(task.ID, 1, 5, "grant_expired", now)
		if err != nil || ok {
			t.Fatalf("stale attempt must not release: ok=%v err=%v", ok, err)
		}
		if got := reloadAttemptTask(t, db, task.ID); got.Status != gptdomain.StatusSubmitting || got.AttemptNo != 0 {
			t.Fatalf("stale-attempt row must be untouched: %+v", got)
		}
	})

	t.Run("frozen", func(t *testing.T) {
		task := prep(t, 1, 0, true, "")
		ok, err := s.ReleaseSubmitForExpiredGrant(task.ID, 1, 0, "grant_expired", now)
		if err != nil || ok {
			t.Fatalf("frozen task must not be released: ok=%v err=%v", ok, err)
		}
		got := reloadAttemptTask(t, db, task.ID)
		if got.Status != gptdomain.StatusSubmitting || got.FrozenReason == "" {
			t.Fatalf("frozen protection lost: %+v", got)
		}
	})

	t.Run("upstream already bound", func(t *testing.T) {
		task := prep(t, 1, 0, false, "uuid-bound")
		ok, err := s.ReleaseSubmitForExpiredGrant(task.ID, 1, 0, "grant_expired", now)
		if err != nil || ok {
			t.Fatalf("bound task must not be released: ok=%v err=%v", ok, err)
		}
		if got := reloadAttemptTask(t, db, task.ID); got.Status != gptdomain.StatusSubmitting || got.UpstreamUUID == nil {
			t.Fatalf("bound row must be untouched: %+v", got)
		}
	})
}

// TestClaimSubmitAcceptsSessionBoundTask 会话链路任务不带 legacy grant 三字段（引用 / 目标 /
// 有效期），领取 CAS 必须仍能命中（I1：会话路径 queued 任务既领得到，补偿扫描也补得发）。
func TestClaimSubmitAcceptsSessionBoundTask(t *testing.T) {
	now := time.Now().UTC()
	db := setupAttemptDB(t)
	store := gptgormstore.New(db, attemptTestSecret)

	parentID := uint(3301)
	session := gptdomain.Session{
		TenantID:          "main.example.test",
		RefDigest:         "digest-sess-claim",
		BrowserDigest:     "digest-A",
		PayloadCiphertext: "cipher-dummy",
		EmailIndex:        "email-index-claim",
		State:             gptdomain.SessionAttached,
		OrderID:           &parentID,
		ExpiresAt:         now.Add(10 * time.Minute),
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := db.Create(&session).Error; err != nil {
		t.Fatalf("seed session: %v", err)
	}

	task := gptdomain.Task{
		TenantID:      "main.example.test",
		ParentOrderID: &parentID,
		ChildOrderID:  3302,
		RequestKey:    "req-attempt-sess-1",
		Status:        gptdomain.StatusQueued,
		AttemptNo:     0,
		Version:       0,
		BrowserDigest: "digest-A",
		Contact:       "buyer@example.com",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatalf("seed task: %v", err)
	}

	leaseAt := now.Add(5 * time.Minute)
	ok, err := store.ClaimSubmit(task.ID, 0, 0, "idem-sess-1", leaseAt, now)
	if err != nil || !ok {
		t.Fatalf("session-bound queued task must be claimable, ok=%v err=%v", ok, err)
	}
	reloaded := reloadAttemptTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusSubmitting {
		t.Fatalf("status=%s, want submitting", reloaded.Status)
	}
}

func seedResumeTask(t *testing.T, db *gorm.DB, status gptdomain.Status, reason string, version uint64, requestKey string, childOrder uint) gptdomain.Task {
	t.Helper()
	now := time.Now().UTC()
	task := gptdomain.Task{
		TenantID:      "main.example.test",
		ParentOrderID: ptr(uint(3401)),
		ChildOrderID:  childOrder,
		RequestKey:    requestKey,
		Status:        status,
		FrozenReason:  reason,
		Version:       version,
		BrowserDigest: "digest-A",
		Contact:       "buyer@example.com",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatalf("seed task: %v", err)
	}
	return task
}

func TestResumeExpiredReviewClearsFrozenReasonAndAdvancesVersion(t *testing.T) {
	now := time.Now().UTC()
	db := setupAttemptDB(t)
	store := gptgormstore.New(db, attemptTestSecret)

	task := seedResumeTask(t, db, gptdomain.StatusManualReview, gptdomain.FrozenReasonSessionExpired, 2, "req-resume-1", 3402)

	ok, err := store.ResumeExpiredReview(task.ID, 2, now)
	if err != nil || !ok {
		t.Fatalf("resume: ok=%v err=%v", ok, err)
	}
	reloaded := reloadAttemptTask(t, db, task.ID)
	if reloaded.Status != gptdomain.StatusAwaitingAuth {
		t.Fatalf("status=%s, want awaiting_auth", reloaded.Status)
	}
	if reloaded.FrozenReason != "" {
		t.Fatalf("frozen_reason=%q, want cleared", reloaded.FrozenReason)
	}
	if reloaded.Version != 3 {
		t.Fatalf("version=%d, want 3", reloaded.Version)
	}
	var events int64
	db.Model(&gptdomain.Event{}).Where("task_id = ?", task.ID).Count(&events)
	if events != 1 {
		t.Fatalf("events=%d, want 1", events)
	}
}

func TestResumeExpiredReviewRejectsMismatch(t *testing.T) {
	now := time.Now().UTC()
	db := setupAttemptDB(t)
	store := gptgormstore.New(db, attemptTestSecret)

	cases := []struct {
		name   string
		status gptdomain.Status
		reason string
		seedV  uint64
	}{
		{"other frozen reason", gptdomain.StatusManualReview, "upstream_unknown", 0},
		{"stale version", gptdomain.StatusManualReview, gptdomain.FrozenReasonSessionExpired, 1},
		{"wrong status", gptdomain.StatusAwaitingAuth, gptdomain.FrozenReasonSessionExpired, 0},
	}
	for i, tc := range cases {
		task := seedResumeTask(t, db, tc.status, tc.reason, tc.seedV, "req-resume-"+tc.name, 3410+uint(i))
		ok, err := store.ResumeExpiredReview(task.ID, 0, now)
		if err != nil {
			t.Errorf("%s: err=%v", tc.name, err)
			continue
		}
		if ok {
			t.Errorf("%s: should miss CAS", tc.name)
		}
		reloaded := reloadAttemptTask(t, db, task.ID)
		if reloaded.Status != tc.status || reloaded.FrozenReason != tc.reason {
			t.Errorf("%s: task changed: status=%s reason=%q", tc.name, reloaded.Status, reloaded.FrozenReason)
		}
		if reloaded.Version != tc.seedV {
			t.Errorf("%s: version advanced: version=%d, want %d", tc.name, reloaded.Version, tc.seedV)
		}
		var events int64
		db.Model(&gptdomain.Event{}).Where("task_id = ?", task.ID).Count(&events)
		if events != 0 {
			t.Errorf("%s: mismatch must not write event: events=%d", tc.name, events)
		}
	}
}

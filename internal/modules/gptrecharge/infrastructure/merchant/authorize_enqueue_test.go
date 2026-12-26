package merchant_test

// 缺陷 38 验收（授权侧）：确认即投建单。
//
//   - 挑战消费成功后必须立刻投递一次建单任务，代次取当前代次、首次延迟为 0；
//   - 投递失败不得让确认失败：任务已是 queued，分钟级补偿扫描仍会补发；
//   - 挑战只能消费一次，重放不得再产生投递。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"gorm.io/gorm"
)

// recordingAuthorizeQueue 记录授权侧发出的建单投递。
type recordingAuthorizeQueue struct {
	mu        sync.Mutex
	submits   []recordingEnqueue
	queries   []recordingEnqueue
	submitErr error
}

type recordingEnqueue struct {
	TaskID  uint
	Attempt int
	Delay   time.Duration
}

func (q *recordingAuthorizeQueue) EnqueueSubmit(taskID uint, attempt int, delay time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.submits = append(q.submits, recordingEnqueue{TaskID: taskID, Attempt: attempt, Delay: delay})
	return q.submitErr
}

func (q *recordingAuthorizeQueue) EnqueueQuery(taskID uint, attempt int, delay time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.queries = append(q.queries, recordingEnqueue{TaskID: taskID, Attempt: attempt, Delay: delay})
	return nil
}

func (q *recordingAuthorizeQueue) EnqueueReconcile() error { return nil }

func (q *recordingAuthorizeQueue) submitItems() []recordingEnqueue {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]recordingEnqueue(nil), q.submits...)
}

// recordingAuthorizeAlerts 记录授权侧告警。
type recordingAuthorizeAlerts struct {
	mu    sync.Mutex
	kinds []string
}

func (a *recordingAuthorizeAlerts) AlertRecharge(kind string, _ uint, _ int, _ string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, kind)
}

func (a *recordingAuthorizeAlerts) kindsCopy() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.kinds...)
}

func TestReviewConfirmGrantEnqueuesSubmitImmediately(t *testing.T) {
	now := time.Now().UTC()

	// confirm 走完整链路：签发挑战 → 上游回显 → 预览绑定目标 → 确认排队。
	confirm := func(t *testing.T, jobQueue *recordingAuthorizeQueue, alerts *recordingAuthorizeAlerts) (*gorm.DB, *gptdomain.Task, error) {
		t.Helper()
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@example.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3201, childID: 4201})
		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-ok": {
				Ref:       "ref-ok",
				Target:    gptcontract.MaskedTarget{Email: "plus@buyer.example", AccountID: "acct-plus"},
				ExpiresAt: now.Add(time.Hour),
			},
		}}
		var alertSink gptcontract.AlertSink
		if alerts != nil {
			alertSink = alerts
		}
		svc := gptapplication.NewAuthorizeService(gptapplication.AuthorizeOptions{
			Store:    gptgormstore.New(db, testMerchantSecret),
			Merchant: merch,
			Reader:   &fakeSnapshotReader{},
			Queue:    jobQueue,
			Alerts:   alertSink,
			Secret:   testMerchantSecret,
			Now:      func() time.Time { return now },
		})
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(context.Background(), *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		echoChallenge(merch, challenge.ID, "ref-ok")
		if _, err := svc.PreviewGrant(context.Background(), *task.ParentOrderID, actor, challenge.ID, "ref-ok"); err != nil {
			t.Fatalf("preview failed: %v", err)
		}
		if err := svc.ConfirmGrant(context.Background(), *task.ParentOrderID, actor, challenge.ID); err != nil {
			return db, task, err
		}
		// 重放同一挑战：已消费，必须拒绝且不再投递。
		replayErr := svc.ConfirmGrant(context.Background(), *task.ParentOrderID, actor, challenge.ID)
		if !errors.Is(replayErr, gptapplication.ErrChallengeInvalid) {
			t.Fatalf("replayed challenge must be invalid, got %v", replayErr)
		}
		return db, task, nil
	}

	t.Run("confirmed_task_enqueues_one_submit_with_zero_delay", func(t *testing.T) {
		jobQueue := &recordingAuthorizeQueue{}
		db, task, err := confirm(t, jobQueue, nil)
		if err != nil {
			t.Fatalf("confirm failed: %v", err)
		}
		if after := loadAuthorizeTask(t, db, task.ID); after.Status != gptdomain.StatusQueued {
			t.Fatalf("confirmed task must be queued, got %s", after.Status)
		}
		items := jobQueue.submitItems()
		if len(items) != 1 {
			t.Fatalf("confirm must enqueue exactly one submit (replay must not), got %+v", items)
		}
		if items[0].TaskID != task.ID || items[0].Attempt != task.AttemptNo {
			t.Fatalf("submit must target the queued task/generation, got %+v", items[0])
		}
		if items[0].Delay != 0 {
			t.Fatalf("confirm must enqueue submit without delay, got %v", items[0].Delay)
		}
	})

	t.Run("enqueue_failure_keeps_confirmation_and_alerts", func(t *testing.T) {
		jobQueue := &recordingAuthorizeQueue{submitErr: errors.New("redis: connection refused")}
		alerts := &recordingAuthorizeAlerts{}
		db, task, err := confirm(t, jobQueue, alerts)
		if err != nil {
			t.Fatalf("enqueue failure must not fail confirmation, got %v", err)
		}
		// 投递失败只影响时延：任务必须已是 queued，等分钟级扫描补发。
		if after := loadAuthorizeTask(t, db, task.ID); after.Status != gptdomain.StatusQueued {
			t.Fatalf("confirmed task must stay queued regardless of enqueue, got %s", after.Status)
		}
		var sawAlert bool
		for _, kind := range alerts.kindsCopy() {
			if kind == "enqueue_submit_failed" {
				sawAlert = true
			}
		}
		if !sawAlert {
			t.Fatalf("failed submit enqueue must alert, got %v", alerts.kindsCopy())
		}
	})
}

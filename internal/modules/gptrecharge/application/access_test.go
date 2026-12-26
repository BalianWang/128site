package application_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

const testAccessSecret = "test-recharge-access-secret-with-32-bytes-0123456789"

func setupAccessDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_access_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

type fakeSnapshotReader struct {
	mu        sync.Mutex
	snapshots map[uint]gptcontract.OrderSnapshot
	reads     int
}

func (f *fakeSnapshotReader) GetRechargeOrderSnapshot(orderID uint) (gptcontract.OrderSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	snap, ok := f.snapshots[orderID]
	if !ok {
		return gptcontract.OrderSnapshot{}, errors.New("snapshot not found")
	}
	return snap, nil
}

type seedTaskSpec struct {
	tenant        string
	contact       string
	digest        string
	status        gptdomain.Status
	attemptNo     int
	parentID      uint
	childID       uint
	accessVersion uint64
	frozenReason  string
	requestKey    string
}

func seedAccessTask(t *testing.T, db *gorm.DB, spec seedTaskSpec) *gptdomain.Task {
	t.Helper()
	if spec.tenant == "" {
		spec.tenant = "main.example.test"
	}
	if spec.requestKey == "" {
		spec.requestKey = "req-" + fmt.Sprint(spec.childID)
	}
	task := &gptdomain.Task{
		TenantID:      spec.tenant,
		ParentOrderID: &spec.parentID,
		ChildOrderID:  spec.childID,
		RequestKey:    spec.requestKey,
		Status:        spec.status,
		AttemptNo:     spec.attemptNo,
		BrowserDigest: spec.digest,
		AccessVersion: spec.accessVersion,
		FrozenReason:  spec.frozenReason,
		Contact:       spec.contact,
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}
	store := gptgormstore.New(db, testAccessSecret)
	if err := store.CreateTask(task); err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	return task
}

func pid(task *gptdomain.Task) uint { return *task.ParentOrderID }

func newAccessService(db *gorm.DB, reader gptcontract.OrderSnapshotReader) *gptapplication.Service {
	return newAccessServiceAt(db, reader, time.Now().UTC)
}

func newAccessServiceAt(db *gorm.DB, reader gptcontract.OrderSnapshotReader, now func() time.Time) *gptapplication.Service {
	return gptapplication.NewService(gptapplication.Options{
		Store:  gptgormstore.New(db, testAccessSecret),
		Reader: reader,
		Secret: testAccessSecret,
		Now:    now,
	})
}

func TestRechargeRecovery(t *testing.T) {
	t.Run("unpaid_order_allows_code_issue_but_rejects_transfer", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusPendingPayment,
			parentID: 1001,
			childID:  2001,
		})

		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}
		// 付款前可以先保存一次性码：丢浏览器后仍能找回这张未付单去付款（缺陷 24）。
		code, err := svc.IssueRecoveryCode(pid(task), actor)
		if err != nil {
			t.Fatalf("unpaid issue must be allowed so the buyer can save the code, got %v", err)
		}
		if len(code) < 32 {
			t.Fatalf("recovery code must carry at least 128 bits, got %d chars", len(code))
		}
		// 但付款前不能靠这个码换绑浏览器：那等于改写"这笔未付单归谁"。
		if _, err := svc.Recover("buyer@example.com", code, gptcontract.Actor{
			TenantID:      task.TenantID,
			BrowserDigest: "digest-B",
		}); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
			t.Fatalf("unpaid recovery must be rejected, got %v", err)
		}
		// 关单后连签发都不允许。
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("status", string(gptdomain.StatusClosed)).Error; err != nil {
			t.Fatalf("close task failed: %v", err)
		}
		if _, err := svc.IssueRecoveryCode(pid(task), actor); !errors.Is(err, gptapplication.ErrAccessDenied) {
			t.Fatalf("closed order issue must be denied, got %v", err)
		}
	})

	t.Run("recover_via_contact_and_code_from_preconfirmed_target_device", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{
			1002: {OrderNo: "RG-1002", SKUCode: "PLUS", Amount: "100.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"},
		}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1002,
			childID:  2002,
		})

		// 原设备持有有效访问凭据，付款后生成一次性找回码（仅显示一次）。
		actorA := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}
		code, err := svc.IssueRecoveryCode(pid(task), actorA)
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}
		if len(code) < 32 {
			t.Fatalf("recovery code must carry at least 128 bits, got %d chars", len(code))
		}

		// 目标设备丢失 Cookie：仅凭联系方式 + 找回码完成恢复，绑定到目标浏览器。
		orderID, err := svc.Recover("buyer@example.com", code, gptcontract.Actor{
			TenantID:      task.TenantID,
			BrowserDigest: "digest-B",
		})
		if err != nil {
			t.Fatalf("recover failed: %v", err)
		}
		if orderID != pid(task) {
			t.Fatalf("recover returned order %d, want %d", orderID, pid(task))
		}

		// 目标设备随后可读取安全摘要。
		summary, err := svc.ReadOrder(orderID, gptcontract.Actor{
			TenantID:      task.TenantID,
			BrowserDigest: "digest-B",
		})
		if err != nil {
			t.Fatalf("target device read after recover failed: %v", err)
		}
		if summary.OrderNo != "RG-1002" || summary.SKUCode != "PLUS" {
			t.Fatalf("unexpected summary: %+v", summary)
		}
	})

	// 缺陷 25：摘要必须显式给出买家阶段与支付态，且阶段来自任务而不是父单原始状态。
	// 走完整状态链：待付款 → 已付款待授权 → 排队 → 冻结转人工 → 处理中 → 成功 → 退款。
	t.Run("buyer_stage_and_payment_status_follow_the_whole_chain", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{
			1003: {OrderNo: "RG-1003", SKUCode: "PLUS", Amount: "100.00", Currency: "CNY", Status: "pending_payment", BizType: "gpt_recharge"},
		}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusPendingPayment,
			parentID: 1003,
			childID:  2003,
		})
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		step := func(name string, orderStatus string, status gptdomain.Status, frozenReason string, wantStage, wantPayment string) {
			t.Helper()
			reader.mu.Lock()
			snap := reader.snapshots[1003]
			snap.Status = orderStatus
			reader.snapshots[1003] = snap
			reader.mu.Unlock()
			updates := map[string]any{"status": string(status), "frozen_reason": frozenReason}
			if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).Updates(updates).Error; err != nil {
				t.Fatalf("%s: update task failed: %v", name, err)
			}
			summary, err := svc.ReadOrder(1003, actor)
			if err != nil {
				t.Fatalf("%s: read order failed: %v", name, err)
			}
			if summary.Stage != wantStage || summary.PaymentStatus != wantPayment {
				t.Fatalf("%s: stage/payment = %q/%q, want %q/%q", name, summary.Stage, summary.PaymentStatus, wantStage, wantPayment)
			}
		}

		step("unpaid", "pending_payment", gptdomain.StatusPendingPayment, "", "pending_payment", "unpaid")
		// 父单已付款但任务尚未推进：必须显示"待授权"，而不是父单的 paid 落成未知。
		step("paid_but_not_advanced", "paid", gptdomain.StatusPendingPayment, "", "awaiting_auth", "paid")
		// 展示与允许操作一致：已付款后不得再暴露"去支付"（缺陷 25 验收）。
		paidPending, err := svc.ReadOrder(1003, actor)
		if err != nil {
			t.Fatalf("read order after payment failed: %v", err)
		}
		if len(paidPending.AllowedActions) != 2 || paidPending.AllowedActions[0] != "issue_recovery_code" || paidPending.AllowedActions[1] != "recheck" {
			t.Fatalf("paid-but-not-advanced allowed actions = %v, want [issue_recovery_code recheck]", paidPending.AllowedActions)
		}
		step("awaiting_auth", "paid", gptdomain.StatusAwaitingAuth, "", "awaiting_auth", "paid")
		step("queued", "paid", gptdomain.StatusQueued, "", "queued", "paid")
		// 冻结（转人工核查）不能让买家继续看到"排队中"。
		step("frozen_manual_review", "paid", gptdomain.StatusQueued, "upstream_risk", "manual_review", "paid")
		step("processing", "fulfilling", gptdomain.StatusProcessing, "", "processing", "paid")
		step("succeeded", "completed", gptdomain.StatusSucceeded, "", "success", "paid")
		// 退款：任务关单 + 父单退款，买家看到"已退款"而不是"已关闭"。
		step("refunded", "refunded", gptdomain.StatusClosed, "", "refunded", "refunded")
	})

	t.Run("stale_cookie_from_old_device_is_rejected_after_transfer", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{
			1003: {OrderNo: "RG-1003", SKUCode: "PRO5", Amount: "50.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"},
		}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1003,
			childID:  2003,
		})

		code, err := svc.IssueRecoveryCode(pid(task), gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-A",
		})
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}
		if _, err := svc.Recover("buyer@example.com", code, gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); err != nil {
			t.Fatalf("recover failed: %v", err)
		}

		// 旧设备一律拒绝：身份只认站点 + 浏览器摘要，转移后旧摘要（A）即失权。
		if _, err := svc.ReadOrder(pid(task), gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-A",
		}); !errors.Is(err, gptapplication.ErrAccessDenied) {
			t.Fatalf("stale digest must be denied, got %v", err)
		}
		// 新持单人 B 只需自己的 Cookie 即可读取：不依赖任何随响应下发的版本。
		if _, err := svc.ReadOrder(pid(task), gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); err != nil {
			t.Fatalf("owner digest must read without any version echo: %v", err)
		}
	})

	// 空摘要不构成身份："空 == 空" 绝不能被当作归属成立（缺陷 35 的 fail-closed 底线）。
	t.Run("empty_digest_never_matches", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{
			1009: {OrderNo: "RG-1009", SKUCode: "PLUS", Amount: "100.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"},
		}}
		svc := newAccessService(db, reader)
		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1009,
			childID:  2009,
		})
		anonymous := gptcontract.Actor{TenantID: task.TenantID}
		if _, err := svc.ReadOrder(pid(task), anonymous); !errors.Is(err, gptapplication.ErrAccessDenied) {
			t.Fatalf("anonymous actor must be denied, got %v", err)
		}
		if _, err := svc.IssueRecoveryCode(pid(task), anonymous); err == nil {
			t.Fatal("anonymous actor must not mint a recovery code")
		}
		// 库里摘要为空（脏数据）+ 请求摘要为空：仍然拒绝。
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("browser_digest", "").Error; err != nil {
			t.Fatalf("blank stored digest: %v", err)
		}
		if _, err := svc.ReadOrder(pid(task), anonymous); !errors.Is(err, gptapplication.ErrAccessDenied) {
			t.Fatalf("blank stored digest must not authorize anonymous actor, got %v", err)
		}
	})

	// 缺陷 35 核心验收：A/B/C 三台设备互不影响，多笔订单各自的访问版本
	// 不再因为站点级 Cookie 只有一个而互相挡；找回响应丢失后目标设备仍能读。
	t.Run("per_order_access_versions_do_not_interfere", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{
			1010: {OrderNo: "RG-1010", SKUCode: "PLUS", Amount: "100.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"},
			1011: {OrderNo: "RG-1011", SKUCode: "PRO5", Amount: "50.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"},
		}}
		svc := newAccessService(db, reader)

		first := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1010,
			childID:  2010,
		})
		second := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusQueued,
			parentID: 1011,
			childID:  2011,
		})
		actorA := gptcontract.Actor{TenantID: first.TenantID, BrowserDigest: "digest-A"}
		actorB := gptcontract.Actor{TenantID: first.TenantID, BrowserDigest: "digest-B"}

		// 第一单：A 签发找回码并转移给 B —— 任务版本升到 1。
		code, err := svc.IssueRecoveryCode(pid(first), actorA)
		if err != nil {
			t.Fatalf("issue recovery for first order: %v", err)
		}
		if _, err := svc.Recover("buyer@example.com", code, actorB); err != nil {
			t.Fatalf("transfer first order to B: %v", err)
		}

		// 第二单仍归 A（版本仍是 0）：A 必须照旧可读，不被第一单的版本变化牵连。
		if _, err := svc.ReadOrder(pid(second), actorA); err != nil {
			t.Fatalf("A must still read the untouched second order: %v", err)
		}
		if _, err := svc.ReadOrder(pid(second), actorB); !errors.Is(err, gptapplication.ErrAccessDenied) {
			t.Fatalf("B must not read a task it never owned, got %v", err)
		}
		// 第一单已归 B：A 失权、B 可读。
		if _, err := svc.ReadOrder(pid(first), actorA); !errors.Is(err, gptapplication.ErrAccessDenied) {
			t.Fatalf("A must lose the transferred order, got %v", err)
		}
		if _, err := svc.ReadOrder(pid(first), actorB); err != nil {
			t.Fatalf("B must read the transferred order: %v", err)
		}

		// 找回响应丢失等价场景：转移已提交，目标设备什么回执都没收到，
		// 只凭自己已有的 Cookie（摘要 B）就能读到——这正是版本退出鉴权后的行为。
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", first.ID).
			Update("access_version", 7).Error; err != nil {
			t.Fatalf("bump access version: %v", err)
		}
		if _, err := svc.ReadOrder(pid(first), actorB); err != nil {
			t.Fatalf("B must read even when local task version drifted: %v", err)
		}
	})

	t.Run("old_recovery_code_is_consumed_and_rejected_on_reuse", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusQueued,
			parentID: 1004,
			childID:  2004,
		})

		code, err := svc.IssueRecoveryCode(pid(task), gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-A",
		})
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}
		if _, err := svc.Recover("buyer@example.com", code, gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); err != nil {
			t.Fatalf("first recover must succeed: %v", err)
		}
		// 旧码重放：已消费，必须拒绝。
		if _, err := svc.Recover("buyer@example.com", code, gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-C",
		}); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
			t.Fatalf("reused recovery code must be rejected, got %v", err)
		}
	})

	t.Run("cross_tenant_recovery_and_read_are_rejected", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			tenant:   "main.example.test",
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1005,
			childID:  2005,
		})

		other := gptcontract.Actor{TenantID: "other.example.test", BrowserDigest: "digest-A"}
		if _, err := svc.ReadOrder(pid(task), other); !errors.Is(err, gptapplication.ErrAccessDenied) {
			t.Fatalf("cross-tenant read must be denied, got %v", err)
		}
		if _, err := svc.Recover("buyer@example.com", "00000000000000000000000000000000", other); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
			t.Fatalf("cross-tenant recovery must be rejected, got %v", err)
		}
	})

	t.Run("concurrent_recovery_two_browsers_only_one_wins", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1006,
			childID:  2006,
		})
		code, err := svc.IssueRecoveryCode(pid(task), gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-A",
		})
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}

		var wg sync.WaitGroup
		results := make(chan error, 2)
		for _, digest := range []string{"digest-B", "digest-C"} {
			wg.Add(1)
			go func(d string) {
				defer wg.Done()
				_, err := svc.Recover("buyer@example.com", code, gptcontract.Actor{
					TenantID: task.TenantID, BrowserDigest: d,
				})
				results <- err
			}(digest)
		}
		wg.Wait()
		close(results)

		var winners, losers int
		for err := range results {
			if err == nil {
				winners++
			} else if errors.Is(err, gptapplication.ErrRecoveryInvalid) {
				losers++
			} else {
				t.Fatalf("unexpected recover error: %v", err)
			}
		}
		if winners != 1 || losers != 1 {
			t.Fatalf("expected exactly one winner and one loser, got winners=%d losers=%d", winners, losers)
		}
	})

	t.Run("other_orders_on_same_device_remain_valid", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{
			1007: {OrderNo: "RG-1007", SKUCode: "PLUS", Amount: "100.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"},
			1008: {OrderNo: "RG-1008", SKUCode: "PRO20", Amount: "200.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"},
		}}
		svc := newAccessService(db, reader)

		first := seedAccessTask(t, db, seedTaskSpec{
			contact:  "first@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1007,
			childID:  2007,
		})
		second := seedAccessTask(t, db, seedTaskSpec{
			contact:  "second@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1008,
			childID:  2008,
		})

		code, err := svc.IssueRecoveryCode(pid(first), gptcontract.Actor{
			TenantID: first.TenantID, BrowserDigest: "digest-A",
		})
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}
		if _, err := svc.Recover("first@example.com", code, gptcontract.Actor{
			TenantID: first.TenantID, BrowserDigest: "digest-B",
		}); err != nil {
			t.Fatalf("recover first order failed: %v", err)
		}

		// 同设备的另一单仍由原浏览器持有，不受首单转移影响。
		actorA := gptcontract.Actor{TenantID: second.TenantID, BrowserDigest: "digest-A"}
		summary, err := svc.ReadOrder(pid(second), actorA)
		if err != nil {
			t.Fatalf("other order on same device must stay valid: %v", err)
		}
		if summary.OrderNo != "RG-1008" {
			t.Fatalf("unexpected other order summary: %+v", summary)
		}
	})

	t.Run("read_without_valid_access_returns_no_detail", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{
			1009: {OrderNo: "RG-1009", SKUCode: "PLUS", Amount: "100.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"},
		}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1009,
			childID:  2009,
		})

		empty := gptcontract.Actor{}
		if _, err := svc.ReadOrder(pid(task), empty); !errors.Is(err, gptapplication.ErrAccessDenied) {
			t.Fatalf("anonymous read must be denied, got %v", err)
		}
		if reader.reads != 0 {
			t.Fatalf("denied read must not reach the order snapshot reader, reads=%d", reader.reads)
		}
	})

	// 已排队任务被找回转移：必须退回待授权并推进提交代次（缺陷 07）。
	// 否则旧 Worker 已读出的授权仍能领取，或清空授权后任务永远卡在 queued。
	t.Run("recovery_transfer_on_queued_requeues_authorization", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:   "buyer@example.com",
			digest:    "digest-A",
			status:    gptdomain.StatusQueued,
			attemptNo: 3,
			parentID:  1010,
			childID:   2010,
		})
		grantRef := "grant-ref-ciphertext"
		grantExpires := time.Now().UTC().Add(time.Hour)
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).Updates(map[string]any{
			"grant_ref_ciphertext": grantRef,
			"grant_expires_at":     grantExpires,
			"target_account_id":    "acct-1",
			"target_digest":        "target-digest",
		}).Error; err != nil {
			t.Fatalf("seed grant failed: %v", err)
		}

		code, err := svc.IssueRecoveryCode(pid(task), gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-A",
		})
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}
		if _, err := svc.Recover("buyer@example.com", code, gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); err != nil {
			t.Fatalf("recover failed: %v", err)
		}

		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload task failed: %v", err)
		}
		if reloaded.AccessVersion != 1 {
			t.Fatalf("access version must be incremented, got %d", reloaded.AccessVersion)
		}
		if reloaded.BrowserDigest != "digest-B" {
			t.Fatalf("browser digest must move to target, got %q", reloaded.BrowserDigest)
		}
		if reloaded.Status != gptdomain.StatusAwaitingAuth {
			t.Fatalf("queued task must return to awaiting_auth, got %q", reloaded.Status)
		}
		if reloaded.AttemptNo != 4 {
			t.Fatalf("submit generation must advance on transfer, attemptNo=%d", reloaded.AttemptNo)
		}
		if reloaded.GrantRefCiphertext != "" || reloaded.GrantExpiresAt != nil ||
			reloaded.TargetAccountID != nil || reloaded.TargetDigest != nil {
			t.Fatalf("transfer must revoke grant/target, got %+v", reloaded)
		}
	})

	// 重发找回码后，先前签发的旧码不得再被消费（缺陷 07）。
	t.Run("reissued_code_invalidates_previous_code", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1011,
			childID:  2011,
		})
		owner := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		stale, err := svc.IssueRecoveryCode(pid(task), owner)
		if err != nil {
			t.Fatalf("first issue failed: %v", err)
		}
		fresh, err := svc.IssueRecoveryCode(pid(task), owner)
		if err != nil {
			t.Fatalf("reissue failed: %v", err)
		}
		if stale == fresh {
			t.Fatal("reissue must produce a different code")
		}

		// 旧码先试：必须失败且不留任何副作用（访问权仍归原浏览器）。
		if _, err := svc.Recover("buyer@example.com", stale, gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
			t.Fatalf("stale code must be rejected, got %v", err)
		}
		var afterStale gptdomain.Task
		if err := db.First(&afterStale, task.ID).Error; err != nil {
			t.Fatalf("reload task failed: %v", err)
		}
		if afterStale.BrowserDigest != "digest-A" || afterStale.AccessVersion != 0 {
			t.Fatalf("stale attempt must not transfer, got digest=%q version=%d", afterStale.BrowserDigest, afterStale.AccessVersion)
		}

		// 新码可用：转移成功、访问版本递增。
		if _, err := svc.Recover("buyer@example.com", fresh, gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); err != nil {
			t.Fatalf("fresh code must be accepted, got %v", err)
		}
	})

	t.Run("frozen_order_rejects_recovery_transfer", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:      "buyer@example.com",
			digest:       "digest-A",
			status:       gptdomain.StatusManualReview,
			parentID:     1011,
			childID:      2011,
			frozenReason: "ownership dispute",
		})

		if _, err := svc.Recover("buyer@example.com", "00000000000000000000000000000000", gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
			t.Fatalf("frozen order must reject recovery, got %v", err)
		}
	})

	t.Run("frozen_order_with_recovery_digest_rejects_bind_and_row_unchanged", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:      "buyer@example.com",
			digest:       "digest-A",
			status:       gptdomain.StatusManualReview,
			parentID:     1014,
			childID:      2014,
			frozenReason: "ownership dispute",
		})
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Updates(map[string]any{"recovery_digest": "stale-digest", "recovery_expires_at": time.Now().Add(time.Hour)}).Error; err != nil {
			t.Fatalf("seed recovery digest: %v", err)
		}

		if _, err := svc.Recover("buyer@example.com", "any-code", gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
			t.Fatalf("frozen order must reject bind, got %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.BrowserDigest != "digest-A" || reloaded.AccessVersion != 0 || reloaded.RecoveryDigest == nil {
			t.Fatalf("frozen row must be unchanged: %+v", reloaded)
		}
	})

	t.Run("expired_recovery_code_rejected", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		clock := time.Now().UTC()
		svc := newAccessServiceAt(db, reader, func() time.Time { return clock })

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1012,
			childID:  2012,
		})
		code, err := svc.IssueRecoveryCode(pid(task), gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-A",
		})
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}
		clock = clock.Add(31 * time.Minute)

		if _, err := svc.Recover("buyer@example.com", code, gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
			t.Fatalf("expired code must be rejected, got %v", err)
		}
	})

	t.Run("transfer_then_stale_reissue_rejected_and_row_unchanged", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		task := seedAccessTask(t, db, seedTaskSpec{
			contact:  "buyer@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1013,
			childID:  2013,
		})
		code, err := svc.IssueRecoveryCode(pid(task), gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-A",
		})
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}
		if _, err := svc.Recover("buyer@example.com", code, gptcontract.Actor{
			TenantID: task.TenantID, BrowserDigest: "digest-B",
		}); err != nil {
			t.Fatalf("first recover must succeed: %v", err)
		}

		// 旧持单人持旧版本 Cookie 试图重发找回码：条件更新复核版本，拒绝且不改写行。
		staleActor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}
		if _, err := svc.IssueRecoveryCode(pid(task), staleActor); !errors.Is(err, gptapplication.ErrAccessDenied) {
			t.Fatalf("stale reissue must be denied, got %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.BrowserDigest != "digest-B" || reloaded.AccessVersion != 1 {
			t.Fatalf("row rewritten after transfer: digest=%s version=%d", reloaded.BrowserDigest, reloaded.AccessVersion)
		}
	})

	t.Run("cross_tenant_contact_index_isolated", func(t *testing.T) {
		db := setupAccessDB(t)
		reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
		svc := newAccessService(db, reader)

		first := seedAccessTask(t, db, seedTaskSpec{
			tenant:   "main.example.test",
			contact:  "shared@example.com",
			digest:   "digest-A",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1015,
			childID:  2015,
		})
		seedAccessTask(t, db, seedTaskSpec{
			tenant:   "other.example.test",
			contact:  "shared@example.com",
			digest:   "digest-C",
			status:   gptdomain.StatusAwaitingAuth,
			parentID: 1016,
			childID:  2016,
		})

		code, err := svc.IssueRecoveryCode(pid(first), gptcontract.Actor{
			TenantID: first.TenantID, BrowserDigest: "digest-A",
		})
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}
		// 他租户持同一联系方式尝试找回：仓储层已按租户过滤，必须拒绝。
		if _, err := svc.Recover("shared@example.com", code, gptcontract.Actor{
			TenantID: "other.example.test", BrowserDigest: "digest-D",
		}); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
			t.Fatalf("cross-tenant recovery must be rejected, got %v", err)
		}
	})
}

// TestReAuditRecoverIsIdempotentForBoundDevice 缺陷 N17 验收：找回响应丢失（网络中断 /
// 页面被关）时，转移其实已经提交、一次性码已被消费。目标设备重试**不能** 403 —— 否则钱
// 付了、单在，买家却永远拿不到单号。已绑定本设备的重复请求按幂等回执处理：返回同一单，
// 不推进访问版本、不消费任何码；而其他设备拿同一码仍然必须被拒。
func TestReAuditRecoverIsIdempotentForBoundDevice(t *testing.T) {
	db := setupAccessDB(t)
	reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
	svc := newAccessService(db, reader)

	task := seedAccessTask(t, db, seedTaskSpec{
		contact:  "buyer@example.com",
		digest:   "digest-A",
		status:   gptdomain.StatusAwaitingAuth,
		parentID: 1021,
		childID:  2021,
	})
	owner := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}
	newDevice := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-B"}
	thirdDevice := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-C"}

	code, err := svc.IssueRecoveryCode(pid(task), owner)
	if err != nil {
		t.Fatalf("issue recovery code: %v", err)
	}
	first, err := svc.RecoverBound("buyer@example.com", code, newDevice)
	if err != nil {
		t.Fatalf("first recover must succeed: %v", err)
	}
	if first.OrderID != pid(task) || first.AccessVersion != 1 {
		t.Fatalf("first recover result = %+v, want order %d version 1", first, pid(task))
	}

	// 转移后的完整快照：幂等重试必须一个字段都不动（不只是版本号）。
	var afterTransfer gptdomain.Task
	if err := db.First(&afterTransfer, task.ID).Error; err != nil {
		t.Fatal(err)
	}

	// 响应丢失：新设备什么都没收到，用同一个码重试。
	retry, err := svc.RecoverBound("buyer@example.com", code, newDevice)
	if err != nil {
		t.Fatalf("retry from the already-bound device must be idempotent, got %v", err)
	}
	if retry.OrderID != pid(task) {
		t.Fatalf("retry returned order %d, want %d", retry.OrderID, pid(task))
	}
	if retry.AccessVersion != first.AccessVersion {
		t.Fatalf("idempotent retry must not advance access version: %d -> %d", first.AccessVersion, retry.AccessVersion)
	}
	var reloaded gptdomain.Task
	if err := db.First(&reloaded, task.ID).Error; err != nil {
		t.Fatal(err)
	}
	if reloaded.AccessVersion != 1 || reloaded.BrowserDigest != "digest-B" {
		t.Fatalf("idempotent retry mutated access state: version=%d digest=%s", reloaded.AccessVersion, reloaded.BrowserDigest)
	}
	// 幂等回执是纯读路径：记录版本、状态、冻结原因、时间戳都不许变。
	if reloaded.Version != afterTransfer.Version ||
		reloaded.Status != afterTransfer.Status ||
		reloaded.FrozenReason != afterTransfer.FrozenReason ||
		!reloaded.UpdatedAt.Equal(afterTransfer.UpdatedAt) {
		t.Fatalf("idempotent retry wrote the row: before=%+v after=%+v", afterTransfer, reloaded)
	}

	// 一次性语义不放宽：第三台设备拿同一个已消费的码仍然被拒。
	if _, err := svc.RecoverBound("buyer@example.com", code, thirdDevice); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
		t.Fatalf("third device with consumed code must be rejected, got %v", err)
	}
	// 已绑定设备的幂等回执也不能靠猜联系方式拿到：联系方式不符时没有任何候选。
	if _, err := svc.RecoverBound("someone-else@example.com", code, newDevice); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
		t.Fatalf("other contact must not recover, got %v", err)
	}
}

// TestReAuditRecoverIdempotentRespectsFrozenAndTerminal 缺陷 N17：幂等回执不得绕过冻结与
// 状态门槛——已绑定设备撞上被冻结或不可找回的任务时仍按无效处理，不泄露订单存在。
func TestReAuditRecoverIdempotentRespectsFrozenAndTerminal(t *testing.T) {
	db := setupAccessDB(t)
	reader := &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}}
	svc := newAccessService(db, reader)

	frozen := seedAccessTask(t, db, seedTaskSpec{
		contact:      "frozen@example.com",
		digest:       "digest-A",
		status:       gptdomain.StatusAwaitingAuth,
		parentID:     1022,
		childID:      2022,
		frozenReason: "上游风控冻结",
	})
	actor := gptcontract.Actor{TenantID: frozen.TenantID, BrowserDigest: "digest-A"}
	if _, err := svc.RecoverBound("frozen@example.com", "any-code-any-length-000000", actor); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
		t.Fatalf("frozen task must stay unrecoverable for bound device, got %v", err)
	}

	done := seedAccessTask(t, db, seedTaskSpec{
		contact:  "done@example.com",
		digest:   "digest-A",
		status:   gptdomain.StatusSucceeded,
		parentID: 1023,
		childID:  2023,
	})
	if _, err := svc.RecoverBound("done@example.com", "any-code-any-length-000000", gptcontract.Actor{
		TenantID: done.TenantID, BrowserDigest: "digest-A",
	}); !errors.Is(err, gptapplication.ErrRecoveryInvalid) {
		t.Fatalf("succeeded task must stay unrecoverable for bound device, got %v", err)
	}
}

// R04 验收：找回码重放只允许"同一台设备 + 同一串已被这个码消费过的单"。
// 一次性码不得跨设备重放，也不得凭"同设备 + 同联系方式最近一单"推到别的单上。
func TestRecoveryIdempotentReplayScopedToConsumedCode(t *testing.T) {
	db := setupAccessDB(t)
	svc := newAccessService(db, &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}})
	contact := "buyer@example.test"
	source := seedAccessTask(t, db, seedTaskSpec{contact: contact, digest: "device-old", status: gptdomain.StatusAwaitingAuth, parentID: 701, childID: 801})
	deviceOld := gptcontract.Actor{TenantID: source.TenantID, BrowserDigest: "device-old"}
	deviceA := gptcontract.Actor{TenantID: source.TenantID, BrowserDigest: "device-a"}
	deviceB := gptcontract.Actor{TenantID: source.TenantID, BrowserDigest: "device-b"}

	// 码由原设备签发、在目标设备上消费：这才是"跨设备转移"，与 bound 回执分支互斥。
	code, err := svc.IssueRecoveryCode(pid(source), deviceOld)
	if err != nil {
		t.Fatal(err)
	}
	result, err := svc.RecoverBound(contact, code, deviceA)
	if err != nil || result.OrderID != 701 {
		t.Fatalf("transfer: order=%d err=%v", result.OrderID, err)
	}

	// 同联系方式的另一笔单绑定到另一台设备，且更新时间更晚。
	other := seedAccessTask(t, db, seedTaskSpec{contact: contact, digest: "device-b", status: gptdomain.StatusAwaitingAuth, parentID: 702, childID: 802})
	if err := db.Model(other).Update("updated_at", time.Now().Add(time.Minute)).Error; err != nil {
		t.Fatal(err)
	}

	// ① 同一台设备重放同一串码：只回执它自己那一单。
	replay, err := svc.RecoverBound(contact, code, deviceA)
	if err != nil || replay.OrderID != 701 {
		t.Fatalf("idempotent replay: order=%d err=%v (want 701)", replay.OrderID, err)
	}
	// ② 另一台设备拿同一串已消费的码：必须拒绝，不能跨设备重放。
	if got, err := svc.RecoverBound(contact, code, deviceB); err == nil {
		t.Fatalf("cross-device replay accepted with order %d", got.OrderID)
	}
	// ③ 同一台设备拿另一串码：不得凭"设备已绑定过"就回执，必须拒绝。
	if got, err := svc.RecoverBound(contact, "another-code", deviceA); err == nil {
		t.Fatalf("wrong code accepted for bound device, order %d", got.OrderID)
	}
	// ④ 已消费的码不能再次转移：A 任务保持绑定在 A 设备上。
	var after gptdomain.Task
	if err := db.First(&after, source.ID).Error; err != nil {
		t.Fatal(err)
	}
	if after.BrowserDigest != "device-a" {
		t.Fatalf("task rebound to %q after replay", after.BrowserDigest)
	}
}

// R04 验收：没有任何消费记录时，即使设备已经绑定过某单，也不得凭"最近更新"猜单。
func TestRecoveryRejectsGuessingWithoutConsumptionRecord(t *testing.T) {
	db := setupAccessDB(t)
	svc := newAccessService(db, &fakeSnapshotReader{snapshots: map[uint]gptcontract.OrderSnapshot{}})
	contact := "buyer@example.test"
	task := seedAccessTask(t, db, seedTaskSpec{contact: contact, digest: "device-a", status: gptdomain.StatusAwaitingAuth, parentID: 711, childID: 811})
	deviceA := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "device-a"}

	// 该设备从未用任何找回码做过转移（没有 consumed 记录）。
	if got, err := svc.RecoverBound(contact, "any-code", deviceA); err == nil {
		t.Fatalf("recovered order %d without any consumption record", got.OrderID)
	}
}

// TestPrepareResolvesSupportedSKUPlan 锁定下单前的元数据一致性校验：首发套餐编码
// 归一化后必须能解析到套餐码；纯元数据校验，不读卡密，哨兵文案不含任何卡密片段。
func TestPrepareResolvesSupportedSKUPlan(t *testing.T) {
	base := gptcontract.CheckoutInput{
		SiteID:        "main.example.test",
		Contact:       "buyer@example.test",
		BrowserDigest: "device-digest",
		RequestKey:    "request-key-1",
		SessionRef:    "session-ref",
	}

	withCode := base
	withCode.SKU = "  pro20 "
	req, err := gptapplication.Prepare(withCode)
	if err != nil {
		t.Fatalf("supported SKU must prepare: %v", err)
	}
	if req.SKU != "PRO20" {
		t.Fatalf("normalized SKU = %q, want PRO20", req.SKU)
	}

	unsupported := base
	unsupported.SKU = "FOO"
	if _, err := gptapplication.Prepare(unsupported); !errors.Is(err, gptapplication.ErrCheckoutSKUUnsupported) {
		t.Fatalf("err=%v, want ErrCheckoutSKUUnsupported", err)
	}

	// 哨兵文案不得携带任何卡密前缀 / 片段。
	for _, prefix := range []string{"PLUS-", "PRO5-", "PRO20-", "PRO50-"} {
		if strings.Contains(gptapplication.ErrSKUPlanMismatch.Error(), prefix) {
			t.Fatalf("sentinel text leaks card prefix %q", prefix)
		}
	}
}

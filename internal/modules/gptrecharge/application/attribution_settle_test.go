package application_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"

	"gorm.io/gorm"
)

// seedAttributedTask 构造"已受理"任务：带不可逆归属快照，供核销侧复核。
func seedAttributedTask(t *testing.T, db *gorm.DB, cardKey, email string) *gptdomain.Task {
	t.Helper()
	uuid := "UP-ATTR"
	task := &gptdomain.Task{
		TenantID:              "test",
		RequestKey:            "RK-ATTR-1",
		ChildOrderID:          1,
		Status:                gptdomain.StatusProcessing,
		AttemptNo:             0,
		BrowserDigest:         "digest-1",
		UpstreamUUID:          &uuid,
		AttributedOrderType:   "card_key",
		AttributedPlanType:    "plus",
		AttributedCardDigest:  gptcontract.EvidenceFingerprint(cardKey),
		AttributedEmailDigest: gptcontract.EvidenceFingerprint(email),
		AttributedAttemptNo:   0,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("seed attributed task failed: %v", err)
	}
	return task
}

// TestRechargeSettleFreezesOnAttributionMismatch 是缺陷 15 的核销侧验收：
// 同上游 UUID 但错卡 / 错目标 / 错套餐 / 旧代次一律冻结待核，
// 不得核销卡、不得交付、不得自动换卡或重发。
func TestRechargeSettleFreezesOnAttributionMismatch(t *testing.T) {
	const cardKey = "PLUS-CDK-ATTR"
	const email = "buyer@example.com"

	okResult := gptcontract.Result{
		UpstreamUUID:     "UP-ATTR",
		OrderType:        "card_key",
		PlanType:         "plus",
		CardKey:          cardKey,
		Email:            email,
		Status:           gptcontract.MerchantStatusSuccess,
		PaymentConfirmed: true,
	}

	cases := []struct {
		name   string
		mutate func(*gptcontract.Result, *gptdomain.Task)
		want   string
	}{
		{
			name:   "same_uuid_wrong_card",
			mutate: func(r *gptcontract.Result, _ *gptdomain.Task) { r.CardKey = "PLUS-CDK-OTHER" },
			// 错卡在更早的持卡事实复核就被拦下（同样冻结待核、不落账）。
			want: "card_key_mismatch",
		},
		{
			name:   "same_uuid_wrong_target",
			mutate: func(r *gptcontract.Result, _ *gptdomain.Task) { r.Email = "attacker@example.com" },
			want:   "result_email_mismatch",
		},
		{
			name:   "same_uuid_wrong_plan",
			mutate: func(r *gptcontract.Result, _ *gptdomain.Task) { r.PlanType = "pro" },
			want:   "result_plan_type_mismatch",
		},
		{
			name:   "stale_generation",
			mutate: func(_ *gptcontract.Result, task *gptdomain.Task) { task.AttemptNo = 1 },
			want:   "attribution_stale_attempt",
		},
		{
			name:   "snapshot_missing_legacy_task",
			mutate: func(_ *gptcontract.Result, task *gptdomain.Task) { task.AttributedCardDigest = "" },
			want:   "attribution_card_missing",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupPollDB(t)
			task := seedAttributedTask(t, db, cardKey, email)
			if tc.name == "stale_generation" {
				// 代次推进后现场任务 AttemptNo=1，但快照仍是受理时的 0。
				if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).Update("attempt_no", 1).Error; err != nil {
					t.Fatalf("advance attempt failed: %v", err)
				}
			}
			if tc.name == "snapshot_missing_legacy_task" {
				if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
					Update("attributed_card_digest", "").Error; err != nil {
					t.Fatalf("clear snapshot failed: %v", err)
				}
			}

			result := okResult
			current := *task
			if err := db.First(&current, task.ID).Error; err != nil {
				t.Fatalf("reload task failed: %v", err)
			}
			tc.mutate(&result, &current)

			alerts := &fakePollAlerts{}
			svc := gptapplication.NewPollService(gptapplication.PollOptions{
				Store:    gptgormstore.New(db, testSubmitSecret),
				Merchant: &fakePollMerchant{},
				Cards:    &fakePollCards{card: gptcontract.ReservedCard{CardID: 1, SKUID: 101, CardKey: cardKey}},
				Gate:     &fakePollGate{enabled: true, slot: true},
				Alerts:   alerts,
			})

			err := svc.Settle(task.ID, uint64(current.AttemptNo), result)
			if !errors.Is(err, gptapplication.ErrSettleEvidenceMismatch) {
				t.Fatalf("err = %v, want ErrSettleEvidenceMismatch", err)
			}

			got := reloadPollTask(t, db, task.ID)
			if got.Status != gptdomain.StatusManualReview {
				t.Fatalf("status = %q, want manual_review（不可证明归属必须冻结待核）", got.Status)
			}
			if !strings.Contains(got.Reason, tc.want) {
				t.Fatalf("reason = %q, want contains %q", got.Reason, tc.want)
			}
			// 未核销：无交付、无事件落账、卡仍然预留给本单。
			var fulfilled int64
			if err := db.Table("order_items").Where("order_id = ?", got.ChildOrderID).Count(&fulfilled).Error; err == nil && fulfilled != 0 {
				t.Fatalf("unexpected delivery rows: %d", fulfilled)
			}
			var succeeded int64
			if err := db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", task.ID, "settled").Count(&succeeded).Error; err != nil {
				t.Fatalf("count events failed: %v", err)
			}
			if succeeded != 0 {
				t.Fatalf("settled events = %d, want 0", succeeded)
			}
			if len(alerts.kinds) == 0 {
				t.Fatalf("必须留下冻结告警：alerts = %v", alerts.kinds)
			}
			if last := alerts.kinds[len(alerts.kinds)-1]; last != "settle_attribution_mismatch" && last != "card_key_mismatch" {
				t.Fatalf("alerts = %v, want settle_attribution_mismatch / card_key_mismatch", alerts.kinds)
			}
		})
	}
}

// TestSubmitPersistsAttributionSnapshot 是缺陷 15/N1 的持久化往返验收：
// 受理成功后五列快照必须真实落库，且与上游回执、本端卡/邮箱一致——
// 改成不落快照时本用例必须转红。
func TestSubmitPersistsAttributionSnapshot(t *testing.T) {
	db := setupSubmitDB(t)
	const cardKey = "PLUS-cdk-snapshot"
	merchant := &fakeSubmitMerchant{accepted: gptcontract.Accepted{
		UpstreamUUID: "UP-SNAP",
		CardKey:      cardKey,
		OrderType:    "card_key",
		PlanType:     "plus",
		Email:        "Buyer@Example.com",
	}}
	svc := newSubmitService(db, merchant, &fakeSubmitGate{enabled: true, slot: true},
		&fakeSubmitCards{card: gptcontract.ReservedCard{CardID: 1, SKUID: 101, CardKey: cardKey}}, nil)
	task := seedSubmitTask(t, db, struct {
		status    gptdomain.Status
		attemptNo int
		parentID  uint
		childID   uint
		grant     bool
		target    bool
	}{status: gptdomain.StatusQueued, attemptNo: 0, parentID: 2020, childID: 3020, grant: true, target: true})

	if err := svc.Submit(context.Background(), task.ID, 0); err != nil {
		t.Fatalf("submit failed: %v", err)
	}

	var stored gptdomain.Task
	if err := db.First(&stored, task.ID).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	if stored.Status != gptdomain.StatusProcessing {
		t.Fatalf("status = %q, want processing", stored.Status)
	}
	if stored.AttributedOrderType != "card_key" || stored.AttributedPlanType != "plus" {
		t.Fatalf("attribution types not persisted: %+v", stored)
	}
	if stored.AttributedCardDigest != gptcontract.EvidenceFingerprint(cardKey) {
		t.Fatalf("card digest not persisted: %q", stored.AttributedCardDigest)
	}
	if stored.AttributedEmailDigest != gptcontract.EvidenceFingerprint("buyer@example.com") {
		t.Fatalf("email digest not persisted: %q", stored.AttributedEmailDigest)
	}
	if stored.AttributedAttemptNo != 0 {
		t.Fatalf("attempt snapshot = %d, want 0", stored.AttributedAttemptNo)
	}
	// 快照里不得出现明文卡号/邮箱文本。
	if strings.Contains(stored.AttributedCardDigest, "PLUS") || strings.Contains(stored.AttributedEmailDigest, "example") {
		t.Fatalf("snapshot must be irreversible digests: %+v", stored)
	}
}

// 预留卡被隔离时核销必须转人工，而不是当成"查不到卡"继续重试或落账（缺陷 N14）。
func TestRechargeSettleQuarantinedReservationMarksReview(t *testing.T) {
	const cardKey = "PLUS-CDK-QUAR"
	const email = "buyer@example.com"
	db := setupPollDB(t)
	task := seedAttributedTask(t, db, cardKey, email)
	result := gptcontract.Result{
		UpstreamUUID:     "UP-ATTR",
		OrderType:        "card_key",
		PlanType:         "plus",
		CardKey:          cardKey,
		Email:            email,
		Status:           gptcontract.MerchantStatusSuccess,
		PaymentConfirmed: true,
	}
	alerts := &fakePollAlerts{}
	svc := gptapplication.NewPollService(gptapplication.PollOptions{
		Store:    gptgormstore.New(db, testSubmitSecret),
		Merchant: &fakePollMerchant{},
		Cards:    &fakePollCards{err: gptcontract.ErrReservedCardQuarantined},
		Gate:     &fakePollGate{enabled: true, slot: true},
		Alerts:   alerts,
	})

	if err := svc.Settle(task.ID, 0, result); !errors.Is(err, gptapplication.ErrSettleNoCard) {
		t.Fatalf("err = %v, want ErrSettleNoCard（隔离不得落账）", err)
	}
	got := reloadPollTask(t, db, task.ID)
	if got.Status != gptdomain.StatusManualReview {
		t.Fatalf("status = %q, want manual_review", got.Status)
	}
	if !strings.Contains(got.Reason, "quarantined") {
		t.Fatalf("reason = %q, want quarantined 事实", got.Reason)
	}
	if len(alerts.kinds) == 0 {
		t.Fatal("quarantined reservation must raise an alert")
	}
	for _, kind := range alerts.kinds {
		if kind == "card_quarantined" {
			return
		}
	}
	t.Fatalf("alert kinds = %v, want card_quarantined", alerts.kinds)
}

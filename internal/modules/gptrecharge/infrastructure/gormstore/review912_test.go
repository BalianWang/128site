package gormstore_test

import (
	"encoding/json"
	"fmt"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gs "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/shopspring/decimal"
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

// TestReAuditLateEvidenceKeepsFreeze 缺陷 N08 存储层验收：冲正 / 收款冲突抢先冻结后，
// 迟到受理回执只能追加证据、不得把资金冻结原因改写成"迟到的受理回包"；同时回执里的
// 上游请求标识必须能被后台只读补查按代次找回来。
func TestReAuditLateEvidenceKeepsFreeze(t *testing.T) {
	db := setupReleaseDB(t)
	now := time.Now().UTC()
	task := seedQueuedTask(t, db, 801, nil, now.Add(10*time.Minute))
	s := gs.New(db, "test")
	claimed, err := s.ClaimSubmit(task.ID, task.Version, task.AttemptNo, "claim-late", now.Add(time.Minute), now)
	if err != nil || !claimed {
		t.Fatalf("claim failed: ok=%v err=%v", claimed, err)
	}
	var submitting gptdomain.Task
	if err := db.First(&submitting, task.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.FreezeTask(&submitting, "channel_reversal", "clawback", now); err != nil {
		t.Fatalf("freeze before late evidence: %v", err)
	}
	frozen, err := s.FreezeLateEvidence(task.ID, submitting.AttemptNo, "accepted_stale_generation", "upstream-uuid-late", now)
	if err != nil {
		t.Fatalf("late evidence: %v", err)
	}
	if !frozen {
		t.Fatal("late evidence should still freeze/advance the current row")
	}
	var after gptdomain.Task
	if err := db.First(&after, task.ID).Error; err != nil {
		t.Fatal(err)
	}
	if after.FrozenReason != "channel_reversal" {
		t.Fatalf("frozen reason overwritten by late evidence: %q", after.FrozenReason)
	}
	late, err := s.LatestLateAccepted(task.ID, submitting.AttemptNo)
	if err != nil {
		t.Fatal(err)
	}
	if late != "upstream-uuid-late" {
		t.Fatalf("late accepted uuid = %q, want upstream-uuid-late", late)
	}
	if none, err := s.LatestLateAccepted(task.ID, submitting.AttemptNo+1); err != nil || none != "" {
		t.Fatalf("other attempt must not expose evidence: %q err=%v", none, err)
	}
	// 已外发（哪怕 UUID 只在证据里）不得再次建单：冻结后的任务领取必须 0 行。
	if again, err := s.ClaimSubmit(after.ID, after.Version, after.AttemptNo, "claim-again", now.Add(time.Minute), now); err != nil || again {
		t.Fatalf("frozen task must not be claimed again: ok=%v err=%v", again, err)
	}
}

// 转正只对"仍是待核证据"的行生效：该行一旦被其它路径处置（例如登记为异常款），
// 转正必须 0 行、绝不覆盖既有账务结论（缺陷 N09 观察 O1）。
func TestReAuditPromotePendingReceiptRefusesResettledRow(t *testing.T) {
	db := setupRechargeSchemaDB(t)
	s := gs.New(db, "test")
	now := time.Now().UTC()
	rec := &gptdomain.Receipt{
		Provider:        "epay",
		MerchantAccount: "M1",
		ChannelTradeNo:  "T-CAS",
		Amount:          money.FromDecimal(decimal.RequireFromString("100.00")),
		Currency:        "CNY",
		Disposition:     gptdomain.ReceiptDispositionPendingEvidence,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.CreateReceipt(rec); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&gptdomain.Receipt{}).Where("id = ?", rec.ID).
		Update("disposition", gptdomain.ReceiptDispositionException).Error; err != nil {
		t.Fatal(err)
	}
	paymentID, orderID := uint(7), uint(9)
	target := &gptdomain.Receipt{
		Disposition:        gptdomain.ReceiptDispositionAttributed,
		PaymentID:          &paymentID,
		OrderID:            &orderID,
		FulfillmentOrderID: &orderID,
		UpdatedAt:          now,
	}
	ok, err := s.PromotePendingReceipt(rec.ID, target)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("promoted a row that already left pending_evidence")
	}
	var kept gptdomain.Receipt
	if err := db.First(&kept, rec.ID).Error; err != nil {
		t.Fatal(err)
	}
	if kept.Disposition != gptdomain.ReceiptDispositionException || kept.PaymentID != nil {
		t.Fatalf("settled row overwritten: disposition=%s payment=%v", kept.Disposition, kept.PaymentID)
	}
}

// 留痕目标行不存在时必须报错让调用方回滚，而不是静默成功（缺陷 N10 观察 O3）。
func TestReAuditRecordReceiptAmountConflictRequiresExistingRow(t *testing.T) {
	db := setupRechargeSchemaDB(t)
	s := gs.New(db, "test")
	if err := s.RecordReceiptAmountConflict(0, money.FromDecimal(decimal.RequireFromString("99.00")), "callback/ref", time.Now().UTC()); err == nil {
		t.Fatal("empty receipt id must be rejected")
	}
	if err := s.RecordReceiptAmountConflict(4242, money.FromDecimal(decimal.RequireFromString("99.00")), "callback/ref", time.Now().UTC()); err == nil {
		t.Fatal("missing receipt row must fail instead of silently succeeding")
	}
}

// seedRefundHistoryReceipt 造一条可认领的异常款收款行，供 N15 历史流水用例复用。
func seedRefundHistoryReceipt(t *testing.T, db *gorm.DB, store *gs.Store, tradeNo string) *gptdomain.Receipt {
	t.Helper()
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	rec := &gptdomain.Receipt{
		Provider:        "epay",
		MerchantAccount: "merchant-001",
		ChannelTradeNo:  tradeNo,
		GatewayOrderNo:  "RGP-GW-" + tradeNo,
		Amount:          money.FromDecimal(decimal.RequireFromString("50.00")),
		Currency:        "CNY",
		Disposition:     gptdomain.ReceiptDispositionException,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := store.CreateReceipt(rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// TestReAuditRefundHistoryKeepsTerminationAfterReclaim 缺陷 N15 存储层验收：终止核实后
// 再次认领，只追加新请求，**不得**抹掉上一次的终止标记 / 终止依据 / 核验证据；历史累计
// 三段事实（claim → resolve_unpaid → claim），任何一段都不能被后一次覆盖。
func TestReAuditRefundHistoryKeepsTerminationAfterReclaim(t *testing.T) {
	db := setupRechargeSchemaDB(t)
	store := gs.New(db, "test")
	rec := seedRefundHistoryReceipt(t, db, store, "T-HIST-1")

	t1 := time.Date(2026, 12, 25, 9, 1, 0, 0, time.UTC)
	ok, err := store.ClaimReceiptRefund(rec, "RF-1", "alice", 11, t1)
	if err != nil || !ok {
		t.Fatalf("first claim failed: ok=%v err=%v", ok, err)
	}
	var claimed gptdomain.Receipt
	if err := db.First(&claimed, rec.ID).Error; err != nil {
		t.Fatal(err)
	}
	proof := gptcontract.RefundProof{
		RefundRequestNo:   "RF-1",
		OperatorID:        11,
		OriginalTradeNo:   claimed.ChannelTradeNo,
		Amount:            claimed.Amount,
		Currency:          claimed.Currency,
		VerifiedAt:        time.Date(2026, 12, 25, 9, 2, 0, 0, time.UTC),
		EvidenceRef:       "receipt:bank/2026-12-25/01",
		ChannelTerminated: true,
		TerminationRef:    "epay/close/7788",
	}
	if err := store.ResolveUnpaidReceiptRefund(&claimed, proof, proof.VerifiedAt); err != nil {
		t.Fatalf("resolve unpaid failed: %v", err)
	}

	// 第二次认领：换一名财务接手。
	var resolved gptdomain.Receipt
	if err := db.First(&resolved, rec.ID).Error; err != nil {
		t.Fatal(err)
	}
	t3 := time.Date(2026, 12, 25, 9, 5, 0, 0, time.UTC)
	ok, err = store.ClaimReceiptRefund(&resolved, "RF-2", "bob", 22, t3)
	if err != nil || !ok {
		t.Fatalf("reclaim failed: ok=%v err=%v", ok, err)
	}
	var reclaimed gptdomain.Receipt
	if err := db.First(&reclaimed, rec.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !reclaimed.RefundChannelTerminated {
		t.Fatal("reclaim cleared refund_channel_terminated: last termination fact lost")
	}
	if reclaimed.RefundTerminationRef != "epay/close/7788" {
		t.Fatalf("reclaim cleared termination ref: %q", reclaimed.RefundTerminationRef)
	}
	if reclaimed.RefundEvidenceRef != "receipt:bank/2026-12-25/01" {
		t.Fatalf("reclaim cleared evidence ref: %q", reclaimed.RefundEvidenceRef)
	}
	if reclaimed.RefundVerifiedAt == nil || !reclaimed.RefundVerifiedAt.Equal(proof.VerifiedAt) {
		t.Fatalf("reclaim cleared verified_at: %v", reclaimed.RefundVerifiedAt)
	}
	if reclaimed.RefundRequestNo == nil || *reclaimed.RefundRequestNo != "RF-2" {
		t.Fatalf("new request not recorded: %v", reclaimed.RefundRequestNo)
	}

	var facts []map[string]any
	if err := json.Unmarshal([]byte(reclaimed.RefundHistory), &facts); err != nil {
		t.Fatalf("history is not valid json: %v (%s)", err, reclaimed.RefundHistory)
	}
	if len(facts) != 3 {
		t.Fatalf("want 3 appended facts, got %d: %s", len(facts), reclaimed.RefundHistory)
	}
	wantActions := []string{"claim", "resolve_unpaid", "claim"}
	for i, want := range wantActions {
		if got := facts[i]["action"]; got != want {
			t.Fatalf("fact[%d].action = %v, want %s", i, got, want)
		}
	}
	if facts[2]["request_no"] != "RF-2" || facts[0]["request_no"] != "RF-1" {
		t.Fatalf("history lost request identity: %s", reclaimed.RefundHistory)
	}
	if facts[1]["termination_ref"] != "epay/close/7788" || facts[1]["channel_terminated"] != true {
		t.Fatalf("history lost termination evidence: %s", reclaimed.RefundHistory)
	}
}

// TestReAuditRefundHistoryRecordsHandoff 缺陷 N15 存储层验收：两名财务交接——A 认领、
// B 核验落账时，历史必须同时留下"认领人 A"和"核验人 B"，不能只剩最后一次经办人。
func TestReAuditRefundHistoryRecordsHandoff(t *testing.T) {
	db := setupRechargeSchemaDB(t)
	store := gs.New(db, "test")
	rec := seedRefundHistoryReceipt(t, db, store, "T-HIST-2")

	claimAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	ok, err := store.ClaimReceiptRefund(rec, "RF-HANDOFF", "alice", 11, claimAt)
	if err != nil || !ok {
		t.Fatalf("claim failed: ok=%v err=%v", ok, err)
	}
	var claimed gptdomain.Receipt
	if err := db.First(&claimed, rec.ID).Error; err != nil {
		t.Fatal(err)
	}
	refundNo := "EPAY-RF-9001"
	proof := gptcontract.RefundProof{
		RefundRequestNo: "RF-HANDOFF",
		OperatorID:      22, // bob 核验
		OriginalTradeNo: claimed.ChannelTradeNo,
		Amount:          claimed.Amount,
		Currency:        claimed.Currency,
		VerifiedAt:      time.Date(2026, 12, 25, 10, 3, 0, 0, time.UTC),
		ChannelRefundNo: &refundNo,
		EvidenceRef:     "receipt:bank/2026-12-25/02",
	}
	if err := store.ConfirmReceiptRefund(&claimed, proof, proof.VerifiedAt); err != nil {
		t.Fatalf("confirm failed: %v", err)
	}
	var settled gptdomain.Receipt
	if err := db.First(&settled, rec.ID).Error; err != nil {
		t.Fatal(err)
	}
	if settled.Disposition != gptcontract.ReceiptDispositionRefunded {
		t.Fatalf("disposition = %s, want refunded", settled.Disposition)
	}
	var facts []struct {
		Action       string `json:"action"`
		OperatorID   uint   `json:"operator_id"`
		VerifiedBy   uint   `json:"verified_by"`
		ChannelNoRef string `json:"channel_refund_no"`
	}
	if err := json.Unmarshal([]byte(settled.RefundHistory), &facts); err != nil {
		t.Fatalf("history is not valid json: %v (%s)", err, settled.RefundHistory)
	}
	if len(facts) != 2 {
		t.Fatalf("want 2 facts (claim+confirm), got %d: %s", len(facts), settled.RefundHistory)
	}
	if facts[0].Action != "claim" || facts[0].OperatorID != 11 {
		t.Fatalf("claim fact lost operator: %+v", facts[0])
	}
	if facts[1].Action != "confirm" || facts[1].OperatorID != 11 || facts[1].VerifiedBy != 22 {
		t.Fatalf("confirm fact lost handoff (claimer=%d verifier=%d): %+v", facts[1].OperatorID, facts[1].VerifiedBy, facts[1])
	}
	if facts[1].ChannelNoRef != refundNo {
		t.Fatalf("confirm fact lost channel refund no: %+v", facts[1])
	}
}

// TestReviewS01StoreCASRefusesMarkedConflictRow 缺陷 1A 复审补例（F1）：读取侧硬闸与 DB 级
// 条件更新是两道互不替代的闸，必须各自被用例独立钉住。本用例绕开 ApplyRechargeReceipt 的
// 读取闸，直接在一条"已落证据冲突标记"的待核行上尝试转正与转异常，断言两次 CAS 都返回
// 0 行、行不被改写、归属仍为空——仓储层任一处丢掉 audit_reason NOT LIKE 双保险时本用例必红。
func TestReviewS01StoreCASRefusesMarkedConflictRow(t *testing.T) {
	db := setupRechargeSchemaDB(t)
	s := gs.New(db, "test")
	now := time.Now().UTC()
	rec := &gptdomain.Receipt{
		Provider:        "epay",
		MerchantAccount: "M1",
		ChannelTradeNo:  "T-MARKED",
		Amount:          money.FromDecimal(decimal.RequireFromString("100.00")),
		Currency:        "CNY",
		Disposition:     gptdomain.ReceiptDispositionPendingEvidence,
		AuditReason:     "audit_ip_evidence_absent",
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.CreateReceipt(rec); err != nil {
		t.Fatal(err)
	}
	conflictAmount := money.FromDecimal(decimal.RequireFromString("100.00"))
	hit, err := s.MarkPendingReceiptConflict(rec.ID, &gptdomain.Receipt{
		AuditReason:         "audit_ip_evidence_absent -> " + gptdomain.ReceiptAuditReasonEvidenceConflict,
		ConflictAmount:      &conflictAmount,
		ConflictEvidenceRef: "callback/gw:T-MARKED/" + now.Format(time.RFC3339),
		UpdatedAt:           now,
	})
	if err != nil || !hit {
		t.Fatalf("first mark must hit: hit=%v err=%v", hit, err)
	}
	paymentID, orderID := uint(7), uint(9)
	ok, err := s.PromotePendingReceipt(rec.ID, &gptdomain.Receipt{
		Disposition:        gptdomain.ReceiptDispositionAttributed,
		PaymentID:          &paymentID,
		OrderID:            &orderID,
		FulfillmentOrderID: &orderID,
		UpdatedAt:          now,
	})
	if err != nil || ok {
		t.Fatalf("marked row must not be promoted to attributed: ok=%v err=%v", ok, err)
	}
	ok, err = s.PromotePendingReceiptToException(rec.ID, &gptdomain.Receipt{
		Disposition: gptdomain.ReceiptDispositionException,
		PaymentID:   &paymentID,
		OrderID:     &orderID,
		UpdatedAt:   now,
	})
	if err != nil || ok {
		t.Fatalf("marked row must not be promoted to exception: ok=%v err=%v", ok, err)
	}
	var kept gptdomain.Receipt
	if err := db.First(&kept, rec.ID).Error; err != nil {
		t.Fatal(err)
	}
	if kept.Disposition != gptdomain.ReceiptDispositionPendingEvidence || kept.PaymentID != nil ||
		kept.OrderID != nil || kept.FulfillmentOrderID != nil || kept.ChannelTradeNo != "T-MARKED" ||
		!strings.Contains(kept.AuditReason, gptdomain.ReceiptAuditReasonEvidenceConflict) {
		t.Fatalf("marked row rewritten by a refused CAS: %+v", kept)
	}
}

// TestReviewS01MarkConflictIsIdempotent 缺陷 1A 复审补例（F2）：同一行二次落标必须 0 行，
// 且第一次的差异金额与来源不被后来的证据覆盖——幂等守卫若被去掉，最后到的那份矛盾证据会
// 悄悄冲掉第一份留痕，人工复核看到的金额与来源就是错的。
func TestReviewS01MarkConflictIsIdempotent(t *testing.T) {
	db := setupRechargeSchemaDB(t)
	s := gs.New(db, "test")
	now := time.Now().UTC()
	rec := &gptdomain.Receipt{
		Provider:        "epay",
		MerchantAccount: "M1",
		ChannelTradeNo:  "T-TWICE",
		Amount:          money.FromDecimal(decimal.RequireFromString("100.00")),
		Currency:        "CNY",
		Disposition:     gptdomain.ReceiptDispositionPendingEvidence,
		AuditReason:     "audit_ip_evidence_absent",
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.CreateReceipt(rec); err != nil {
		t.Fatal(err)
	}
	first := money.FromDecimal(decimal.RequireFromString("100.00"))
	firstRef := "callback/gw:T-TWICE/" + now.Format(time.RFC3339)
	if hit, err := s.MarkPendingReceiptConflict(rec.ID, &gptdomain.Receipt{
		AuditReason:         "audit_ip_evidence_absent -> " + gptdomain.ReceiptAuditReasonEvidenceConflict,
		ConflictAmount:      &first,
		ConflictEvidenceRef: firstRef,
		UpdatedAt:           now,
	}); err != nil || !hit {
		t.Fatalf("first mark must hit: hit=%v err=%v", hit, err)
	}
	second := money.FromDecimal(decimal.RequireFromString("90.00"))
	hit, err := s.MarkPendingReceiptConflict(rec.ID, &gptdomain.Receipt{
		AuditReason:         "audit_ip_evidence_absent -> " + gptdomain.ReceiptAuditReasonEvidenceConflict,
		ConflictAmount:      &second,
		ConflictEvidenceRef: "query/gw:T-TWICE/" + now.Add(time.Minute).Format(time.RFC3339),
		UpdatedAt:           now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if hit {
		t.Fatal("second mark must not hit an already-marked row")
	}
	var kept gptdomain.Receipt
	if err := db.First(&kept, rec.ID).Error; err != nil {
		t.Fatal(err)
	}
	if kept.ConflictAmount == nil || kept.ConflictAmount.String() != "100.00" ||
		kept.ConflictEvidenceRef != firstRef {
		t.Fatalf("second mark overwrote first evidence: amount=%v ref=%q", kept.ConflictAmount, kept.ConflictEvidenceRef)
	}
}

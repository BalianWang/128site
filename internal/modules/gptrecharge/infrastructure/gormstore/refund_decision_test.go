package gormstore_test

import (
	"fmt"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupRefundDecisionDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_refund_decision_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}))
	return db
}

func seedDecisionFixture(t *testing.T, db *gorm.DB, childID uint, frozenReason string, receiptDisposition string) (*gptdomain.Task, *gptdomain.Receipt) {
	t.Helper()
	now := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	task := &gptdomain.Task{
		TenantID:      "t1",
		ChildOrderID:  childID,
		RequestKey:    fmt.Sprintf("req-decision-%d", childID),
		Status:        gptdomain.StatusManualReview,
		FrozenReason:  frozenReason,
		Reason:        frozenReason,
		Version:       2,
		AttemptNo:     1,
		BrowserDigest: "digest",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	require.NoError(t, gptgormstore.New(db, "").CreateTask(task))
	receipt := &gptdomain.Receipt{
		Provider:        "epay",
		MerchantAccount: "merchant-001",
		ChannelTradeNo:  fmt.Sprintf("TRADE-%d", childID),
		GatewayOrderNo:  "GW-1",
		Amount:          money.FromDecimal(decimal.NewFromInt(100)),
		Currency:        "CNY",
		Disposition:     receiptDisposition,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	require.NoError(t, gptgormstore.New(db, "").CreateReceipt(receipt))
	return task, receipt
}

// 快照版本已被并发推进：登记必须按预期版本拒绝，不得用重读后的版本覆盖经办人看到的版本。
func TestRecordRefundDecisionRejectsStaleVersion(t *testing.T) {
	db := setupRefundDecisionDB(t)
	store := gptgormstore.New(db, "")
	task, receipt := seedDecisionFixture(t, db, 9101, "failure_business_rejected", gptdomain.ReceiptDispositionAttributed)

	require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
		Update("version", 3).Error)

	ok, err := store.RecordRefundDecision(task, receipt.ID, "ev", "admin:7", time.Now().UTC())
	require.NoError(t, err)
	require.False(t, ok, "stale snapshot must not record a decision")

	var verdicts int64
	db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", task.ID, "refund_decision").Count(&verdicts)
	require.Zero(t, verdicts)
}

// 收款行已冲正 / 非 attributed：存在未解决冲正事实，不得登记裁决。
func TestRecordRefundDecisionRejectsBlockedReceipt(t *testing.T) {
	for _, disposition := range []string{
		gptcontract.ReceiptDispositionReversed,
		gptcontract.ReceiptDispositionPartialReversed,
		gptdomain.ReceiptDispositionException,
	} {
		db := setupRefundDecisionDB(t)
		store := gptgormstore.New(db, "")
		task, receipt := seedDecisionFixture(t, db, 9102, "failure_business_rejected", disposition)
		ok, err := store.RecordRefundDecision(task, receipt.ID, "ev", "admin:7", time.Now().UTC())
		require.NoError(t, err)
		require.False(t, ok, "disposition %s must block decision", disposition)
	}
}

// 干净的白名单失败冻结 + attributed 收款行：登记成功，绑定当前版本与代次。
func TestRecordRefundDecisionAcceptsCleanEligible(t *testing.T) {
	db := setupRefundDecisionDB(t)
	store := gptgormstore.New(db, "")
	task, receipt := seedDecisionFixture(t, db, 9103, "failure_business_rejected", gptdomain.ReceiptDispositionAttributed)

	ok, err := store.RecordRefundDecision(task, receipt.ID, "ev", "admin:7", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)

	decision, err := store.LatestRefundDecision(task.ID)
	require.NoError(t, err)
	require.NotNil(t, decision)
	require.Equal(t, receipt.ID, decision.ReceiptID)
	require.Equal(t, task.Version, decision.Version)
	require.Equal(t, task.AttemptNo, decision.AttemptNo)
}

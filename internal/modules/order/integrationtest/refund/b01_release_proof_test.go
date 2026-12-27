package refund_test

import (
	"testing"
	"time"

	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// B01 回归：退款确认后回池的预留卡必须有未耗证明。三情形：
//  (a) 从未外发且记录完整 → 可回池；
//  (b) 同尝试受控失败证据证明上游未受理，且无其它尝试用本卡外发 → 可回池；
//  (c) 其余一切（已外发但无证、证据属于其它尝试、其它尝试外发过、记录不自洽）→
//      不释放，保持预占并隔离，登记受控原因 token 供对账 / 人工跟进。

func seedFailureEvidenceEvent(t *testing.T, db *gorm.DB, taskID uint, attemptNo int, httpStatus, code int) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	event := &gptdomain.Event{
		TaskID:            taskID,
		AttemptNo:         attemptNo,
		Event:             string(gptdomain.StatusManualReview),
		EvidenceRef:       "merchant rejected: status=400 code=42200",
		FailureHTTPStatus: httpStatus,
		FailureCode:       code,
		At:                now,
	}
	if err := db.Create(event).Error; err != nil {
		t.Fatalf("seed failure evidence event failed: %v", err)
	}
}

func seedOutboundEvidenceEvent(t *testing.T, db *gorm.DB, taskID uint, attemptNo int, upstreamUUID string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	event := &gptdomain.Event{
		TaskID:      taskID,
		AttemptNo:   attemptNo,
		Event:       "accepted_evidence",
		EvidenceRef: upstreamUUID,
		At:          now,
	}
	if err := db.Create(event).Error; err != nil {
		t.Fatalf("seed outbound evidence event failed: %v", err)
	}
}

func loadCard(t *testing.T, db *gorm.DB, id uint) *cardsecretdomain.Secret {
	t.Helper()
	var card cardsecretdomain.Secret
	if err := db.First(&card, id).Error; err != nil {
		t.Fatalf("reload card failed: %v", err)
	}
	return &card
}

func TestB01RefundReleaseRequiresUnconsumedProof(t *testing.T) {
	t.Run("never_outbound_records_self_consistent_releases", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-B01-A")
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		after := loadCard(t, db, card.ID)
		if after.Status != cardsecretdomain.StatusAvailable {
			t.Fatalf("case (a) 从未外发卡状态=%s, want available", after.Status)
		}
		if after.OrderID != nil || after.ReservedAt != nil {
			t.Fatalf("case (a) 占用未清除: order_id=%v reserved_at=%v", after.OrderID, after.ReservedAt)
		}
	})

	t.Run("outbound_without_proof_keeps_hold_and_quarantines", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		// 已领取并外发过意图（幂等键落库），但没有任何受控未受理证据。
		idemKey := "idem-b01-no-proof"
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("idempotency_key", idemKey).Error; err != nil {
			t.Fatalf("seed idempotency key failed: %v", err)
		}
		card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-B01-B")
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		after := loadCard(t, db, card.ID)
		if after.Status != cardsecretdomain.StatusReserved {
			t.Fatalf("case (c) 缺证卡状态=%s, 必须保持 reserved", after.Status)
		}
		if after.QuarantinedAt == nil {
			t.Fatalf("case (c) 缺证卡必须隔离，禁止后续 FIFO 分配")
		}
		if after.OrderID == nil || *after.OrderID != task.ChildOrderID {
			t.Fatalf("case (c) 占用必须保留: order_id=%v", after.OrderID)
		}
		// 受控原因 token 必须落审计事件，供对账 / 人工跟进。
		var riskEvents int64
		db.Model(&gptdomain.Event{}).Where("task_id = ? AND event = ?", task.ID, "refund_hold_risk").Count(&riskEvents)
		if riskEvents == 0 {
			t.Fatalf("case (c) 必须登记受控风险原因事件")
		}
	})

	t.Run("controlled_unaccepted_evidence_releases", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		idemKey := "idem-b01-protocol"
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("idempotency_key", idemKey).Error; err != nil {
			t.Fatalf("seed idempotency key failed: %v", err)
		}
		// 同尝试受控失败证据：422 参数拒绝，上游未受理。
		seedFailureEvidenceEvent(t, db, task.ID, task.AttemptNo, 422, 42200)
		card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-B01-C")
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		after := loadCard(t, db, card.ID)
		if after.Status != cardsecretdomain.StatusAvailable {
			t.Fatalf("case (b) 有未耗证明卡状态=%s, want available", after.Status)
		}
	})

	t.Run("evidence_belongs_to_other_attempt_keeps_hold", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		// 当前代次推进到 1，证据落在旧代次 0。
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("attempt_no", 1).Error; err != nil {
			t.Fatalf("seed attempt no failed: %v", err)
		}
		seedFailureEvidenceEvent(t, db, task.ID, 0, 422, 42200)
		card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-B01-D")
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		after := loadCard(t, db, card.ID)
		if after.Status != cardsecretdomain.StatusReserved {
			t.Fatalf("跨代次证据卡状态=%s, 必须保持 reserved", after.Status)
		}
		if after.QuarantinedAt == nil {
			t.Fatalf("跨代次证据卡必须隔离")
		}
	})

	t.Run("other_attempt_outbound_keeps_hold", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("attempt_no", 1).Error; err != nil {
			t.Fatalf("seed attempt no failed: %v", err)
		}
		seedFailureEvidenceEvent(t, db, task.ID, 1, 422, 42200)
		// 旧代次曾受理过本单（上游单号留证）：本卡可能已被旧代次消耗，禁止回池。
		seedOutboundEvidenceEvent(t, db, task.ID, 0, "upstream-uuid-legacy")
		card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-B01-E")
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		after := loadCard(t, db, card.ID)
		if after.Status != cardsecretdomain.StatusReserved {
			t.Fatalf("旧代次外发卡状态=%s, 必须保持 reserved", after.Status)
		}
		if after.QuarantinedAt == nil {
			t.Fatalf("旧代次外发卡必须隔离")
		}
	})

	t.Run("risk_card_not_releasable_by_fifo", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			PaymentAmount: decimal.NewFromInt(100),
			ReceiptAmount: decimal.NewFromInt(100),
		})
		idemKey := "idem-b01-fifo"
		if err := db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
			Update("idempotency_key", idemKey).Error; err != nil {
			t.Fatalf("seed idempotency key failed: %v", err)
		}
		card := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		proof := refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-B01-F")
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, proof); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		after := loadCard(t, db, card.ID)
		if after.QuarantinedAt == nil {
			t.Fatalf("缺证卡必须已隔离")
		}
		cardStore := cardsecretgormstore.NewRechargeStore(db)
		releasable, err := cardStore.ListReleasableReservedByChildOrderID(task.ChildOrderID)
		if err != nil {
			t.Fatalf("list releasable failed: %v", err)
		}
		for _, c := range releasable {
			if c.ID == card.ID {
				t.Fatalf("隔离卡不得出现在可外发预留列表中")
			}
		}
	})
}

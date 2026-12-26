package refund_test

import (
	"errors"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	g "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func TestReAuditRefundOldGrant(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, r, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{TaskStatus: g.StatusAwaitingAuth, GrantRef: "old-preview", PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	if err := db.Model(task).Updates(map[string]any{"challenge_digest": "prior", "challenge_expires_at": time.Now().Add(time.Minute), "grant_expires_at": time.Now().Add(time.Minute), "target_account_id": "acct", "target_digest": "target"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.BeginRefund(r.ID, 7); err != nil {
		t.Fatal(err)
	}
	proof := refundProofFor(loadReceipt(t, db, r.ID), 7, decimal.NewFromInt(100), "")
	proof.ChannelTerminated = true
	proof.TerminationRef = "stopped"
	if err := fx.svc.ResolveUnpaidRefund(r.ID, 7, proof); err != nil {
		t.Fatal(err)
	}
	after := loadTask(t, db, task.ID)
	if after.GrantRefCiphertext != "" || after.ChallengeDigest != nil {
		t.Errorf("old grant or challenge survived, status=%s", after.Status)
	}
}
func TestReAuditReversalReplay(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, r, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{TaskStatus: g.StatusQueued, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	for _, amount := range []int64{20, 100} {
		proof := refundProofFor(r, 7, decimal.NewFromInt(amount), "REV-1")
		err := fx.svc.RecordReversal(r.ID, 7, proof)
		if amount == 20 && err != nil {
			t.Fatal(err)
		}
		if amount == 100 && err == nil {
			t.Error("same reversal reference accepted with changed amount")
		}
	}
}

func TestReAuditUnsubmittedGeneration(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, r, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{TaskStatus: g.StatusAwaitingAuth, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	if err := db.Model(task).Update("attempt_no", 1).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.BeginRefund(r.ID, 7); err != nil {
		t.Fatal(err)
	}
	proof := refundProofFor(loadReceipt(t, db, r.ID), 7, decimal.NewFromInt(100), "")
	proof.ChannelTerminated = true
	proof.TerminationRef = "stopped"
	if err := fx.svc.ResolveUnpaidRefund(r.ID, 7, proof); err != nil {
		t.Fatal(err)
	}
	after := loadTask(t, db, task.ID)
	if after.Status != g.StatusAwaitingAuth {
		t.Errorf("unsubmitted generation status=%s uuid=%v", after.Status, after.UpstreamUUID)
	}
}

// TestReAuditReversalRecordsFacts 缺陷 N07 加固：外部部分冲正必须把扣回金额落独立列、
// 与脱敏依据和核验人一起留痕；同号同金额是幂等重放（不重复登记、不改金额）；
// 同号换金额属异事实，必须报冲突而不是静默成功。
func TestReAuditReversalRecordsFacts(t *testing.T) {
	db := setupRechargeRefundDB(t)
	fx := newRechargeRefundFixture(t, db)
	_, r, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{TaskStatus: g.StatusAwaitingAuth, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100)})
	if err := fx.svc.RecordReversal(r.ID, 7, refundProofFor(r, 7, decimal.NewFromInt(20), "REV-9")); err != nil {
		t.Fatalf("record partial reversal: %v", err)
	}
	after := loadReceipt(t, db, r.ID)
	if after.Disposition != gptcontract.ReceiptDispositionPartialReversed {
		t.Fatalf("disposition = %s, want partial_reversed", after.Disposition)
	}
	if after.ReversalAmount == nil || !after.ReversalAmount.Decimal.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("recorded clawback = %v, want 20", after.ReversalAmount)
	}
	if after.RefundEvidenceRef == "" {
		t.Fatal("reversal evidence reference must be persisted")
	}
	if after.RefundVerifiedBy == nil || *after.RefundVerifiedBy != 7 {
		t.Fatalf("reversal operator = %v, want 7", after.RefundVerifiedBy)
	}
	if after.RefundVerifiedAt == nil {
		t.Fatal("reversal verification time must be persisted")
	}
	// 同一笔的重复通知：幂等返回成功，且不按第二次金额改写账本。
	if err := fx.svc.RecordReversal(r.ID, 7, refundProofFor(r, 7, decimal.NewFromInt(20), "REV-9")); err != nil {
		t.Fatalf("replay of identical reversal must be idempotent: %v", err)
	}
	if replay := loadReceipt(t, db, r.ID); replay.ReversalAmount == nil ||
		!replay.ReversalAmount.Decimal.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("replay rewrote clawback: %v", replay.ReversalAmount)
	}
	// 同号换金额：必须报冲突，交人工对账。
	err := fx.svc.RecordReversal(r.ID, 7, refundProofFor(r, 7, decimal.NewFromInt(30), "REV-9"))
	if !errors.Is(err, gptcontract.ErrRefundReversalConflict) {
		t.Fatalf("same refund no with other amount = %v, want ErrRefundReversalConflict", err)
	}
	if conflict := loadReceipt(t, db, r.ID); conflict.ReversalAmount == nil ||
		!conflict.ReversalAmount.Decimal.Equal(decimal.NewFromInt(20)) {
		t.Fatalf("conflict rewrote clawback: %v", conflict.ReversalAmount)
	}
}

// 退款确认后的回池必须看见被隔离的占卡：把"有占卡但被隔离"当成无占卡会让隔离卡
// 永久挂在已退款子单上（缺陷 N14）；"隔离 + 正常"两张属存量不一致，必须整单跳过回池
// 并告警，而不是把两张误判成唯一一张后只放一张。
func TestReAuditRefundReleaseHandlesQuarantinedHold(t *testing.T) {
	t.Run("only_quarantined", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			TaskStatus: g.StatusAwaitingAuth, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100),
		})
		hold := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)
		quarantineRefundHold(t, db, hold.ID)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-N14-1")); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		after := loadHold(t, db, hold.ID)
		if after.Status != cardsecretdomain.StatusAvailable {
			t.Fatalf("quarantined hold status = %s, want available (released)", after.Status)
		}
		if after.OrderID != nil {
			t.Fatalf("released hold must drop order_id, got %d", *after.OrderID)
		}
		if after.QuarantinedAt == nil {
			t.Fatal("released hold must keep its quarantine marker: 回池不等于可售")
		}
	})

	t.Run("quarantined_plus_normal", func(t *testing.T) {
		db := setupRechargeRefundDB(t)
		fx := newRechargeRefundFixture(t, db)
		_, receipt, task := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
			TaskStatus: g.StatusAwaitingAuth, PaymentAmount: decimal.NewFromInt(100), ReceiptAmount: decimal.NewFromInt(100),
		})
		hold := seedRechargeHold(t, db, task.ChildOrderID, cardsecretdomain.StatusReserved)
		quarantineRefundHold(t, db, hold.ID)
		// 第二张卡只挂占卡关系、不再造第二条订单明细：否则会先撞上"明细形态异常"分支
		// （skip_shape），多卡守卫根本走不到（复审观察 1）。
		extra := seedExtraReservedHold(t, db, task.ChildOrderID, *hold)

		if _, err := fx.svc.BeginRefund(receipt.ID, 7); err != nil {
			t.Fatalf("begin refund failed: %v", err)
		}
		if err := fx.svc.ConfirmRefund(receipt.ID, 7, refundProofFor(loadReceipt(t, db, receipt.ID), 7, decimal.NewFromInt(100), "RF-N14-2")); err != nil {
			t.Fatalf("confirm refund failed: %v", err)
		}

		// 两张都不许动：多占卡是存量不一致，误放任意一张都会掩盖对账问题。
		for _, cardID := range []uint{hold.ID, extra.ID} {
			after := loadHold(t, db, cardID)
			if after.Status != cardsecretdomain.StatusReserved {
				t.Fatalf("ambiguous multi-hold card %d status = %s, want reserved", cardID, after.Status)
			}
			if after.OrderID == nil || *after.OrderID != task.ChildOrderID {
				t.Fatalf("ambiguous multi-hold card %d must stay reserved on the child order", cardID)
			}
		}
	})
}

// seedExtraReservedHold 在同一子单上再挂一张正常占卡，但不新增订单明细：
// 用来精确命中"多卡"分支（seedRechargeHold 会额外建明细，先触发形态异常）。
func seedExtraReservedHold(t *testing.T, db *gorm.DB, childID uint, like cardsecretdomain.Secret) cardsecretdomain.Secret {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	orderID := childID
	card := cardsecretdomain.Secret{
		ProductID:  like.ProductID,
		SKUID:      like.SKUID,
		Secret:     "internal-card-ciphertext-extra",
		Status:     cardsecretdomain.StatusReserved,
		OrderID:    &orderID,
		ReservedAt: &now,
		Purpose:    cardsecretdomain.PurposeRecharge,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := db.Create(&card).Error; err != nil {
		t.Fatalf("create extra reserved card failed: %v", err)
	}
	return card
}

// quarantineRefundHold 把占卡标记为隔离（后台处置动作）。
func quarantineRefundHold(t *testing.T, db *gorm.DB, cardID uint) {
	t.Helper()
	if err := db.Model(&cardsecretdomain.Secret{}).Where("id = ?", cardID).
		Update("quarantined_at", time.Now().UTC()).Error; err != nil {
		t.Fatalf("quarantine card failed: %v", err)
	}
}

// loadHold 读回占卡当前状态。
func loadHold(t *testing.T, db *gorm.DB, cardID uint) cardsecretdomain.Secret {
	t.Helper()
	var card cardsecretdomain.Secret
	if err := db.Where("id = ?", cardID).First(&card).Error; err != nil {
		t.Fatalf("reload card %d failed: %v", cardID, err)
	}
	return card
}

// TestReAuditRefundVerifiesOriginalMerchantAndAttempt 缺陷 N15 验收：异常实收退款必须核到
// "同一笔钱"——同父单只是必要条件，还要核原商户（provider）与支付尝试（网关单号 / 尝试
// 键）。任何一项不符都必须拒绝，否则另一渠道 / 另一次尝试的支付单可以冒充本收款行的
// 退款对象，钱会退到错误的商户通道上。
func TestReAuditRefundVerifiesOriginalMerchantAndAttempt(t *testing.T) {
	type mutate func(t *testing.T, db *gorm.DB)
	cases := []struct {
		name    string
		prepare mutate
		wantErr bool
	}{
		{
			name:    "matching_identity_is_allowed",
			prepare: func(t *testing.T, db *gorm.DB) {},
		},
		{
			name: "foreign_provider_rejected",
			prepare: func(t *testing.T, db *gorm.DB) {
				if err := db.Model(&paymentdomain.Payment{}).
					Where("gateway_order_no = ?", "RGP-GW-001").
					Update("provider_type", constants.PaymentProviderEpay+"-shadow").Error; err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{
			name: "other_gateway_order_rejected",
			prepare: func(t *testing.T, db *gorm.DB) {
				if err := db.Model(&paymentdomain.Payment{}).
					Where("gateway_order_no = ?", "RGP-GW-001").
					Update("gateway_order_no", "RGP-GW-999").Error; err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{
			name: "other_attempt_key_rejected",
			prepare: func(t *testing.T, db *gorm.DB) {
				other := "RGP-GW-OTHER"
				if err := db.Model(&paymentdomain.Payment{}).
					Where("gateway_order_no = ?", "RGP-GW-001").
					Update("payment_attempt_key", &other).Error; err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{
			name: "missing_attempt_key_rejected",
			prepare: func(t *testing.T, db *gorm.DB) {
				if err := db.Model(&paymentdomain.Payment{}).
					Where("gateway_order_no = ?", "RGP-GW-001").
					Update("payment_attempt_key", nil).Error; err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupRechargeRefundDB(t)
			fx := newRechargeRefundFixture(t, db)
			_, r, _ := seedRechargeRefundScenario(t, db, seedRefundReceiptInput{
				TaskStatus:    g.StatusAwaitingAuth,
				PaymentAmount: decimal.NewFromInt(100),
				ReceiptAmount: decimal.NewFromInt(100),
				Disposition:   g.ReceiptDispositionException,
				ExceptionCode: "duplicate_paid",
			})
			tc.prepare(t, db)
			_, err := fx.svc.BeginRefund(r.ID, 7)
			if tc.wantErr {
				if !errors.Is(err, gptcontract.ErrRefundProofInvalid) {
					t.Fatalf("begin refund with foreign payment identity = %v, want ErrRefundProofInvalid", err)
				}
				if got := loadReceipt(t, db, r.ID); got.RefundRequestNo != nil {
					t.Fatalf("refused claim still wrote request no: %v", *got.RefundRequestNo)
				}
				return
			}
			if err != nil {
				t.Fatalf("begin refund on matching identity failed: %v", err)
			}
			if got := loadReceipt(t, db, r.ID); got.RefundRequestNo == nil {
				t.Fatal("matching identity must be claimable")
			}
		})
	}
}

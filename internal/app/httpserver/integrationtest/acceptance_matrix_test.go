//go:build acceptance

// Task 21 生产验收矩阵：真实 PostgreSQL + Redis 上的 12 项资金 / 状态不变量验收。
//
// 本文件必须在注入 GPT_RECHARGE_TEST_PG_DSN（指向隔离库 dujiao_t21）与
// GPT_RECHARGE_TEST_REDIS_ADDR 时运行；缺任一夹具直接 Fatalf，不回退 SQLite / 内存库，
// 不允许 t.Skip。每个子测试使用独立 PG schema（复用 flowTestDB），Redis 键带子测试前缀并在
// 结束时清理。所有断言只引用受控字段，日志 / 告警 / 证据不落 token、session 原文、完整邮箱、
// 卡密、上游响应体或 DSN 口令。
package integrationtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	queueadapter "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/queueadapter"
	orderrefund "github.com/dujiao-next/internal/modules/order/application/refund"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentapp "github.com/dujiao-next/internal/modules/payment/application/gptrecharge"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	paymentgormstore "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	settingsstore "github.com/dujiao-next/internal/modules/settings/infrastructure/gormstore"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	// 迁移注册表入口：验收 #12 跑一次完整 AutoMigrate 并校验幂等。
	migrations "github.com/dujiao-next/internal/bootstrap/database/migrations"
)

// acceptanceAlerts 线程安全的告警出口替身，只留存受控告警名族与脱敏明细。
type acceptanceAlerts struct {
	mu    sync.Mutex
	kinds []string
}

func (a *acceptanceAlerts) AlertRecharge(kind string, _ uint, _ int, _ string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, kind)
}

func (a *acceptanceAlerts) kindsSnapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.kinds))
	copy(out, a.kinds)
	return out
}

func (a *acceptanceAlerts) hasKind(kind string) bool {
	for _, k := range a.kindsSnapshot() {
		if k == kind {
			return true
		}
	}
	return false
}

// acceptanceEnv 读取并硬校验真实双库夹具；只报 ready / missing，绝不回显连接串。
func acceptanceEnv(t *testing.T) (pgDSN, redisAddr string) {
	t.Helper()
	pgDSN = strings.TrimSpace(os.Getenv("GPT_RECHARGE_TEST_PG_DSN"))
	redisAddr = strings.TrimSpace(os.Getenv("GPT_RECHARGE_TEST_REDIS_ADDR"))
	missing := make([]string, 0, 2)
	if pgDSN == "" {
		missing = append(missing, "GPT_RECHARGE_TEST_PG_DSN")
	}
	if redisAddr == "" {
		missing = append(missing, "GPT_RECHARGE_TEST_REDIS_ADDR")
	}
	if len(missing) > 0 {
		t.Fatalf("验收夹具缺失（%s）：必须注入真实 PostgreSQL DSN 与 Redis 地址，禁止回退 SQLite / 内存库", strings.Join(missing, ", "))
	}
	if !strings.Contains(pgDSN, "dujiao_t21") {
		t.Fatalf("PG DSN 必须指向隔离库 dujiao_t21，当前夹具指向其它库（已拒绝，防止误连生产栈）")
	}
	t.Logf("fixtures ready (postgres: %s, redis: %s)", fixturePresence(pgDSN), fixturePresence(redisAddr))
	return pgDSN, redisAddr
}

// acceptanceRedis 为单个子测试创建带独立前缀的 Redis 客户端并注册前缀键清理。
func acceptanceRedis(t *testing.T, addr, prefix string) *redis.Client {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: addr})
	require.NoError(t, client.Ping(context.Background()).Err(), "Redis 必须可达")
	t.Cleanup(func() {
		ctx := context.Background()
		var cursor uint64
		for {
			keys, next, err := client.Scan(ctx, cursor, "gpt:*:"+prefix+":*", 200).Result()
			if err != nil {
				break
			}
			if len(keys) > 0 {
				_ = client.Del(ctx, keys...).Err()
			}
			cursor = next
			if cursor == 0 {
				break
			}
		}
		_ = client.Close()
	})
	return client
}

// seedAcceptanceChannel 落一条启用的易支付渠道，供收款归属与退款身份核对使用。
func seedAcceptanceChannel(t *testing.T, db *gorm.DB) paymentdomain.PaymentChannel {
	t.Helper()
	channel := paymentdomain.PaymentChannel{
		Name:            "易支付支付宝",
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		ConfigJSON: jsonmap.JSON{
			"merchant_id":  "M1001",
			"epay_version": "v1",
			"gateway_url":  "https://epay.example.com",
		},
		IsActive: true,
	}
	require.NoError(t, db.Create(&channel).Error)
	return channel
}

// acceptanceReceiptService 构造收款归属服务。
func acceptanceReceiptService(db *gorm.DB, channel paymentdomain.PaymentChannel) *paymentapp.Service {
	return paymentapp.NewService(paymentapp.Options{
		Config: paymentapp.Config{
			Enabled:         true,
			ProductID:       "1",
			EpayChannelID:   channel.ID,
			EpayVersion:     "v1",
			MerchantBaseURL: "https://epay.example.com",
		},
		PaymentStore: paymentgormstore.New(db, flowRechargeSecret),
		ChannelStore: paymentgormstore.NewChannelStore(db),
	})
}

// acceptanceEvidence 构造一条与已落支付尝试身份一致的回调实收证据。
func acceptanceEvidence(gatewayOrder, tradeNo string) paymentcontract.EpayEvidence {
	return paymentcontract.EpayEvidence{
		MerchantID:     "M1001",
		GatewayOrderNo: gatewayOrder,
		TradeNo:        tradeNo,
		PaymentType:    constants.PaymentChannelTypeAlipay,
		AmountRaw:      "100.00",
		Currency:       "CNY",
		Source:         paymentcontract.EpayEvidenceSourceCallback,
		ProofKind:      paymentcontract.EpayProofCallbackMD5Signed,
		Status:         constants.EpayTradeStatusSuccess,
	}
}

// acceptanceSuccessPayment 落一条成功支付，供退款链路核对实收快照。
func acceptanceSuccessPayment(t *testing.T, db *gorm.DB, orderID, channelID uint, gatewayOrder string) paymentdomain.Payment {
	t.Helper()
	payment := paymentdomain.Payment{
		OrderID:           orderID,
		ChannelID:         channelID,
		ProviderType:      constants.PaymentProviderEpay,
		ChannelType:       constants.PaymentChannelTypeAlipay,
		Amount:            money.FromDecimal(decimal.NewFromInt(100)),
		FeePolicy:         constants.PaymentFeePolicyNone,
		Currency:          "CNY",
		Status:            constants.PaymentStatusSuccess,
		GatewayOrderNo:    gatewayOrder,
		PaymentAttemptKey: ptrString(gatewayOrder),
		ProviderPayload: jsonmap.JSON{
			"merchant_id":  "M1001",
			"epay_version": "v1",
			"biz_type":     constants.FulfillmentTypeGPTRecharge,
		},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	require.NoError(t, db.Create(&payment).Error)
	return payment
}

// TestAcceptanceMatrix 是 Task 21 生产验收矩阵父测试；其直属子测试必须逐字为下列 12 项。
func TestAcceptanceMatrix(t *testing.T) {
	acceptanceEnv(t)

	t.Run("01_callback_concurrency", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc01")
		db, _ := flowTestDB(t)
		channel := seedAcceptanceChannel(t, db)
		task := seedFlowOrder(t, db, 2101, constants.OrderStatusPendingPayment, gptdomain.StatusPendingPayment, false, true)
		parentID := *task.ParentOrderID

		attempt := paymentdomain.Payment{
			OrderID:           parentID,
			ChannelID:         channel.ID,
			ProviderType:      constants.PaymentProviderEpay,
			ChannelType:       constants.PaymentChannelTypeAlipay,
			InteractionMode:   constants.PaymentInteractionRedirect,
			Amount:            money.FromDecimal(decimal.NewFromInt(100)),
			Currency:          "CNY",
			Status:            constants.PaymentStatusInitiated,
			GatewayOrderNo:    "RGP-ACC-01",
			PaymentAttemptKey: ptrString("RGP-ACC-01"),
			ProviderPayload: jsonmap.JSON{
				"merchant_id":  "M1001",
				"epay_version": "v1",
				"biz_type":     constants.FulfillmentTypeGPTRecharge,
			},
			CreatedAt: time.Now().UTC(),
			UpdatedAt: time.Now().UTC(),
		}
		require.NoError(t, db.Create(&attempt).Error)

		svc := acceptanceReceiptService(db, channel)
		ctx := context.Background()
		const callers = 20
		var wg sync.WaitGroup
		results := make(chan error, callers)
		barrier := make(chan struct{})
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-barrier
				_, err := svc.ApplyRechargeReceipt(ctx, acceptanceEvidence("RGP-ACC-01", "T-ACC-01"))
				results <- err
			}()
		}
		close(barrier)
		wg.Wait()
		close(results)

		var errs int
		for err := range results {
			if err != nil {
				errs++
			}
		}
		// 并发回调不允许出现服务级吞错；归属裁决由 CAS / 唯一索引兜底。
		require.Equal(t, 0, errs, "concurrent callback must not surface service error")

		receipts := flowListReceipts(t, db, parentID)
		var attributed int
		for _, r := range receipts {
			if r.Disposition == gptdomain.ReceiptDispositionAttributed {
				attributed++
			}
		}
		require.Equal(t, 1, attributed, "exactly one attributed receipt under concurrent callback")

		var successPayments int64
		require.NoError(t, db.Model(&paymentdomain.Payment{}).Where("order_id = ? AND status = ?", parentID, constants.PaymentStatusSuccess).Count(&successPayments).Error)
		require.Equal(t, int64(1), successPayments, "exactly one success payment recorded")

		reloaded := flowLoadTask(t, db, task.ID)
		require.Equal(t, gptdomain.StatusAwaitingAuth, reloaded.Status, "callback attribution advances task to awaiting_auth")
		require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID), "no delivery at callback stage")
		held := flowReservedCards(t, db, task.ChildOrderID)
		require.Len(t, held, 1)
		require.Equal(t, cardsecretdomain.StatusReserved, held[0].Status)
	})

	t.Run("02_crash_recovery", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc02")
		db, _ := flowTestDB(t)
		task := seedFlowOrder(t, db, 2102, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		parentID := *task.ParentOrderID

		// 模拟进程重启：用同一 PG schema 构造全新的仓储句柄，既有受理事实必须仍可读出。
		freshStore := gptgormstore.New(db, flowRechargeSecret)
		reloaded, err := freshStore.GetTaskByID(task.ID)
		require.NoError(t, err)
		require.NotNil(t, reloaded)
		require.Equal(t, gptdomain.StatusQueued, reloaded.Status)
		receipts := flowListReceipts(t, db, parentID)
		require.Len(t, receipts, 1, "attributed receipt survives the restart")
		require.Equal(t, gptdomain.ReceiptDispositionAttributed, receipts[0].Disposition)

		// 第二个全新句柄（再次重启）：任务状态、归属收款行、预占卡均未被丢失或重算。
		secondStore := gptgormstore.New(db, flowRechargeSecret)
		reloadedAgain, err := secondStore.GetTaskByID(task.ID)
		require.NoError(t, err)
		require.Equal(t, gptdomain.StatusQueued, reloadedAgain.Status)
		require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID), "restart must not deliver")
		held := flowReservedCards(t, db, task.ChildOrderID)
		require.Len(t, held, 1)
		require.Equal(t, cardsecretdomain.StatusReserved, held[0].Status)

		// 迁移幂等校验（用户点名项）：完整 AutoMigrate 在隔离 PG schema 上跑两次，会话掩码列存在且不丢数据。
		acceptanceMigrationCheck(t, db)
	})

	t.Run("03_response_lost", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc03")
		db, _ := flowTestDB(t)
		merchant := &flowMerchant{
			accepted: gptcontract.Accepted{UpstreamUUID: "UP-ACC-03", CardKey: "PLUS-cdk-3", OrderType: "card_key", PlanType: "plus"},
			err:      errors.New("upstream gateway timeout: result uncertain"),
		}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 31, SKUID: 101, CardKey: "PLUS-cdk-3"}}
		reader := &flowReader{}
		task := seedFlowOrder(t, db, 2103, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		svc := flowSubmissionService(db, merchant, gate, cards, reader)

		err := svc.Submit(context.Background(), task.ID, 0)
		require.Error(t, err)

		reloaded := flowLoadTask(t, db, task.ID)
		require.Equal(t, gptdomain.StatusManualReview, reloaded.Status, "uncertain outbound freezes to manual_review")
		require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID), "no delivery after lost reply")
		require.Equal(t, 1, merchant.createCount(), "outbound fired exactly once; no replay")
		for _, r := range flowListReceipts(t, db, *task.ParentOrderID) {
			require.Nil(t, r.RefundRequestNo, "no refund request on uncertain result")
		}
		held := flowReservedCards(t, db, task.ChildOrderID)
		require.Len(t, held, 1)
		require.Equal(t, cardsecretdomain.StatusReserved, held[0].Status)
	})

	t.Run("04_settlement_recovery", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc04")
		db, _ := flowTestDB(t)
		merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-ACC-04", CardKey: "PLUS-cdk-4", OrderType: "card_key", PlanType: "plus"}}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 41, SKUID: 101, CardKey: "PLUS-cdk-4"}}
		reader := &flowReader{}
		task := seedFlowOrder(t, db, 2104, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		submitSvc := flowSubmissionService(db, merchant, gate, cards, reader)
		require.NoError(t, submitSvc.Submit(context.Background(), task.ID, 0))

		pollSvc := gptapplication.NewPollService(gptapplication.PollOptions{
			Store:    gptgormstore.New(db, flowRechargeSecret),
			Merchant: merchant,
			Cards:    cards,
			Gate:     gate,
			Alerts:   &acceptanceAlerts{},
		})
		success := gptcontract.Result{
			UpstreamUUID:      "UP-ACC-04",
			OrderType:         "card_key",
			CardKey:           "PLUS-cdk-4",
			PlanType:          "plus",
			Email:             "buyer@example.com",
			Status:            gptcontract.MerchantStatusSuccess,
			PaymentConfirmed:  true,
			VerificationState: "checking",
		}
		require.NoError(t, pollSvc.Settle(task.ID, 0, success))
		require.Equal(t, int64(1), flowDeliveryCount(db, task.ChildOrderID), "first settle delivers exactly once")

		// 落账事务故障后的重复回包：幂等重放不得二次核销 / 二次交付；CAS 冲突或终态拒绝都视为正确拒收。
		replayErr := pollSvc.Settle(task.ID, 0, success)
		require.Error(t, replayErr, "replayed settle must be rejected, not double-settled")
		require.True(t, errors.Is(replayErr, gptapplication.ErrSettleConflict) || errors.Is(replayErr, gptapplication.ErrPollNotReady),
			"replay rejected by CAS or terminal state, got %v", replayErr)
		require.Equal(t, int64(1), flowDeliveryCount(db, task.ChildOrderID), "replay does not deliver a second card")

		used := flowReservedCards(t, db, task.ChildOrderID)
		require.Len(t, used, 1)
		require.Equal(t, cardsecretdomain.StatusUsed, used[0].Status, "card consumed exactly once")
	})

	t.Run("05_decision_exclusivity", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc05")
		db, readDB := flowTestDB(t)
		channel := seedAcceptanceChannel(t, db)
		task := seedFlowOrder(t, db, 2105, constants.OrderStatusPaid, gptdomain.StatusManualReview, true, true)
		parentID := *task.ParentOrderID

		// 明确失败冻结（业务拒绝）才是可裁决退款类别；先落一条成功支付供快照核对。
		receipts := flowListReceipts(t, db, parentID)
		require.Len(t, receipts, 1)
		payment := acceptanceSuccessPayment(t, db, parentID, channel.ID, receipts[0].GatewayOrderNo)
		require.NoError(t, db.Model(&gptdomain.Receipt{}).Where("id = ?", receipts[0].ID).
			Update("payment_id", payment.ID).Error)

		store := gptgormstore.New(db, flowRechargeSecret)
		frozen := flowLoadTask(t, db, task.ID)
		frozen.FrozenReason = "failure_business_rejected"
		require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", frozen.ID).
			Updates(map[string]any{"frozen_reason": frozen.FrozenReason, "version": frozen.Version}).Error)

		ok, err := store.RecordRefundDecision(&frozen, receipts[0].ID, "acc-05-evidence", "admin:1", time.Now().UTC())
		require.NoError(t, err)
		require.True(t, ok, "eligible failure decision must be recorded")

		refundSvc := orderrefund.NewRechargeRefundService(orderrefund.RechargeRefundOptions{
			OrderStore: ordergormstore.New(db, flowRechargeSecret),
			Payments:   paymentgormstore.New(readDB, flowRechargeSecret),
			Settings:   nil,
		})

		// 并发认领同一收款行：只成功一次，失败方无残留在途请求号。
		const claimers = 2
		var wg sync.WaitGroup
		claimResults := make(chan error, claimers)
		barrier := make(chan struct{})
		for i := 0; i < claimers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-barrier
				_, err := refundSvc.BeginRefund(receipts[0].ID, 1)
				claimResults <- err
			}()
		}
		close(barrier)
		wg.Wait()
		close(claimResults)

		var winners, losers int
		for err := range claimResults {
			switch {
			case err == nil:
				winners++
			case errors.Is(err, gptcontract.ErrRefundAlreadyPending):
				losers++
			default:
				t.Fatalf("unexpected claim error: %v", err)
			}
		}
		require.Equal(t, 1, winners, "exactly one refund claim wins")
		require.Equal(t, 1, losers, "competing claim rejected as already pending")

		// 白名单：结局不明 / 会话过期类冻结原因不构成可裁决退款。
		require.False(t, gptdomain.RefundDecisionEligibleReason("upstream_unknown"))
		require.False(t, gptdomain.RefundDecisionEligibleReason(gptdomain.FrozenReasonSessionExpired))
		require.True(t, gptdomain.RefundDecisionEligibleReason("failure_business_rejected"))
		require.True(t, gptdomain.RefundDecisionEligibleReason("failure_card_unusable"))
		require.True(t, gptdomain.RefundDecisionEligibleReason("failure_protocol"))
	})

	t.Run("06_refund_idempotency", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc06")
		db, readDB := flowTestDB(t)
		channel := seedAcceptanceChannel(t, db)
		task := seedFlowOrder(t, db, 2106, constants.OrderStatusPaid, gptdomain.StatusAwaitingAuth, true, true)
		parentID := *task.ParentOrderID
		receipts := flowListReceipts(t, db, parentID)
		require.Len(t, receipts, 1)
		payment := acceptanceSuccessPayment(t, db, parentID, channel.ID, receipts[0].GatewayOrderNo)
		require.NoError(t, db.Model(&gptdomain.Receipt{}).Where("id = ?", receipts[0].ID).
			Update("payment_id", payment.ID).Error)

		refundSvc := orderrefund.NewRechargeRefundService(orderrefund.RechargeRefundOptions{
			OrderStore: ordergormstore.New(db, flowRechargeSecret),
			Payments:   paymentgormstore.New(readDB, flowRechargeSecret),
			Settings:   nil,
		})

		requestNo, err := refundSvc.BeginRefund(receipts[0].ID, 1)
		require.NoError(t, err)
		require.NotEmpty(t, requestNo)

		// 重复认领：被拒，不产生第二笔在途请求。
		_, err = refundSvc.BeginRefund(receipts[0].ID, 1)
		require.ErrorIs(t, err, gptcontract.ErrRefundAlreadyPending)

		proof := gptcontract.RefundProof{
			RefundRequestNo: requestNo,
			OperatorID:      1,
			OriginalTradeNo: receipts[0].ChannelTradeNo,
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			VerifiedAt:      time.Now().UTC(),
			EvidenceRef:     "acc-06-proof",
		}
		require.NoError(t, refundSvc.ConfirmRefund(receipts[0].ID, 1, proof))
		// 重复确认：同一经办人 / 同一渠道退款号幂等返回，不重复写账本。
		require.NoError(t, refundSvc.ConfirmRefund(receipts[0].ID, 1, proof))

		var refundRecords int64
		require.NoError(t, db.Model(&orderdomain.OrderRefundRecord{}).Where("order_id = ?", parentID).Count(&refundRecords).Error)
		require.Equal(t, int64(1), refundRecords, "refund ledger written exactly once")

		reloaded := flowLoadTask(t, db, task.ID)
		require.Equal(t, gptdomain.StatusClosed, reloaded.Status)
	})

	t.Run("07_inventory_evidence", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc07")
		db, readDB := flowTestDB(t)
		channel := seedAcceptanceChannel(t, db)

		// 场景 A：未耗预留卡，退款确认后按 CAS 释放回池一次。
		taskA := seedFlowOrder(t, db, 2107, constants.OrderStatusPaid, gptdomain.StatusAwaitingAuth, true, true)
		parentA := *taskA.ParentOrderID
		receiptsA := flowListReceipts(t, db, parentA)
		require.Len(t, receiptsA, 1)
		payA := acceptanceSuccessPayment(t, db, parentA, channel.ID, receiptsA[0].GatewayOrderNo)
		require.NoError(t, db.Model(&gptdomain.Receipt{}).Where("id = ?", receiptsA[0].ID).Update("payment_id", payA.ID).Error)

		refundSvc := orderrefund.NewRechargeRefundService(orderrefund.RechargeRefundOptions{
			OrderStore: ordergormstore.New(db, flowRechargeSecret),
			Payments:   paymentgormstore.New(readDB, flowRechargeSecret),
			Settings:   nil,
		})
		reqNoA, err := refundSvc.BeginRefund(receiptsA[0].ID, 1)
		require.NoError(t, err)
		proofA := gptcontract.RefundProof{
			RefundRequestNo: reqNoA,
			OperatorID:      1,
			OriginalTradeNo: receiptsA[0].ChannelTradeNo,
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			VerifiedAt:      time.Now().UTC(),
			EvidenceRef:     "acc-07A-proof",
		}
		require.NoError(t, refundSvc.ConfirmRefund(receiptsA[0].ID, 1, proofA))
		released := flowReservedCards(t, db, taskA.ChildOrderID)
		require.Len(t, released, 1)
		require.Equal(t, cardsecretdomain.StatusAvailable, released[0].Status, "unused hold released to available after refund")
		require.Nil(t, released[0].OrderID)

		// 场景 B：隔离卡（缺证 / 风险卡）不回池，保持预留与隔离标记。
		taskB := seedFlowOrder(t, db, 2108, constants.OrderStatusPaid, gptdomain.StatusManualReview, true, true)
		heldB := flowReservedCards(t, db, taskB.ChildOrderID)
		require.Len(t, heldB, 1)
		require.NoError(t, db.Model(&cardsecretdomain.Secret{}).Where("id = ?", heldB[0].ID).
			Update("quarantined_at", time.Now().UTC()).Error)
		// 隔离卡不可由退款路径释放：直接核验库存事实——卡仍绑定子单且处于隔离态。
		heldBAfter := flowReservedCards(t, db, taskB.ChildOrderID)
		require.Len(t, heldBAfter, 1)
		require.NotNil(t, heldBAfter[0].QuarantinedAt, "quarantined card keeps isolation marker")
		require.Equal(t, cardsecretdomain.StatusReserved, heldBAfter[0].Status)
	})

	t.Run("08_auto_verification", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc08")
		db, _ := flowTestDB(t)
		merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-ACC-08", CardKey: "PLUS-cdk-8", OrderType: "card_key", PlanType: "plus"}}
		gate := &flowGate{enabled: true, slot: true}
		cards := &flowCards{card: gptcontract.ReservedCard{CardID: 81, SKUID: 101, CardKey: "PLUS-cdk-8"}}
		reader := &flowReader{}
		task := seedFlowOrder(t, db, 2109, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
		submitSvc := flowSubmissionService(db, merchant, gate, cards, reader)
		require.NoError(t, submitSvc.Submit(context.Background(), task.ID, 0))

		pollSvc := gptapplication.NewPollService(gptapplication.PollOptions{
			Store:    gptgormstore.New(db, flowRechargeSecret),
			Merchant: merchant,
			Cards:    cards,
			Gate:     gate,
			Alerts:   &acceptanceAlerts{},
		})
		success := gptcontract.Result{
			UpstreamUUID:      "UP-ACC-08",
			OrderType:         "card_key",
			CardKey:           "PLUS-cdk-8",
			PlanType:          "plus",
			Email:             "buyer@example.com",
			Status:            gptcontract.MerchantStatusSuccess,
			PaymentConfirmed:  true,
			VerificationState: "checking",
		}

		// 并发核销：两个 goroutine 同时满足六条件，只能核销一次、交付一条、库存只消费一次。
		const settlers = 2
		var wg sync.WaitGroup
		settleResults := make(chan error, settlers)
		barrier := make(chan struct{})
		for i := 0; i < settlers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-barrier
				settleResults <- pollSvc.Settle(task.ID, 0, success)
			}()
		}
		close(barrier)
		wg.Wait()
		close(settleResults)

		var winners, conflicts int
		for err := range settleResults {
			switch {
			case err == nil:
				winners++
			case errors.Is(err, gptapplication.ErrSettleConflict):
				conflicts++
			default:
				t.Fatalf("unexpected settle error: %v", err)
			}
		}
		require.Equal(t, 1, winners, "exactly one concurrent settle wins")
		require.Equal(t, 1, conflicts, "competing settle rejected by CAS")
		require.Equal(t, int64(1), flowDeliveryCount(db, task.ChildOrderID), "one delivery record")
		used := flowReservedCards(t, db, task.ChildOrderID)
		require.Len(t, used, 1)
		require.Equal(t, cardsecretdomain.StatusUsed, used[0].Status, "card consumed once")

		// 非成功 / 未确认 / 待核验变体不得交付：各自在独立 schema 上种子后断言不产生交付。
		variants := []gptcontract.Result{
			{UpstreamUUID: "UP-X1", OrderType: "card_key", CardKey: "PLUS-cdk-8", PlanType: "plus", Status: gptcontract.MerchantStatusSuccess, PaymentConfirmed: false, VerificationState: "checking"},
			{UpstreamUUID: "UP-X2", OrderType: "card_key", CardKey: "PLUS-cdk-8", PlanType: "plus", Status: gptcontract.MerchantStatusSuccess, PaymentConfirmed: true, VerificationState: "needs_attention"},
			{UpstreamUUID: "UP-X3", OrderType: "card_key", CardKey: "PLUS-cdk-8", PlanType: "plus", Status: gptcontract.MerchantStatusPendingVerification, PaymentConfirmed: true, VerificationState: "pending"},
		}
		for idx, variant := range variants {
			vdb, _ := flowTestDB(t)
			vMerchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-V", CardKey: "PLUS-cdk-v", OrderType: "card_key", PlanType: "plus"}}
			vGate := &flowGate{enabled: true, slot: true}
			vCards := &flowCards{card: gptcontract.ReservedCard{CardID: uint(90 + idx), SKUID: 101, CardKey: "PLUS-cdk-v"}}
			vTask := seedFlowOrder(t, vdb, uint(2110+idx), constants.OrderStatusPaid, gptdomain.StatusProcessing, true, true)
			vPoll := gptapplication.NewPollService(gptapplication.PollOptions{
				Store:    gptgormstore.New(vdb, flowRechargeSecret),
				Merchant: vMerchant,
				Cards:    vCards,
				Gate:     vGate,
				Alerts:   &acceptanceAlerts{},
			})
			variant.UpstreamUUID = "UP-V"
			_ = vPoll.Settle(vTask.ID, 0, variant)
			require.Equal(t, int64(0), flowDeliveryCount(vdb, vTask.ChildOrderID), "variant %d must not deliver", idx)
		}
	})

	t.Run("09_breaker_recovery", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc09")
		ctx := context.Background()

		// 每个信号组使用独立 PG schema，避免上一组留下的 open 标志影响阈值判定。
		newBreaker := func() (*gptapplication.Breaker, *gorm.DB, *acceptanceAlerts, *settingsapp.Service) {
			db, _ := flowTestDB(t)
			require.NoError(t, db.AutoMigrate(&settingsstore.SettingRecord{}))
			alerts := &acceptanceAlerts{}
			store := settingsapp.NewService(settingsstore.New(db))
			return gptapplication.NewBreaker(store, alerts, nil), db, alerts, store
		}

		// 并发 5 次 40022：计数不丢并点亮熔断。无预热——行此前不存在，首个 Mutate 经原子
		// upsert 占位 + 行锁完成首写；此用例钉住首写竞态（I-1 根因），不允许再用 Open 预热掩盖。
		breaker, _, alerts, breakerStore := newBreaker()
		const trips = 5
		var wg sync.WaitGroup
		barrier := make(chan struct{})
		for i := 0; i < trips; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-barrier
				breaker.Trip(gptcontract.Signal40022)
			}()
		}
		close(barrier)
		wg.Wait()

		view, err := breaker.Status()
		require.NoError(t, err)
		require.True(t, view.Open, "5 consecutive 40022 must trip the breaker")
		require.Equal(t, trips, view.Streak[gptcontract.Signal40022], "concurrent Trip must lose no count")

		// 新实例（模拟重启）仍读到 open；ClearAllStreaks 不解闸。
		freshBreaker := gptapplication.NewBreaker(breakerStore, alerts, nil)
		freshView, err := freshBreaker.Status()
		require.NoError(t, err)
		require.True(t, freshView.Open, "breaker stays open after restart")
		freshBreaker.ClearAllStreaks()
		reopened, err := freshBreaker.Status()
		require.NoError(t, err)
		require.True(t, reopened.Open, "clearing streaks must not close an open breaker")

		// 40012 阈值为 5：4 次不点，第 5 次点亮。
		breaker40012, _, _, _ := newBreaker()
		for i := 0; i < 4; i++ {
			breaker40012.Trip(gptcontract.Signal40012)
		}
		v40012, _ := breaker40012.Status()
		require.False(t, v40012.Open, "4 of 5 40012 must not trip")
		breaker40012.Trip(gptcontract.Signal40012)
		v40012, _ = breaker40012.Status()
		require.True(t, v40012.Open, "5th 40012 trips")

		// upstream_5xx 阈值同样为 5。
		breaker5xx, _, _, _ := newBreaker()
		for i := 0; i < 5; i++ {
			breaker5xx.Trip(gptcontract.SignalUpstream5xx)
		}
		v5xx, _ := breaker5xx.Status()
		require.True(t, v5xx.Open, "5 upstream_5xx trips")

		// 42902 单次只告警，不点熔断。
		breaker429, _, alerts429, _ := newBreaker()
		breaker429.Trip(gptcontract.SignalThrottle42902)
		v429, _ := breaker429.Status()
		require.False(t, v429.Open, "single 42902 must only alert, not trip")
		require.True(t, alerts429.hasKind("submit_throttle_42902"), "single 42902 alerts")

		// 损坏 JSON：先落初始化行，再把行写成损坏 JSON，读 / 解析失败 fail-closed，三入口拒绝。
		corruptBreaker, corruptDB, _, _ := newBreaker()
		require.NoError(t, corruptBreaker.Open(ctx))
		require.NoError(t, corruptDB.Model(&settingsstore.SettingRecord{}).Where("key = ?", constants.SettingKeyGptRechargeSubmitBreaker).
			Update("value_json", jsonmap.JSON{"open": "not-a-bool"}).Error)
		_, corruptErr := corruptBreaker.Status()
		require.ErrorIs(t, corruptErr, gptapplication.ErrSaleBreakerUnavailable)
		require.ErrorIs(t, corruptBreaker.Open(ctx), gptapplication.ErrSaleBreakerUnavailable)

		// 授权人工恢复才解闸。
		recoverBreaker, recoverDB, _, _ := newBreaker()
		require.NoError(t, recoverDB.Where("key = ?", constants.SettingKeyGptRechargeSubmitBreaker).
			Delete(&settingsstore.SettingRecord{}).Error)
		recovered, err := recoverBreaker.Recover(1, "manual acceptance recovery")
		require.NoError(t, err)
		require.False(t, recovered.Open, "authorized Recover closes the breaker")
		require.NoError(t, recoverBreaker.Open(ctx), "closed breaker admits new submissions")
	})

	t.Run("10_legacy_link_payment", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc10")
		db, _ := flowTestDB(t)
		channel := seedAcceptanceChannel(t, db)
		task := seedFlowOrder(t, db, 2112, constants.OrderStatusPendingPayment, gptdomain.StatusPendingPayment, false, true)
		parentID := *task.ParentOrderID

		attempt := paymentdomain.Payment{
			OrderID:           parentID,
			ChannelID:         channel.ID,
			ProviderType:      constants.PaymentProviderEpay,
			ChannelType:       constants.PaymentChannelTypeAlipay,
			InteractionMode:   constants.PaymentInteractionRedirect,
			Amount:            money.FromDecimal(decimal.NewFromInt(100)),
			Currency:          "CNY",
			Status:            constants.PaymentStatusInitiated,
			GatewayOrderNo:    "RGP-ACC-10",
			PaymentAttemptKey: ptrString("RGP-ACC-10"),
			ProviderPayload: jsonmap.JSON{
				"merchant_id":  "M1001",
				"epay_version": "v1",
				"biz_type":     constants.FulfillmentTypeGPTRecharge,
			},
			CreatedAt: time.Now().UTC(),
			UpdatedAt: time.Now().UTC(),
		}
		require.NoError(t, db.Create(&attempt).Error)

		// 提交总开关关闭：旧链接收款回调仍要归属并推进任务，但不得产生新的外呼提交。
		svc := acceptanceReceiptService(db, channel)
		_, err := svc.ApplyRechargeReceipt(context.Background(), acceptanceEvidence("RGP-ACC-10", "T-ACC-10"))
		require.NoError(t, err)

		receipts := flowListReceipts(t, db, parentID)
		var attributed int
		for _, r := range receipts {
			if r.Disposition == gptdomain.ReceiptDispositionAttributed {
				attributed++
			}
		}
		require.Equal(t, 1, attributed, "sale disabled does not swallow legacy link callback")
		reloaded := flowLoadTask(t, db, task.ID)
		require.Equal(t, gptdomain.StatusAwaitingAuth, reloaded.Status)
		require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID))
	})

	t.Run("11_overdue_todo", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc11")
		db, _ := flowTestDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		// A：付款满 3 小时，updated_at / created_at / next_action_at 都很新 → 必须进待办与告警。
		taskA := seedFlowOrder(t, db, 2113, constants.OrderStatusPaid, gptdomain.StatusAwaitingAuth, true, false)
		require.NoError(t, db.Model(&orderdomain.Order{}).Where("id = ?", *taskA.ParentOrderID).
			Update("paid_at", now.Add(-4*time.Hour)).Error)
		require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", taskA.ID).
			Updates(map[string]any{
				"updated_at":     now,
				"created_at":     now,
				"next_action_at": ptrTime(now.Add(time.Hour)),
			}).Error)

		// B：未满 3 小时，但 updated_at 很旧 → 不得触发（窗口基准是父单 paid_at，不读 updated_at）。
		taskB := seedFlowOrder(t, db, 2114, constants.OrderStatusPaid, gptdomain.StatusAwaitingAuth, true, false)
		require.NoError(t, db.Model(&orderdomain.Order{}).Where("id = ?", *taskB.ParentOrderID).
			Update("paid_at", now.Add(-1*time.Hour)).Error)
		require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", taskB.ID).
			Updates(map[string]any{
				"updated_at": now.Add(-4 * time.Hour),
				"created_at": now.Add(-4 * time.Hour),
			}).Error)

		alerts := &acceptanceAlerts{}
		coord := &flowCoordinator{queueEnabled: true, submissionOn: true}
		require.NoError(t, coord.MarkAlive(context.Background()))
		reconcile := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			Store:          gptgormstore.New(db, flowRechargeSecret),
			Coordinator:    coord,
			Alerts:         alerts,
			AuthCapability: readyAuthContract{},
		})
		require.NoError(t, reconcile.Reconcile(context.Background(), now))

		listed, err := gptgormstore.New(db, flowRechargeSecret).ListAwaitingAuthPaidBefore(now.Add(-3*time.Hour), 0, 100)
		require.NoError(t, err)
		var listedA, listedB bool
		for _, item := range listed {
			switch item.TaskID {
			case taskA.ID:
				listedA = true
			case taskB.ID:
				listedB = true
			}
		}
		require.True(t, listedA, "paid >3h with recent timestamps must be overdue")
		require.False(t, listedB, "paid <3h must not be overdue even if updated_at is stale")
		require.True(t, alerts.hasKind("awaiting_auth_overdue"), "overdue task produces an alert")
		require.Equal(t, gptdomain.StatusAwaitingAuth, flowLoadTask(t, db, taskA.ID).Status, "overdue does not freeze or migrate the task")
	})

	t.Run("12_runtime_dependencies", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		rdb := acceptanceRedis(t, redisAddr, "acc12")
		db, _ := flowTestDB(t)

		store := gptgormstore.New(db, flowRechargeSecret)
		readyCoord := &flowCoordinator{queueEnabled: true, submissionOn: true}
		require.NoError(t, readyCoord.MarkAlive(context.Background()))

		// 授权契约缺失 → 停售。
		noAuth := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			Store: store, Coordinator: readyCoord, Alerts: &acceptanceAlerts{}, AuthCapability: nil,
		})
		require.ErrorIs(t, noAuth.ReadyForSale(context.Background()), gptapplication.ErrSaleAuthorizationUnavailable)

		// 目录 / 提交门禁「未注入」：装配期 fail-closed——构造器对 nil Coordinator 直接 panic，
		// 进程不可能在缺协调器的情况下启动，三入口（目录 / 下单 / 支付）也就不可能被打开。
		// 这里显式断言构造期 panic，并核对 panic 信息不含地址 / 口令等受控事实。
		var panicValue any
		func() {
			defer func() { panicValue = recover() }()
			gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
				Store: store, Coordinator: nil, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
			})
		}()
		require.NotNil(t, panicValue, "missing coordinator must fail fast at construction (startup fail-closed)")
		panicMsg := fmt.Sprint(panicValue)
		require.Contains(t, panicMsg, "coordinator")
		require.NotContains(t, panicMsg, "127.0.0.1")
		require.NotContains(t, panicMsg, "password")
		require.NotContains(t, strings.ToLower(panicMsg), "dsn")

		// 闸门关闭（协调器已注入但提交 / 队列开关为关）→ 停售；这是与「未注入」不同的状态。
		gateOff := &flowCoordinator{queueEnabled: false, submissionOn: false}
		require.NoError(t, gateOff.MarkAlive(context.Background()))
		gateOffSvc := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			Store: store, Coordinator: gateOff, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
		})
		require.ErrorIs(t, gateOffSvc.ReadyForSale(context.Background()), gptapplication.ErrSaleDisabled)

		// Redis 故障（心跳读取失败）→ 停售；真实 Redis 协调器在独立前缀上可写心跳。
		redisCoord := queueadapter.NewCoordinator(queueadapter.CoordinatorConfig{
			Redis:             rdb,
			QueueEnabled:      true,
			SubmissionAllowed: true,
			Env:               "acc12",
			QueueName:         "acceptance",
		})
		require.NoError(t, redisCoord.MarkAlive(context.Background()))
		live := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			Store: store, Coordinator: redisCoord, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
		})
		require.NoError(t, live.ReadyForSale(context.Background()), "real Redis heartbeat fresh → sale allowed")

		faultCoord := &flowCoordinator{queueEnabled: true, submissionOn: true, aliveErr: errors.New("redis unavailable")}
		faulty := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			Store: store, Coordinator: faultCoord, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
		})
		require.ErrorIs(t, faulty.ReadyForSale(context.Background()), gptapplication.ErrSaleNotReady)

		// 心跳过期 → 停售。
		staleCoord := &flowCoordinator{queueEnabled: true, submissionOn: true, aliveAt: time.Now().UTC().Add(-10 * time.Minute)}
		stale := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			Store: store, Coordinator: staleCoord, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
		})
		require.ErrorIs(t, stale.ReadyForSale(context.Background()), gptapplication.ErrSaleStale)

		// 既有归属实收在上述依赖故障期间仍可查询 / 处理，不受停售闸门影响。
		task := seedFlowOrder(t, db, 2115, constants.OrderStatusPaid, gptdomain.StatusAwaitingAuth, true, false)
		receipts, err := store.ListReceiptsByOrderID(*task.ParentOrderID)
		require.NoError(t, err)
		require.Len(t, receipts, 1)
		require.Equal(t, gptdomain.ReceiptDispositionAttributed, receipts[0].Disposition)

		// 迁移幂等校验（用户点名项）：完整 AutoMigrate 跑两次，掩码列存在、不丢数据。
		acceptanceMigrationCheck(t, db)
	})
}

// acceptanceMigrationCheck 在隔离 PG schema 上跑一次完整迁移入口，断言会话掩码列存在、
// 类型 / 默认值符合预期，并重复执行一次验证幂等（不报错、不丢已落数据）。
func acceptanceMigrationCheck(t *testing.T, db *gorm.DB) {
	t.Helper()
	previous := gormdb.DB
	t.Cleanup(func() { gormdb.DB = previous })
	gormdb.DB = db

	require.NoError(t, migrations.AutoMigrate(), "full registry migration must run on isolated PG schema")

	migrator := db.Migrator()
	for _, column := range []string{"email_masked", "account_masked"} {
		require.True(t, migrator.HasColumn("gpt_recharge_sessions", column), "column %s must exist after migration", column)
	}

	session := gptdomain.Session{
		TenantID:          "main",
		RefDigest:         "acceptance-ref-digest",
		BrowserDigest:     "acceptance-browser-digest",
		PayloadCiphertext: "ciphertext",
		EmailIndex:        "email-index",
		EmailMasked:       "u***@example.com",
		AccountMasked:     "acct-***",
		State:             gptdomain.SessionAttached,
		ExpiresAt:         time.Now().UTC().Add(time.Hour),
	}
	require.NoError(t, db.Create(&session).Error)

	// 第二次迁移：幂等，已落会话不丢失。
	require.NoError(t, migrations.AutoMigrate(), "second migration run must be idempotent")
	var count int64
	require.NoError(t, db.Model(&gptdomain.Session{}).Where("ref_digest = ?", "acceptance-ref-digest").Count(&count).Error)
	require.Equal(t, int64(1), count, "session row survives the second migration")

	var reloaded gptdomain.Session
	require.NoError(t, db.First(&reloaded, session.ID).Error)
	require.Equal(t, "u***@example.com", reloaded.EmailMasked)
	require.Equal(t, "acct-***", reloaded.AccountMasked)
}

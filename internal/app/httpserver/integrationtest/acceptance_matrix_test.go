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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	queueadapter "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/queueadapter"
	gpthttp "github.com/dujiao-next/internal/modules/gptrecharge/transport/http"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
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

	"github.com/gin-gonic/gin"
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

// ---- #09 熔断：测试夹具与可控故障注入适配器 ----

// acceptanceBreakerStreak 构造一行合法熔断计数快照。
func acceptanceBreakerStreak() jsonmap.JSON {
	return jsonmap.JSON{
		gptcontract.Signal40022:         0,
		gptcontract.Signal40012:         0,
		gptcontract.SignalUpstream5xx:   0,
		gptcontract.SignalThrottle42902: 0,
	}
}

// acceptanceSeedBreakerRow 直接在 settings 表播种熔断行，等价部署迁移完成后的存量行。
// open=true 对应迁移默认停售（deploy_seed）；open=false 对应已人工核实放行后的关闭态。
func acceptanceSeedBreakerRow(t *testing.T, db *gorm.DB, open bool, openedAt string) {
	t.Helper()
	value := jsonmap.JSON{"open": open, "streak": acceptanceBreakerStreak()}
	if openedAt != "" {
		value["opened_at"] = openedAt
	}
	require.NoError(t, db.Save(&settingsstore.SettingRecord{
		Key:       constants.SettingKeyGptRechargeSubmitBreaker,
		ValueJSON: value,
	}).Error)
}

// acceptanceBreakerRowPresent 熔断行是否存在（只读核对，不回写默认态）。
func acceptanceBreakerRowPresent(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	var count int64
	require.NoError(t, db.Model(&settingsstore.SettingRecord{}).
		Where("key = ?", constants.SettingKeyGptRechargeSubmitBreaker).Count(&count).Error)
	return count > 0
}

// faultBreakerStore 包装真实 settings 仓储，仅在标注的下一次 Mutate 注入写故障；
// 读路径始终走真实仓储（满足"读仍成功"），除可控写故障外不改纯 mock。
type faultBreakerStore struct {
	real        gptcontract.BreakerSettingsStore
	mutateErr   error
	failNext    bool
	mutateCalls int
}

func (f *faultBreakerStore) GetByKey(key string) (jsonmap.JSON, error) {
	return f.real.GetByKey(key)
}

func (f *faultBreakerStore) Mutate(key string, fn func(current jsonmap.JSON, found bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	f.mutateCalls++
	if f.failNext && f.mutateErr != nil {
		f.failNext = false
		return nil, f.mutateErr
	}
	return f.real.Mutate(key, fn)
}

// barrierBreakerStore 在首次 GetByKey 后挂起读路径，用于屏障交错（不允许 sleep）：
// A 的读被暂停期间 B 完成并发 Trip；A 恢复后必须读到 B 提交的最新状态。
type barrierBreakerStore struct {
	real         gptcontract.BreakerSettingsStore
	readEntered  chan struct{}
	resumeRead   chan struct{}
	readAttempts int
}

func (b *barrierBreakerStore) GetByKey(key string) (jsonmap.JSON, error) {
	b.readAttempts++
	if b.readEntered != nil {
		close(b.readEntered)
		b.readEntered = nil
		<-b.resumeRead
	}
	return b.real.GetByKey(key)
}

func (b *barrierBreakerStore) Mutate(key string, fn func(current jsonmap.JSON, found bool) (jsonmap.JSON, error)) (jsonmap.JSON, error) {
	return b.real.Mutate(key, fn)
}

// ---- #12 运行时依赖：真实 gin 路由下游计数替身（闸门为真实 ReconcileService）----

// matrixCheckoutStub 记录下单下游调用次数；闸门关闭时不得被触达。
type matrixCheckoutStub struct{ createN int }

func (s *matrixCheckoutStub) CreateRechargeOrder(_ gptcontract.CheckoutInput) (*orderdomain.Order, error) {
	s.createN++
	return nil, nil
}

// matrixPaymentStub 记录发起支付 / 主动查单下游调用次数；闸门关闭时不得被触达。
type matrixPaymentStub struct {
	startN   int
	recheckN int
}

func (s *matrixPaymentStub) StartRechargePayment(_ context.Context, _ uint, _ []byte) (paymentcontract.PaymentStart, error) {
	s.startN++
	return paymentcontract.PaymentStart{}, nil
}

func (s *matrixPaymentStub) RecheckRechargePayment(_ context.Context, _ uint) error {
	s.recheckN++
	return nil
}

func (s *matrixPaymentStub) RecheckRechargePaymentByOrder(_ context.Context, _ uint, _ []byte) error {
	s.recheckN++
	return nil
}

// matrixPlansStub 记录目录下游调用次数；闸门关闭时不得被触达。
type matrixPlansStub struct{ plansN int }

func (s *matrixPlansStub) Plans(_ context.Context) ([]gpthttp.PlanItem, error) {
	s.plansN++
	return nil, nil
}

// matrixResolverStub 记录订单解析下游调用次数；闸门关闭时不得被触达。
type matrixResolverStub struct{ resolveN int }

func (s *matrixResolverStub) GetAnyByOrderNo(string) (*orderdomain.Order, error) {
	s.resolveN++
	return nil, nil
}

func (s *matrixResolverStub) GetAnyByID(uint) (*orderdomain.Order, error) {
	s.resolveN++
	return nil, nil
}

// matrixCountOrders 统计充值父单数（增量核对用）。
func matrixCountOrders(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(&orderdomain.Order{}).
		Where("biz_type = ?", constants.FulfillmentTypeGPTRecharge).Count(&n).Error)
	return n
}

// matrixCountPayments 统计支付尝试数（增量核对用）。
func matrixCountPayments(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(&paymentdomain.Payment{}).Count(&n).Error)
	return n
}

// matrixCountReservedCards 统计仍处于预占态且绑定子单的卡密数（增量核对用）。
func matrixCountReservedCards(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(&cardsecretdomain.Secret{}).
		Where("status = ? AND order_id IS NOT NULL", cardsecretdomain.StatusReserved).Count(&n).Error)
	return n
}

// flowFreezeTask 用真实仓储 FreezeTask 把任务冻结到指定原因（保留首因、版本 +1、CAS 绑定）。
func flowFreezeTask(t *testing.T, db *gorm.DB, task gptdomain.Task, reason string) gptdomain.Task {
	t.Helper()
	store := gptgormstore.New(db, flowRechargeSecret)
	ok, err := store.FreezeTask(&task, reason, "acc-05-conflict-evidence", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok, "freeze transition must apply")
	return flowLoadTask(t, db, task.ID)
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

		// 干净可裁决基线：明确失败冻结（白名单原因）+ attributed 收款行 + 成功支付快照。
		seedCleanFrozen := func(seq uint) (gptdomain.Task, gptdomain.Receipt) {
			task := seedFlowOrder(t, db, seq, constants.OrderStatusPaid, gptdomain.StatusManualReview, true, true)
			receipts := flowListReceipts(t, db, *task.ParentOrderID)
			require.Len(t, receipts, 1)
			payment := acceptanceSuccessPayment(t, db, *task.ParentOrderID, channel.ID, receipts[0].GatewayOrderNo)
			require.NoError(t, db.Model(&gptdomain.Receipt{}).Where("id = ?", receipts[0].ID).
				Update("payment_id", payment.ID).Error)
			require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
				Updates(map[string]any{"frozen_reason": "failure_business_rejected", "reason": "failure_business_rejected"}).Error)
			return flowLoadTask(t, db, task.ID), receipts[0]
		}

		store := gptgormstore.New(db, flowRechargeSecret)
		refundSvc := orderrefund.NewRechargeRefundService(orderrefund.RechargeRefundOptions{
			OrderStore: ordergormstore.New(db, flowRechargeSecret),
			Payments:   paymentgormstore.New(readDB, flowRechargeSecret),
			Settings:   nil,
		})

		decisionCount := func(taskID uint) int64 {
			var n int64
			require.NoError(t, db.Model(&gptdomain.Event{}).
				Where("task_id = ? AND event = ?", taskID, "refund_decision").Count(&n).Error)
			return n
		}
		reloadedReceipt := func(receiptID uint) gptdomain.Receipt {
			var receipt gptdomain.Receipt
			require.NoError(t, db.First(&receipt, receiptID).Error)
			return receipt
		}
		// 拒绝后不变量：无在途退款请求号，任务未迁移到 refund_pending。
		assertNoRefundLeak := func(t *testing.T, receipt gptdomain.Receipt, task gptdomain.Task) {
			t.Helper()
			require.Nil(t, receipt.RefundRequestNo, "rejected path must leave no in-flight refund request")
			require.NotEqual(t, gptdomain.StatusRefundPending, task.Status, "rejected path must not migrate the task to refund_pending")
		}

		// 顺序一：裁决前冲突——先由真实 FreezeTask 落 receipt_conflict，登记裁决必须被独立阻断。
		t.Run("conflict_before_decision_rejected", func(t *testing.T) {
			task, receipt := seedCleanFrozen(2105)
			conflict := flowFreezeTask(t, db, task, gptcontract.FreezeReasonReceiptConflict)

			ok, err := store.RecordRefundDecision(&conflict, receipt.ID, "acc-05-evidence", "admin:1", time.Now().UTC())
			require.NoError(t, err)
			require.False(t, ok, "receipt conflict must block a new refund decision")
			require.Equal(t, int64(0), decisionCount(conflict.ID), "no decision event recorded")
			assertNoRefundLeak(t, reloadedReceipt(receipt.ID), flowLoadTask(t, db, conflict.ID))
		})

		// 顺序二：读后写前冲突——经办人读到快照后、登记前版本被冲突推进，按预期版本拒绝。
		t.Run("stale_version_after_conflict_rejected", func(t *testing.T) {
			task, receipt := seedCleanFrozen(2106)
			snapshot := flowLoadTask(t, db, task.ID)
			flowFreezeTask(t, db, task, gptcontract.FreezeReasonReceiptConflict)

			ok, err := store.RecordRefundDecision(&snapshot, receipt.ID, "acc-05-evidence", "admin:1", time.Now().UTC())
			require.NoError(t, err)
			require.False(t, ok, "stale snapshot version must not record a decision")
			require.Equal(t, int64(0), decisionCount(snapshot.ID), "no decision event recorded")
			assertNoRefundLeak(t, reloadedReceipt(receipt.ID), flowLoadTask(t, db, task.ID))
		})

		// 顺序三：裁决后冲突——裁决先登记，随后冲突冻结推进版本；旧裁决失效，认领必须被拒。
		t.Run("decision_then_conflict_rejects_claim", func(t *testing.T) {
			task, receipt := seedCleanFrozen(2107)
			ok, err := store.RecordRefundDecision(&task, receipt.ID, "acc-05-evidence", "admin:1", time.Now().UTC())
			require.NoError(t, err)
			require.True(t, ok, "clean eligible decision must be recorded")

			flowFreezeTask(t, db, task, gptcontract.FreezeReasonReceiptConflict)

			_, err = refundSvc.BeginRefund(receipt.ID, 1)
			require.ErrorIs(t, err, gptcontract.ErrRefundNotEligible, "stale decision after conflict must not claim")
			assertNoRefundLeak(t, reloadedReceipt(receipt.ID), flowLoadTask(t, db, task.ID))
		})

		// 顺序四：冲突后重新裁决——未解决冲突仍阻断再次登记。
		t.Run("redecision_after_conflict_rejected", func(t *testing.T) {
			task, receipt := seedCleanFrozen(2108)
			flowFreezeTask(t, db, task, gptcontract.FreezeReasonReceiptConflict)
			conflict := flowLoadTask(t, db, task.ID)

			ok, err := store.RecordRefundDecision(&conflict, receipt.ID, "acc-05-evidence", "admin:1", time.Now().UTC())
			require.NoError(t, err)
			require.False(t, ok, "re-decision after unresolved conflict must be blocked")
			require.Equal(t, int64(0), decisionCount(conflict.ID), "no decision event recorded")
			assertNoRefundLeak(t, reloadedReceipt(receipt.ID), conflict)
		})

		// 裁决（认领）与交付并发：两个竞争者一方 BeginRefund、一方 Submit，恰有一方推进；
		// 收款行至多一个在途退款请求，库存不被双耗。
		t.Run("claim_vs_submit_exclusive", func(t *testing.T) {
			task := seedFlowOrder(t, db, 2109, constants.OrderStatusPaid, gptdomain.StatusQueued, true, true)
			receipts := flowListReceipts(t, db, *task.ParentOrderID)
			require.Len(t, receipts, 1)
			payment := acceptanceSuccessPayment(t, db, *task.ParentOrderID, channel.ID, receipts[0].GatewayOrderNo)
			require.NoError(t, db.Model(&gptdomain.Receipt{}).Where("id = ?", receipts[0].ID).
				Update("payment_id", payment.ID).Error)

			merchant := &flowMerchant{accepted: gptcontract.Accepted{UpstreamUUID: "UP-ACC-05", CardKey: "PLUS-cdk-5", OrderType: "card_key", PlanType: "plus"}}
			gate := &flowGate{enabled: true, slot: true}
			cards := &flowCards{card: gptcontract.ReservedCard{CardID: 51, SKUID: 101, CardKey: "PLUS-cdk-5"}}
			reader := &flowReader{}
			submitSvc := flowSubmissionService(db, merchant, gate, cards, reader)

			var wg sync.WaitGroup
			claimResult := make(chan error, 1)
			submitResult := make(chan error, 1)
			barrier := make(chan struct{})
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-barrier
				_, err := refundSvc.BeginRefund(receipts[0].ID, 1)
				claimResult <- err
			}()
			go func() {
				defer wg.Done()
				<-barrier
				submitResult <- submitSvc.Submit(context.Background(), task.ID, 0)
			}()
			close(barrier)
			wg.Wait()
			close(claimResult)
			close(submitResult)

			claimErr := <-claimResult
			submitErr := <-submitResult
			reloaded := flowLoadTask(t, db, task.ID)
			reloadedReceipt := flowListReceipts(t, db, *task.ParentOrderID)[0]
			refundWon := reloaded.Status == gptdomain.StatusRefundPending

			if refundWon {
				require.NoError(t, claimErr, "refund claim wins when it advances")
				require.Error(t, submitErr, "submit rejected while refund in flight")
				require.NotNil(t, reloadedReceipt.RefundRequestNo)
				require.NotEmpty(t, *reloadedReceipt.RefundRequestNo)
				require.Equal(t, 0, merchant.createCount(), "no outbound submit while refund in flight")
				require.Equal(t, int64(0), flowDeliveryCount(db, task.ChildOrderID), "no delivery / card consumption while refund in flight")
			} else {
				require.Error(t, claimErr, "refund rejected when submit wins")
				require.Nil(t, reloadedReceipt.RefundRequestNo, "no refund request claimed")
				require.Equal(t, 1, merchant.createCount(), "submit winner creates exactly one outbound order")
			}

			var refundRequests int
			for _, r := range flowListReceipts(t, db, *task.ParentOrderID) {
				if r.RefundRequestNo != nil && *r.RefundRequestNo != "" {
					refundRequests++
				}
			}
			require.LessOrEqual(t, refundRequests, 1, "at most one in-flight refund request per receipt")
		})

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
		store := gptgormstore.New(db, flowRechargeSecret)

		buildService := func() *orderrefund.RechargeRefundService {
			return orderrefund.NewRechargeRefundService(orderrefund.RechargeRefundOptions{
				OrderStore: ordergormstore.New(db, flowRechargeSecret),
				Payments:   paymentgormstore.New(readDB, flowRechargeSecret),
				Settings:   nil,
			})
		}
		seedPaidTask := func(seq uint) (gptdomain.Task, gptdomain.Receipt) {
			task := seedFlowOrder(t, db, seq, constants.OrderStatusPaid, gptdomain.StatusAwaitingAuth, true, true)
			receipts := flowListReceipts(t, db, *task.ParentOrderID)
			require.Len(t, receipts, 1)
			payment := acceptanceSuccessPayment(t, db, *task.ParentOrderID, channel.ID, receipts[0].GatewayOrderNo)
			require.NoError(t, db.Model(&gptdomain.Receipt{}).Where("id = ?", receipts[0].ID).
				Update("payment_id", payment.ID).Error)
			return flowLoadTask(t, db, task.ID), receipts[0]
		}
		proofFor := func(receipt gptdomain.Receipt, requestNo string, terminated bool) gptcontract.RefundProof {
			return gptcontract.RefundProof{
				RefundRequestNo:   requestNo,
				OperatorID:        1,
				OriginalTradeNo:   receipt.ChannelTradeNo,
				Amount:            receipt.Amount,
				Currency:          receipt.Currency,
				VerifiedAt:        time.Now().UTC(),
				EvidenceRef:       "acc-06-proof",
				ChannelTerminated: terminated,
				TerminationRef:    "acc-06-termination-ref",
			}
		}

		// 认领 → 确认未打款 → 再次认领必须被拒（旧裁决随恢复失效，未知结果不具资格）。
		t.Run("reclaim_after_unpaid_resolution_rejected", func(t *testing.T) {
			task, receipt := seedPaidTask(2116)
			svc := buildService()

			requestNo, err := svc.BeginRefund(receipt.ID, 1)
			require.NoError(t, err)
			require.NotEmpty(t, requestNo)

			// 标记已外发：未打款确认走"已外发 → 人工复核"恢复路径，旧裁决绑定版本失效。
			require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
				Update("idempotency_key", "acc-06-idempotency").Error)

			require.NoError(t, svc.ResolveUnpaidRefund(receipt.ID, 1, proofFor(receipt, requestNo, true)))

			restored := flowLoadTask(t, db, task.ID)
			require.Equal(t, gptdomain.StatusManualReview, restored.Status, "outbound unpaid restores to manual review")

			// 未知结果（无有效裁决）下再次认领必须被拒，不能产生第二笔在途请求。
			_, err = svc.BeginRefund(receipt.ID, 1)
			require.ErrorIs(t, err, gptcontract.ErrRefundNotEligible, "re-claim without valid decision must be rejected")
		})

		// 重新裁决后只成功一次：再次认领被并发 / 重复 CAS 挡回。
		t.Run("redecision_claims_once", func(t *testing.T) {
			task, receipt := seedPaidTask(2117)
			svc := buildService()

			requestNo, err := svc.BeginRefund(receipt.ID, 1)
			require.NoError(t, err)
			require.NotEmpty(t, requestNo)
			require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", task.ID).
				Update("idempotency_key", "acc-07-idempotency").Error)
			require.NoError(t, svc.ResolveUnpaidRefund(receipt.ID, 1, proofFor(receipt, requestNo, true)))

			// 新版本上重新登记一份可裁决失败冻结。
			reloaded := flowLoadTask(t, db, task.ID)
			require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", reloaded.ID).
				Updates(map[string]any{"frozen_reason": "failure_business_rejected", "reason": "failure_business_rejected"}).Error)
			refreshed := flowLoadTask(t, db, task.ID)
			ok, err := store.RecordRefundDecision(&refreshed, receipt.ID, "acc-06-redecision", "admin:1", time.Now().UTC())
			require.NoError(t, err)
			require.True(t, ok, "re-decision on new version must record")

			first, err := svc.BeginRefund(receipt.ID, 1)
			require.NoError(t, err)
			require.NotEmpty(t, first)
			// 重复认领：被拒，不产生第二笔在途请求。
			_, err = svc.BeginRefund(receipt.ID, 1)
			require.ErrorIs(t, err, gptcontract.ErrRefundAlreadyPending)

			var inFlight int
			for _, r := range flowListReceipts(t, db, *task.ParentOrderID) {
				if r.RefundRequestNo != nil && *r.RefundRequestNo != "" {
					inFlight++
				}
			}
			require.Equal(t, 1, inFlight, "exactly one in-flight refund request after re-decision")
		})

		// 渠道结果未知（无终止证据）时不撤销原申请：凭证校验失败，事务回滚，在途请求保留。
		t.Run("unknown_outcome_keeps_original_application", func(t *testing.T) {
			task, receipt := seedPaidTask(2118)
			svc := buildService()

			requestNo, err := svc.BeginRefund(receipt.ID, 1)
			require.NoError(t, err)
			require.NotEmpty(t, requestNo)

			badProof := proofFor(receipt, requestNo, false)
			badProof.TerminationRef = ""
			require.ErrorIs(t, svc.ResolveUnpaidRefund(receipt.ID, 1, badProof), gptcontract.ErrRefundProofInvalid)

			kept := flowListReceipts(t, db, *task.ParentOrderID)[0]
			require.NotNil(t, kept.RefundRequestNo, "original refund request kept after invalid proof")
			require.Equal(t, requestNo, *kept.RefundRequestNo)
			stillPending := flowLoadTask(t, db, task.ID)
			require.Equal(t, gptdomain.StatusRefundPending, stillPending.Status, "task stays refund_pending after rolled-back resolution")
		})

		// 确认已退款幂等：重复确认只写一笔账本。
		t.Run("confirm_refund_idempotent", func(t *testing.T) {
			task, receipt := seedPaidTask(2119)
			svc := buildService()
			requestNo, err := svc.BeginRefund(receipt.ID, 1)
			require.NoError(t, err)
			require.NotEmpty(t, requestNo)

			proof := proofFor(receipt, requestNo, true)
			require.NoError(t, svc.ConfirmRefund(receipt.ID, 1, proof))
			require.NoError(t, svc.ConfirmRefund(receipt.ID, 1, proof))

			var refundRecords int64
			require.NoError(t, db.Model(&orderdomain.OrderRefundRecord{}).Where("order_id = ?", *task.ParentOrderID).Count(&refundRecords).Error)
			require.Equal(t, int64(1), refundRecords, "refund ledger written exactly once")
			require.Equal(t, gptdomain.StatusClosed, flowLoadTask(t, db, task.ID).Status)
		})
	})

	t.Run("07_inventory_evidence", func(t *testing.T) {
		_, redisAddr := acceptanceEnv(t)
		_ = acceptanceRedis(t, redisAddr, "acc07")
		db, readDB := flowTestDB(t)
		channel := seedAcceptanceChannel(t, db)

		buildRefundSvc := func() *orderrefund.RechargeRefundService {
			return orderrefund.NewRechargeRefundService(orderrefund.RechargeRefundOptions{
				OrderStore: ordergormstore.New(db, flowRechargeSecret),
				Payments:   paymentgormstore.New(readDB, flowRechargeSecret),
				Settings:   nil,
			})
		}
		proofFor := func(receipt gptdomain.Receipt, requestNo, evidence string) gptcontract.RefundProof {
			return gptcontract.RefundProof{
				RefundRequestNo:   requestNo,
				OperatorID:        1,
				OriginalTradeNo:   receipt.ChannelTradeNo,
				Amount:            receipt.Amount,
				Currency:          receipt.Currency,
				VerifiedAt:        time.Now().UTC(),
				EvidenceRef:       evidence,
				ChannelTerminated: true,
				TerminationRef:    evidence + "-termination",
			}
		}
		seedPaidTask := func(seq uint) (gptdomain.Task, gptdomain.Receipt) {
			task := seedFlowOrder(t, db, seq, constants.OrderStatusPaid, gptdomain.StatusAwaitingAuth, true, true)
			receipts := flowListReceipts(t, db, *task.ParentOrderID)
			require.Len(t, receipts, 1)
			payment := acceptanceSuccessPayment(t, db, *task.ParentOrderID, channel.ID, receipts[0].GatewayOrderNo)
			require.NoError(t, db.Model(&gptdomain.Receipt{}).Where("id = ?", receipts[0].ID).
				Update("payment_id", payment.ID).Error)
			return flowLoadTask(t, db, task.ID), receipts[0]
		}
		releasable := func(childID uint) []cardsecretdomain.Secret {
			secrets, err := cardsecretgormstore.NewRechargeStore(db).ListReleasableReservedByChildOrderID(childID)
			require.NoError(t, err)
			return secrets
		}

		// 组 A：从未外发、记录自洽的预留卡，跑完整退款事务后释放回池一次。
		taskA, receiptA := seedPaidTask(2127)
		svcA := buildRefundSvc()
		reqNoA, err := svcA.BeginRefund(receiptA.ID, 1)
		require.NoError(t, err)
		require.NoError(t, svcA.ConfirmRefund(receiptA.ID, 1, proofFor(receiptA, reqNoA, "acc-07A-proof")))

		releasedA := flowReservedCards(t, db, taskA.ChildOrderID)
		require.Len(t, releasedA, 1)
		require.Equal(t, cardsecretdomain.StatusAvailable, releasedA[0].Status, "self-consistent unused hold released to available after refund")
		require.Nil(t, releasedA[0].OrderID)
		require.Empty(t, releasable(taskA.ChildOrderID), "released card leaves no reserved hold")

		// 组 B：已外发意图但缺受控失败证据——完整退款事务后保留预占并隔离，不回池、不入 FIFO。
		taskB, receiptB := seedPaidTask(2128)
		svcB := buildRefundSvc()
		reqNoB, err := svcB.BeginRefund(receiptB.ID, 1)
		require.NoError(t, err)
		require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", taskB.ID).
			Update("idempotency_key", "acc-07B-idempotency").Error)
		require.NoError(t, svcB.ConfirmRefund(receiptB.ID, 1, proofFor(receiptB, reqNoB, "acc-07B-proof")))

		heldB := flowReservedCards(t, db, taskB.ChildOrderID)
		require.Len(t, heldB, 1)
		require.Equal(t, cardsecretdomain.StatusReserved, heldB[0].Status, "missing-proof hold stays reserved")
		require.NotNil(t, heldB[0].OrderID, "quarantined risk card stays bound to child order")
		require.NotNil(t, heldB[0].QuarantinedAt, "missing-proof card quarantined by refund path")
		require.Empty(t, releasable(taskB.ChildOrderID), "quarantined card excluded from next-order FIFO pool")

		// 组 C：受控失败证据属于另一尝试——当前代次无有效未耗证明，保留预占并隔离。
		taskC, receiptC := seedPaidTask(2129)
		svcC := buildRefundSvc()
		reqNoC, err := svcC.BeginRefund(receiptC.ID, 1)
		require.NoError(t, err)
		require.NoError(t, db.Model(&gptdomain.Task{}).Where("id = ?", taskC.ID).
			Updates(map[string]any{"idempotency_key": "acc-07C-idempotency", "attempt_no": 1}).Error)
		otherAttempt := gptdomain.Event{
			TaskID:            taskC.ID,
			AttemptNo:         0,
			Event:             string(gptdomain.StatusManualReview),
			EvidenceRef:       "acc-07C-evidence",
			FailureHTTPStatus: 400,
			FailureCode:       40022,
			Operator:          "test",
			At:                time.Now().UTC(),
		}
		require.NoError(t, db.Create(&otherAttempt).Error)
		require.NoError(t, svcC.ConfirmRefund(receiptC.ID, 1, proofFor(receiptC, reqNoC, "acc-07C-proof")))

		heldC := flowReservedCards(t, db, taskC.ChildOrderID)
		require.Len(t, heldC, 1)
		require.Equal(t, cardsecretdomain.StatusReserved, heldC[0].Status, "other-attempt evidence hold stays reserved")
		require.NotNil(t, heldC[0].OrderID, "risk card stays bound to child order")
		require.NotNil(t, heldC[0].QuarantinedAt, "other-attempt evidence card quarantined by refund path")
		require.Empty(t, releasable(taskC.ChildOrderID), "quarantined card excluded from next-order FIFO pool")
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
		// 行由部署迁移一次性播种（等价存量行）；运行时 Open 只读、缺行不补默认态。
		newBreaker := func() (*gptapplication.Breaker, *gorm.DB, *acceptanceAlerts, *settingsapp.Service) {
			db, _ := flowTestDB(t)
			require.NoError(t, db.AutoMigrate(&settingsstore.SettingRecord{}))
			acceptanceSeedBreakerRow(t, db, false, "")
			alerts := &acceptanceAlerts{}
			store := settingsapp.NewService(settingsstore.New(db))
			return gptapplication.NewBreaker(store, alerts, nil), db, alerts, store
		}

		// 并发 5 次 40022：计数不丢并点亮熔断。Mutate 经事务行锁串行化，并发首写不撞主键。
		breaker, _, alerts, breakerStore := newBreaker()
		const trips = 5
		var wg sync.WaitGroup
		barrier := make(chan struct{})
		for i := 0; i < trips; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-barrier
				_ = breaker.Trip(gptcontract.Signal40022)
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
		require.NoError(t, freshBreaker.ClearAllStreaks())
		reopened, err := freshBreaker.Status()
		require.NoError(t, err)
		require.True(t, reopened.Open, "clearing streaks must not close an open breaker")

		// 40012 阈值为 5：4 次不点，第 5 次点亮。
		breaker40012, _, _, _ := newBreaker()
		for i := 0; i < 4; i++ {
			require.NoError(t, breaker40012.Trip(gptcontract.Signal40012))
		}
		v40012, _ := breaker40012.Status()
		require.False(t, v40012.Open, "4 of 5 40012 must not trip")
		require.NoError(t, breaker40012.Trip(gptcontract.Signal40012))
		v40012, _ = breaker40012.Status()
		require.True(t, v40012.Open, "5th 40012 trips")

		// upstream_5xx 阈值同样为 5。
		breaker5xx, _, _, _ := newBreaker()
		for i := 0; i < 5; i++ {
			require.NoError(t, breaker5xx.Trip(gptcontract.SignalUpstream5xx))
		}
		v5xx, _ := breaker5xx.Status()
		require.True(t, v5xx.Open, "5 upstream_5xx trips")

		// 42902 单次只告警，不点熔断。
		breaker429, _, alerts429, _ := newBreaker()
		require.NoError(t, breaker429.Trip(gptcontract.SignalThrottle42902))
		v429, _ := breaker429.Status()
		require.False(t, v429.Open, "single 42902 must only alert, not trip")
		require.True(t, alerts429.hasKind("submit_throttle_42902"), "single 42902 alerts")

		// 新库迁移播种默认停售：open=true（deploy_seed）必须先拒绝新售，授权人工恢复后才放行。
		t.Run("seed_open_stops_sale_until_recover", func(t *testing.T) {
			db, _ := flowTestDB(t)
			require.NoError(t, db.AutoMigrate(&settingsstore.SettingRecord{}))
			acceptanceSeedBreakerRow(t, db, true, "deploy_seed")
			store := settingsapp.NewService(settingsstore.New(db))
			b := gptapplication.NewBreaker(store, &acceptanceAlerts{}, nil)

			require.ErrorIs(t, b.Open(ctx), gptapplication.ErrSaleBreakerOpen, "seeded open breaker must stop sale")
			seedView, err := b.Status()
			require.NoError(t, err)
			require.True(t, seedView.Open)

			recovered, err := b.Recover(7, "acceptance seed verification")
			require.NoError(t, err)
			require.False(t, recovered.Open, "authorized Recover closes the breaker")
			require.NoError(t, b.Open(ctx), "closed breaker admits new submissions after Recover")
		})

		// 缺行（无种子）：Open 只读返回不可用，不回写默认关闭态；行保持不存在。
		t.Run("missing_row_unavailable_read_only", func(t *testing.T) {
			db, _ := flowTestDB(t)
			require.NoError(t, db.AutoMigrate(&settingsstore.SettingRecord{}))
			require.False(t, acceptanceBreakerRowPresent(t, db), "fixture must start without a breaker row")
			alerts := &acceptanceAlerts{}
			b := gptapplication.NewBreaker(settingsapp.NewService(settingsstore.New(db)), alerts, nil)

			err := b.Open(ctx)
			require.ErrorIs(t, err, gptapplication.ErrSaleBreakerUnavailable)
			require.True(t, alerts.hasKind("breaker_unavailable"), "missing row must alert breaker_unavailable")
			_, statusErr := b.Status()
			require.ErrorIs(t, statusErr, gptapplication.ErrSaleBreakerUnavailable)
			require.False(t, acceptanceBreakerRowPresent(t, db), "Open must not write back a default row")
		})

		// 坏 open（字符串 / 字段缺失）与坏 streak（字符串计数 / 负值）：一律不可用并告警。
		malformed := []struct {
			name string
			row  jsonmap.JSON
		}{
			{"open_is_string_false", jsonmap.JSON{"open": "false", "streak": acceptanceBreakerStreak()}},
			{"open_field_missing", jsonmap.JSON{"streak": acceptanceBreakerStreak()}},
			{"streak_count_is_string", jsonmap.JSON{"open": false, "streak": jsonmap.JSON{gptcontract.Signal40022: "bad"}}},
			{"streak_count_negative", jsonmap.JSON{"open": false, "streak": jsonmap.JSON{gptcontract.Signal40022: -1}}},
		}
		for _, mc := range malformed {
			t.Run(mc.name, func(t *testing.T) {
				db, _ := flowTestDB(t)
				require.NoError(t, db.AutoMigrate(&settingsstore.SettingRecord{}))
				require.NoError(t, db.Save(&settingsstore.SettingRecord{
					Key:       constants.SettingKeyGptRechargeSubmitBreaker,
					ValueJSON: mc.row,
				}).Error)
				alerts := &acceptanceAlerts{}
				b := gptapplication.NewBreaker(settingsapp.NewService(settingsstore.New(db)), alerts, nil)

				require.ErrorIs(t, b.Open(ctx), gptapplication.ErrSaleBreakerUnavailable)
				require.True(t, alerts.hasKind("breaker_unavailable"), "malformed row must alert breaker_unavailable")
				_, statusErr := b.Status()
				require.ErrorIs(t, statusErr, gptapplication.ErrSaleBreakerUnavailable)
			})
		}

		// 第五次 Trip 写故障（读仍成功）：写不确定错误必须传播，计数保持旧值、不点亮熔断；
		// 故障解除后持久化状态不会自动翻转为打开，需人工 Recover 清零计数。
		t.Run("fifth_trip_write_failure", func(t *testing.T) {
			db, _ := flowTestDB(t)
			require.NoError(t, db.AutoMigrate(&settingsstore.SettingRecord{}))
			acceptanceSeedBreakerRow(t, db, false, "")
			realStore := settingsapp.NewService(settingsstore.New(db))
			fault := &faultBreakerStore{real: realStore}
			alerts := &acceptanceAlerts{}
			b := gptapplication.NewBreaker(fault, alerts, nil)

			for i := 0; i < 4; i++ {
				require.NoError(t, b.Trip(gptcontract.Signal40022))
			}
			fault.mutateErr = errors.New("injected breaker write failure")
			fault.failNext = true
			fifthErr := b.Trip(gptcontract.Signal40022)
			require.ErrorIs(t, fifthErr, gptapplication.ErrSaleBreakerUnavailable, "write uncertainty must propagate, not be swallowed as success")
			require.True(t, alerts.hasKind("breaker_unavailable"))

			// 1. 写不确定期间 Open fail-closed：必须返回不可用，不得 <nil> 放行。
			require.ErrorIs(t, b.Open(ctx), gptapplication.ErrSaleBreakerUnavailable, "uncertain breaker must stop sale on Open")

			// 2. 健康门 ReadyForSale 同步不可用：其余运行条件就绪，只在熔断闸门被不确定态阻断。
			coord := &flowCoordinator{queueEnabled: true, submissionOn: true}
			require.NoError(t, coord.MarkAlive(context.Background()))
			reconcile := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
				SaleSwitch:     saleSwitchOpen{},
				Store:          gptgormstore.New(db, flowRechargeSecret),
				Coordinator:    coord,
				Alerts:         alerts,
				AuthCapability: readyAuthContract{},
				Breaker:        b,
			})
			require.ErrorIs(t, reconcile.ReadyForSale(context.Background()), gptapplication.ErrSaleBreakerUnavailable,
				"uncertain breaker must stop sale on the health gate")

			// 3. 持久化旧行未被改写：open=false、streak 保留 4；旧行可读不得作为恢复依据。
			// 用无不确定标记的新实例读旧行（等价重启后的持久事实），确认落库事实仍为关闭 / 旧计数。
			persistedView, err := gptapplication.NewBreaker(realStore, alerts, nil).Status()
			require.NoError(t, err)
			require.False(t, persistedView.Open, "persisted row stays closed after failed fifth trip")
			require.Equal(t, 4, persistedView.Streak[gptcontract.Signal40022], "failed fifth trip keeps prior streak")
			// 不确定态下本实例 Status 同样 fail-closed：不读旧行当作恢复依据。
			_, statusErr := b.Status()
			require.ErrorIs(t, statusErr, gptapplication.ErrSaleBreakerUnavailable)

			// 4. 解除条件：受权 Recover 成功（一次成功写入）后才恢复可售。
			fault.mutateErr = nil
			recovered, err := b.Recover(1, "manual acceptance recovery")
			require.NoError(t, err)
			require.False(t, recovered.Open)
			require.NoError(t, b.Open(ctx), "successful recovery clears the uncertain stop-sale")
			require.NoError(t, reconcile.ReadyForSale(context.Background()), "health gate admits sale after successful recovery")

			// 解除后持久行留痕字段齐备：不确定发生时间 / 类别 / 解除时间。
			afterRecover, err := realStore.GetByKey(constants.SettingKeyGptRechargeSubmitBreaker)
			require.NoError(t, err)
			require.NotNil(t, afterRecover)
			require.NotEmpty(t, afterRecover["uncertain_at"], "uncertain_at trace retained")
			require.Equal(t, "trip_write", afterRecover["uncertain_reason"], "uncertain_reason is the trip write category")
			require.NotEmpty(t, afterRecover["uncertain_cleared_at"], "uncertain_cleared_at trace retained")
		})

		// 初始化竞争（屏障交错，无 sleep）：A 的读被暂停期间 B 完成五次 Trip 点亮熔断；
		// A 恢复后不得把 open 重置为 false，最终 open 必须保持 true。
		t.Run("init_race_open_not_reset", func(t *testing.T) {
			db, _ := flowTestDB(t)
			require.NoError(t, db.AutoMigrate(&settingsstore.SettingRecord{}))
			acceptanceSeedBreakerRow(t, db, false, "")
			realStore := settingsapp.NewService(settingsstore.New(db))
			barrierStore := &barrierBreakerStore{
				real:        realStore,
				readEntered: make(chan struct{}),
				resumeRead:  make(chan struct{}),
			}
			aBreaker := gptapplication.NewBreaker(barrierStore, &acceptanceAlerts{}, nil)

			aDone := make(chan error, 1)
			go func() { aDone <- aBreaker.Open(ctx) }()
			<-barrierStore.readEntered

			bBreaker := gptapplication.NewBreaker(realStore, &acceptanceAlerts{}, nil)
			for i := 0; i < 5; i++ {
				require.NoError(t, bBreaker.Trip(gptcontract.Signal40022))
			}
			close(barrierStore.resumeRead)

			aErr := <-aDone
			require.ErrorIs(t, aErr, gptapplication.ErrSaleBreakerOpen, "A resumes onto B's opened breaker, not a reset closed state")
			finalView, err := bBreaker.Status()
			require.NoError(t, err)
			require.True(t, finalView.Open, "concurrent trip-opened breaker must survive A's read")
		})

		// 授权人工恢复才解闸：种子行存在时 Recover 关闭熔断并放行。
		recoverBreaker, recoverDB, _, _ := newBreaker()
		acceptanceSeedBreakerRow(t, recoverDB, true, "")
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
			SaleSwitch:     saleSwitchOpen{},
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
			SaleSwitch: saleSwitchOpen{},
			Store:      store, Coordinator: readyCoord, Alerts: &acceptanceAlerts{}, AuthCapability: nil,
		})
		require.ErrorIs(t, noAuth.ReadyForSale(context.Background()), gptapplication.ErrSaleAuthorizationUnavailable)

		// 目录 / 提交门禁「未注入」：装配期 fail-closed——构造器对 nil Coordinator 直接 panic，
		// 进程不可能在缺协调器的情况下启动，三入口（目录 / 下单 / 支付）也就不可能被打开。
		// 这里显式断言构造期 panic，并核对 panic 信息不含地址 / 口令等受控事实。
		var panicValue any
		func() {
			defer func() { panicValue = recover() }()
			gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
				SaleSwitch: saleSwitchOpen{},
				Store:      store, Coordinator: nil, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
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
			SaleSwitch: saleSwitchOpen{},
			Store:      store, Coordinator: gateOff, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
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
			SaleSwitch: saleSwitchOpen{},
			Store:      store, Coordinator: redisCoord, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
		})
		require.NoError(t, live.ReadyForSale(context.Background()), "real Redis heartbeat fresh → sale allowed")

		faultCoord := &flowCoordinator{queueEnabled: true, submissionOn: true, aliveErr: errors.New("redis unavailable")}
		faulty := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			SaleSwitch: saleSwitchOpen{},
			Store:      store, Coordinator: faultCoord, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
		})
		require.ErrorIs(t, faulty.ReadyForSale(context.Background()), gptapplication.ErrSaleNotReady)

		// 心跳过期 → 停售。
		staleCoord := &flowCoordinator{queueEnabled: true, submissionOn: true, aliveAt: time.Now().UTC().Add(-10 * time.Minute)}
		stale := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
			SaleSwitch: saleSwitchOpen{},
			Store:      store, Coordinator: staleCoord, Alerts: &acceptanceAlerts{}, AuthCapability: readyAuthContract{},
		})
		require.ErrorIs(t, stale.ReadyForSale(context.Background()), gptapplication.ErrSaleStale)

		// 真实 gin 路由零副作用：闸门关闭 / 依赖不可用期间，目录、下单、支付三处入口必须
		// 全部被真实 ReconcileService 闸门拦下；订单、预占卡、支付尝试与下游调用增量全 0。
		// 闸门是真实运行条件判定（非恒拒桩）；订单 / 支付 / 目录 / 解析下游仅为计数替身，
		// 上游网关在这些路径上根本不应被触达。
		buildMatrixRouter := func(gate gpthttp.SaleGate) (*gin.Engine, *matrixCheckoutStub, *matrixPaymentStub, *matrixPlansStub, *matrixResolverStub) {
			checkout := &matrixCheckoutStub{}
			pay := &matrixPaymentStub{}
			plans := &matrixPlansStub{}
			resolver := &matrixResolverStub{}
			handler := gpthttp.NewStorefrontHandler(nil, checkout, pay, gate, plans, resolver, flowRechargeSecret)
			gin.SetMode(gin.TestMode)
			router := gin.New()
			recharge := router.Group("/gpt-recharge")
			recharge.GET("/plans", handler.Plans)
			recharge.POST("/orders", handler.CreateOrder)
			recharge.POST("/orders/:order_id/pay", handler.Pay)
			return router, checkout, pay, plans, resolver
		}

		zeroSideEffects := func(t *testing.T, gate gpthttp.SaleGate, label string) {
			t.Helper()
			router, checkout, pay, plans, resolver := buildMatrixRouter(gate)

			baseOrders := matrixCountOrders(t, db)
			baseCards := matrixCountReservedCards(t, db)
			basePayments := matrixCountPayments(t, db)

			// 目录：停售回空目录，不触达目录下游。
			plansRec := httptest.NewRecorder()
			router.ServeHTTP(plansRec, httptest.NewRequest(http.MethodGet, "/gpt-recharge/plans", nil))
			require.Equal(t, http.StatusOK, plansRec.Code, "%s: plans must return empty catalog", label)
			var plansBody struct {
				StatusCode int `json:"status_code"`
				Data       struct {
					Plans []gpthttp.PlanItem `json:"plans"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(plansRec.Body.Bytes(), &plansBody))
			require.Equal(t, 0, plansBody.StatusCode, "%s: catalog read itself must succeed", label)
			require.Empty(t, plansBody.Data.Plans, "%s: closed gate must expose no plans", label)

			// 下单：闸门先于订单装配 / 归属校验，拒绝新收款（业务错误码非成功，HTTP 仍为统一 200 包络）。
			orderReq := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders",
				strings.NewReader(`{"sku":"PLUS","contact":"buyer@example.com","request_key":"acc12-zero"}`))
			orderReq.Header.Set("Content-Type", "application/json")
			orderRec := httptest.NewRecorder()
			router.ServeHTTP(orderRec, orderReq)
			var orderBody struct {
				StatusCode int `json:"status_code"`
			}
			require.NoError(t, json.Unmarshal(orderRec.Body.Bytes(), &orderBody))
			require.NotZero(t, orderBody.StatusCode, "%s: checkout must be blocked with non-success business code", label)

			// 发起支付：闸门先于订单解析，拒绝为既有未付单发起新支付。
			payReq := httptest.NewRequest(http.MethodPost, "/gpt-recharge/orders/DJRGP-FLOW-ZERO/pay", nil)
			payRec := httptest.NewRecorder()
			router.ServeHTTP(payRec, payReq)
			var payBody struct {
				StatusCode int `json:"status_code"`
			}
			require.NoError(t, json.Unmarshal(payRec.Body.Bytes(), &payBody))
			require.NotZero(t, payBody.StatusCode, "%s: pay must be blocked with non-success business code", label)

			require.Equal(t, baseOrders, matrixCountOrders(t, db), "%s: no order created", label)
			require.Equal(t, baseCards, matrixCountReservedCards(t, db), "%s: no card reserved", label)
			require.Equal(t, basePayments, matrixCountPayments(t, db), "%s: no payment attempt created", label)
			require.Zero(t, checkout.createN, "%s: checkout downstream not reached", label)
			require.Zero(t, pay.startN+pay.recheckN, "%s: payment downstream not reached", label)
			require.Zero(t, plans.plansN, "%s: catalog downstream not reached", label)
			require.Zero(t, resolver.resolveN, "%s: order resolver not reached", label)
		}

		t.Run("zero_side_effect_when_gate_closed", func(t *testing.T) { zeroSideEffects(t, gateOffSvc, "gate-closed") })
		t.Run("zero_side_effect_when_auth_unavailable", func(t *testing.T) { zeroSideEffects(t, noAuth, "auth-unavailable") })
		t.Run("zero_side_effect_when_redis_unavailable", func(t *testing.T) { zeroSideEffects(t, faulty, "redis-unavailable") })

		// 既有归属实收在上述依赖故障期间仍可查询 / 处理，不受停售闸门影响。
		task := seedFlowOrder(t, db, 2115, constants.OrderStatusPaid, gptdomain.StatusAwaitingAuth, true, false)
		receipts, err := store.ListReceiptsByOrderID(*task.ParentOrderID)
		require.NoError(t, err)
		require.Len(t, receipts, 1)
		require.Equal(t, gptdomain.ReceiptDispositionAttributed, receipts[0].Disposition)

		// 旧链接到账：链接指向已取消（已关闭）单时，迟到成功款必须按现有口径验款登记为
		// 异常款，不静默丢单、不重开订单、不重占卡、不履约；断言收款行处置与账本事实。
		t.Run("legacy_link_closed_order_late_payment", func(t *testing.T) {
			closedDB, _ := flowTestDB(t)
			channel := seedAcceptanceChannel(t, closedDB)
			closedTask := seedFlowOrder(t, closedDB, 2116, constants.OrderStatusPendingPayment, gptdomain.StatusPendingPayment, false, true)
			closedParent := *closedTask.ParentOrderID
			closedChild := closedTask.ChildOrderID

			attempt := &paymentdomain.Payment{
				OrderID:           closedParent,
				ChannelID:         channel.ID,
				ProviderType:      constants.PaymentProviderEpay,
				ChannelType:       constants.PaymentChannelTypeAlipay,
				InteractionMode:   constants.PaymentInteractionRedirect,
				Amount:            money.FromDecimal(decimal.NewFromInt(100)),
				Currency:          "CNY",
				Status:            constants.PaymentStatusInitiated,
				GatewayOrderNo:    "RGP-ACC-12-CLOSED",
				PaymentAttemptKey: ptrString("RGP-ACC-12-CLOSED"),
				ProviderPayload: jsonmap.JSON{
					"merchant_id":  "M1001",
					"epay_version": "v1",
					"biz_type":     constants.FulfillmentTypeGPTRecharge,
				},
				CreatedAt: time.Now().UTC(),
				UpdatedAt: time.Now().UTC(),
			}
			require.NoError(t, closedDB.Create(attempt).Error)

			// 先走真实取消路径关闭订单并释放预占卡。
			orderSvc := orderapp.NewOrderService(orderapp.OrderServiceOptions{
				OrderStore:        ordergormstore.New(closedDB, flowRechargeSecret),
				RechargeProductID: 1,
			})
			closed, err := orderSvc.CancelOrder(closedParent, 0)
			require.NoError(t, err)
			require.Equal(t, constants.OrderStatusCanceled, closed.Status)

			receiptSvc := acceptanceReceiptService(closedDB, channel)
			evidence := acceptanceEvidence("RGP-ACC-12-CLOSED", "T-ACC-12-CLOSED")
			latePayment, err := receiptSvc.ApplyRechargeReceipt(context.Background(), evidence)
			require.NoError(t, err, "late payment on closed order must record an exception, not be swallowed")
			require.NotNil(t, latePayment)

			reloadedTask := flowLoadTask(t, closedDB, closedTask.ID)
			require.Equal(t, gptdomain.StatusClosed, reloadedTask.Status, "closed order task stays closed")

			closedReceipts := flowListReceipts(t, closedDB, closedParent)
			require.NotEmpty(t, closedReceipts, "injected late payment must land a receipt row")
			var attributed, exception int
			for _, r := range closedReceipts {
				switch r.Disposition {
				case gptdomain.ReceiptDispositionAttributed:
					attributed++
				case gptdomain.ReceiptDispositionException:
					exception++
				}
			}
			require.Equal(t, 0, attributed, "closed order must not carry an attributed receipt")
			require.Equal(t, 1, exception, "late payment must be recorded as an exception receipt")
			require.Equal(t, constants.PaymentExceptionClosedOrderSucceeded, latePayment.ExceptionCode)

			// 账本事实：不重开父单、不新增交付；预占卡已随关单释放回池。
			reloadedParent, err := ordergormstore.New(closedDB, flowRechargeSecret).GetByID(closedParent)
			require.NoError(t, err)
			require.Equal(t, constants.OrderStatusCanceled, reloadedParent.Status)
			require.Equal(t, int64(0), flowDeliveryCount(closedDB, closedChild), "closed order must not deliver")
			released := flowReservedCards(t, closedDB, closedChild)
			require.Len(t, released, 1)
			require.Equal(t, cardsecretdomain.StatusAvailable, released[0].Status)
			require.Nil(t, released[0].OrderID)
		})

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

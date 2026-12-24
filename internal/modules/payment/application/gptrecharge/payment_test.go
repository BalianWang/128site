package gptrecharge

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	paymentgormstore "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const (
	testRechargeSiteID   = "main"
	testRechargeDigest   = "browser-digest-abc"
	testRechargeSKU      = "PLUS"
	testRechargeMerchant = "M1001"
	testRechargeSecret   = "test-guest-credential-secret-with-32-bytes"
)

func setupRechargePaymentDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_recharge_payment_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&paymentdomain.PaymentChannel{},
		&paymentdomain.Payment{},
		&fulfillmentdomain.Fulfillment{},
		&gptdomain.Task{},
		&gptdomain.Receipt{},
		&gptdomain.Event{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

type fakeCreator struct {
	mu          sync.Mutex
	calls       int
	payURL      string
	err         error
	lastOrderID uint
	lastChannel uint
}

func (f *fakeCreator) CreatePayment(_ context.Context, orderID, channelID uint) (paymentcontract.PaymentStart, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastOrderID = orderID
	f.lastChannel = channelID
	return paymentcontract.PaymentStart{
		PaymentID:      1,
		GatewayOrderNo: "RGP-FAKE",
		Status:         constants.PaymentStatusPending,
		PayURL:         f.payURL,
	}, f.err
}

type fakeVerifier struct {
	mu       sync.Mutex
	evidence paymentcontract.EpayEvidence
	err      error
	queried  []string
}

func (f *fakeVerifier) VerifyRecharge(_ jsonmap.JSON, _ map[string][]string) (paymentcontract.EpayEvidence, error) {
	return f.evidence, f.err
}

func (f *fakeVerifier) QueryRecharge(_ context.Context, _ jsonmap.JSON, gatewayNo string) (paymentcontract.EpayEvidence, error) {
	f.mu.Lock()
	f.queried = append(f.queried, gatewayNo)
	evidence := f.evidence
	evidence.GatewayOrderNo = gatewayNo
	f.mu.Unlock()
	return evidence, f.err
}

type rechargeOrderOpts struct {
	BizType       string
	Version       uint64
	ExpiresAt     time.Time
	ProductID     uint
	AccessVersion uint64
	Digest        string
}

func seedRechargeOrder(t *testing.T, db *gorm.DB, opts rechargeOrderOpts) uint {
	t.Helper()
	digest := opts.Digest
	if digest == "" {
		digest = testRechargeDigest
	}
	now := time.Now().UTC().Truncate(time.Second)
	slot := gptcontract.PendingSlotDigest(testRechargeSiteID, digest, testRechargeSKU)
	parent := &orderdomain.Order{
		OrderNo:          "DJRGP-PARENT-" + fmt.Sprint(opts.ProductID),
		UserID:           0,
		Status:           constants.OrderStatusPendingPayment,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		WalletPaidAmount: money.FromDecimal(decimal.Zero),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		BizType:          opts.BizType,
		ExpiresAt:        &opts.ExpiresAt,
		ClientIP:         "203.0.113.10",
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(parent).Error; err != nil {
		t.Fatalf("create parent order failed: %v", err)
	}
	child := &orderdomain.Order{
		OrderNo:          "DJRGP-CHILD-" + fmt.Sprint(opts.ProductID),
		ParentID:         &parent.ID,
		UserID:           0,
		Status:           constants.OrderStatusPendingPayment,
		Currency:         "CNY",
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		WalletPaidAmount: money.FromDecimal(decimal.Zero),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		BizType:          opts.BizType,
		ExpiresAt:        &opts.ExpiresAt,
		ClientIP:         "203.0.113.10",
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(child).Error; err != nil {
		t.Fatalf("create child order failed: %v", err)
	}
	item := &orderdomain.OrderItem{
		OrderID:         child.ID,
		ProductID:       opts.ProductID,
		SKUID:           opts.ProductID + 100,
		SKUSnapshotJSON: jsonmap.JSON{"sku_code": testRechargeSKU},
		TitleJSON:       jsonmap.JSON{"zh-CN": "充值套餐"},
		Quantity:        1,
		UnitPrice:       money.FromDecimal(decimal.NewFromInt(100)),
		TotalPrice:      money.FromDecimal(decimal.NewFromInt(100)),
		FulfillmentType: constants.FulfillmentTypeGPTRecharge,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(item).Error; err != nil {
		t.Fatalf("create order item failed: %v", err)
	}
	task := &gptdomain.Task{
		TenantID:      testRechargeSiteID,
		ParentOrderID: &parent.ID,
		ChildOrderID:  child.ID,
		RequestKey:    "req-key-" + fmt.Sprint(opts.ProductID),
		Status:        gptdomain.StatusPendingPayment,
		PendingSlot:   &slot,
		Version:       opts.Version,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("create recharge task failed: %v", err)
	}
	return parent.ID
}

func seedChannel(t *testing.T, db *gorm.DB, providerType, channelType string, active bool) uint {
	t.Helper()
	channel := &paymentdomain.PaymentChannel{
		Name:            "易支付支付宝",
		ProviderType:    providerType,
		ChannelType:     channelType,
		InteractionMode: constants.PaymentInteractionRedirect,
		ConfigJSON: jsonmap.JSON{
			"merchant_id":  testRechargeMerchant,
			"epay_version": "v2",
			"gateway_url":  "https://epay.example.com",
		},
		IsActive: active,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}
	if err := db.Model(channel).Update("is_active", active).Error; err != nil {
		t.Fatalf("update channel active flag failed: %v", err)
	}
	return channel.ID
}

func newTestService(db *gorm.DB, cfg Config, creator Creator, verifier paymentcontract.EpayRechargeVerifier) *Service {
	paymentStore := paymentgormstore.New(db, testRechargeSecret)
	channelStore := paymentgormstore.NewChannelStore(db)
	return NewService(Options{
		Config:       cfg,
		PaymentStore: paymentStore,
		ChannelStore: channelStore,
		Creator:      creator,
		Verifier:     verifier,
	})
}

func defaultConfig(channelID uint) Config {
	return Config{
		Enabled:         true,
		ProductID:       "1",
		EpayChannelID:   channelID,
		MerchantBaseURL: "https://epay.example.com",
		KeySource:       "app.secret_key",
	}
}

func TestEpayRechargeStart(t *testing.T) {
	t.Run("reuse_pending_attempt_single_outbound", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, constants.PaymentProviderEpay, constants.PaymentChannelTypeAlipay, true)
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		creator := &fakeCreator{payURL: "https://epay.example.com/pay/RGP-1"}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)

		first, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
		if err != nil {
			t.Fatalf("first start failed: %v", err)
		}
		if first.GatewayOrderNo == "" {
			t.Fatal("first gateway order no must be persisted")
		}
		if first.PayURL == "" {
			t.Fatal("first result should carry provider redirect URL")
		}

		second, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
		if err != nil {
			t.Fatalf("second start failed: %v", err)
		}
		if second.GatewayOrderNo != first.GatewayOrderNo {
			t.Fatalf("reused gateway no mismatch: first=%s second=%s", first.GatewayOrderNo, second.GatewayOrderNo)
		}
		if creator.calls != 1 {
			t.Fatalf("creator outbound calls=%d, want 1 (reuse pending attempt)", creator.calls)
		}
	})

	t.Run("duplicate_gateway_no_second_order_no_outbound", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, constants.PaymentProviderEpay, constants.PaymentChannelTypeAlipay, true)

		// 两个订单各自发起；网关单号生成器在测试中被固定为同一保留号，
		// 数据库唯一约束必须拦住第二条，且不得产生第二次外呼。
		oldGenerator := newRechargeGatewayOrderNo
		defer func() { newRechargeGatewayOrderNo = oldGenerator }()
		newRechargeGatewayOrderNo = func() string { return "RGP-DUP-1" }

		firstOrder := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		secondOrder := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 2, Digest: "browser-digest-def"})

		creator := &fakeCreator{payURL: "https://epay.example.com/pay/RGP-DUP-1"}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)

		if _, err := svc.StartRechargePayment(context.Background(), firstOrder, []byte(testRechargeDigest), 0); err != nil {
			t.Fatalf("first order start failed: %v", err)
		}
		if creator.calls != 1 {
			t.Fatalf("first order outbound calls=%d, want 1", creator.calls)
		}

		_, err := svc.StartRechargePayment(context.Background(), secondOrder, []byte("browser-digest-def"), 0)
		if err == nil {
			t.Fatal("second order must reject duplicate gateway order no")
		}
		if creator.calls != 1 {
			t.Fatalf("second order outbound calls=%d, want 1 (no second outbound)", creator.calls)
		}
	})

	t.Run("lost_create_response_queries_g1_first", func(t *testing.T) {
		t.Run("query_reports_paid", func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, constants.PaymentProviderEpay, constants.PaymentChannelTypeAlipay, true)
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			creator := &fakeCreator{err: paymentcontract.ErrGatewayRequestFailed}
			verifier := &fakeVerifier{evidence: paymentcontract.EpayEvidence{
				MerchantID:     testRechargeMerchant,
				GatewayOrderNo: "RGP-DUP-1",
				TradeNo:        "T1-1",
				PaymentType:    constants.PaymentChannelTypeAlipay,
				AmountRaw:      "100.00",
				Currency:       "CNY",
				Source:         paymentcontract.EpayEvidenceSourceQuery,
				Status:         constants.EpayTradeStatusSuccess,
			}}
			svc := newTestService(db, defaultConfig(channelID), creator, verifier)

			start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
			if err != nil {
				t.Fatalf("start failed: %v", err)
			}
			if start.Status != constants.PaymentStatusSuccess {
				t.Fatalf("status=%s, want success after G1 query", start.Status)
			}
			if start.Processing {
				t.Fatal("paid attempt must not be marked processing")
			}
			if len(verifier.queried) != 1 {
				t.Fatalf("verifier queries=%d, want 1", len(verifier.queried))
			}
			if creator.calls != 1 {
				t.Fatalf("creator calls=%d, want 1", creator.calls)
			}
		})

		t.Run("query_unknown_keeps_processing_no_second_link", func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, constants.PaymentProviderEpay, constants.PaymentChannelTypeAlipay, true)
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			creator := &fakeCreator{err: paymentcontract.ErrGatewayRequestFailed}
			verifier := &fakeVerifier{err: paymentcontract.ErrGatewayResponseInvalid}
			svc := newTestService(db, defaultConfig(channelID), creator, verifier)

			first, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
			if err != nil {
				t.Fatalf("start failed: %v", err)
			}
			if !first.Processing {
				t.Fatal("ambiguous attempt must be marked processing")
			}
			if first.PayURL != "" {
				t.Fatal("processing attempt must not carry a second link")
			}

			second, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
			if err != nil {
				t.Fatalf("second start failed: %v", err)
			}
			if !second.Processing {
				t.Fatal("reused ambiguous attempt must remain processing")
			}
			if second.GatewayOrderNo != first.GatewayOrderNo {
				t.Fatalf("gateway no changed: %s -> %s", first.GatewayOrderNo, second.GatewayOrderNo)
			}
			if creator.calls != 1 {
				t.Fatalf("creator calls=%d, want 1 (no second outbound)", creator.calls)
			}
		})
	})

	t.Run("callback_before_create_returns_success", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, constants.PaymentProviderEpay, constants.PaymentChannelTypeAlipay, true)
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		now := time.Now().UTC().Truncate(time.Second)
		paid := &paymentdomain.Payment{
			OrderID:         orderID,
			ChannelID:       channelID,
			ProviderType:    constants.PaymentProviderEpay,
			ChannelType:     constants.PaymentChannelTypeAlipay,
			InteractionMode: constants.PaymentInteractionRedirect,
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			Status:          constants.PaymentStatusSuccess,
			GatewayOrderNo:  "RGP-PAID-1",
			PaidAt:          &now,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		key := paid.GatewayOrderNo
		paid.PaymentAttemptKey = &key
		if err := db.Create(paid).Error; err != nil {
			t.Fatalf("seed paid payment failed: %v", err)
		}

		creator := &fakeCreator{}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)

		start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
		if err != nil {
			t.Fatalf("start failed: %v", err)
		}
		if start.Status != constants.PaymentStatusSuccess {
			t.Fatalf("status=%s, want success", start.Status)
		}
		if creator.calls != 0 {
			t.Fatalf("creator calls=%d, want 0 (callback already arrived)", creator.calls)
		}
	})

	t.Run("rejects_disabled", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, constants.PaymentProviderEpay, constants.PaymentChannelTypeAlipay, true)
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		cfg := defaultConfig(channelID)
		cfg.Enabled = false
		svc := newTestService(db, cfg, &fakeCreator{}, nil)

		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
		if !errors.Is(err, ErrRechargeDisabled) {
			t.Fatalf("err=%v, want ErrRechargeDisabled", err)
		}
	})

	rejectionCases := []struct {
		name         string
		providerType string
		channelType  string
		active       bool
		unknownID    bool
	}{
		{name: "rejects_non_epay_channel", providerType: constants.PaymentProviderOfficial, channelType: constants.PaymentChannelTypeAlipay, active: true},
		{name: "rejects_non_alipay_channel", providerType: constants.PaymentProviderEpay, channelType: constants.PaymentChannelTypeUsdt, active: true},
		{name: "rejects_wallet_channel", providerType: constants.PaymentProviderWallet, channelType: constants.PaymentChannelTypeBalance, active: true},
		{name: "rejects_inactive_channel", providerType: constants.PaymentProviderEpay, channelType: constants.PaymentChannelTypeAlipay, active: false},
		{name: "rejects_unknown_channel", providerType: constants.PaymentProviderEpay, channelType: constants.PaymentChannelTypeAlipay, active: true, unknownID: true},
	}

	for _, tc := range rejectionCases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := uint(999)
			if !tc.unknownID {
				channelID = seedChannel(t, db, tc.providerType, tc.channelType, tc.active)
			}
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

			creator := &fakeCreator{}
			svc := newTestService(db, defaultConfig(channelID), creator, nil)

			_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
			if err == nil {
				t.Fatal("expected channel rejection")
			}
			if creator.calls != 0 {
				t.Fatalf("creator calls=%d, want 0", creator.calls)
			}
		})
	}

	t.Run("rejects_expired_order", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, constants.PaymentProviderEpay, constants.PaymentChannelTypeAlipay, true)
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(-time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
		if err == nil {
			t.Fatal("expected expired order rejection")
		}
	})

	t.Run("rejects_stale_access_version", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, constants.PaymentProviderEpay, constants.PaymentChannelTypeAlipay, true)
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 3, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 1)
		if !errors.Is(err, ErrRechargeAccessVersion) {
			t.Fatalf("err=%v, want ErrRechargeAccessVersion", err)
		}
	})

	t.Run("rejects_non_recharge_order", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, constants.PaymentProviderEpay, constants.PaymentChannelTypeAlipay, true)
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: "", Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest), 0)
		if !errors.Is(err, ErrRechargeInvalid) {
			t.Fatalf("err=%v, want ErrRechargeInvalid", err)
		}
	})
}

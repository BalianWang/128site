package gptrecharge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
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
		&productdomain.Product{},
		&productdomain.ProductSKU{},
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&paymentdomain.PaymentChannel{},
		&paymentdomain.Payment{},
		&fulfillmentdomain.Fulfillment{},
		&gptdomain.Task{},
		&gptdomain.Receipt{},
		&gptdomain.Event{},
		&gptdomain.Session{},
		&cardsecretdomain.Batch{},
		&cardsecretdomain.Secret{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

type fakeCreator struct {
	mu            sync.Mutex
	calls         int
	payURL        string
	err           error
	lastOrderID   uint
	lastChannel   uint
	lastClientIP  string
	lastPaymentID uint
	lastGatewayNo string
	// duringCreate 在返回前调用，用来模拟"外呼这段时间里发生了别的事"
	// （回调抢先成功、真实适配器把尝试置失败等）。
	duringCreate func(paymentID uint)
}

func (f *fakeCreator) CreateRechargePayment(_ context.Context, input paymentcontract.RechargeCreateInput) (paymentcontract.PaymentStart, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastOrderID = input.OrderID
	f.lastChannel = input.ChannelID
	f.lastClientIP = input.ClientIP
	f.lastPaymentID = input.PaymentID
	f.lastGatewayNo = input.GatewayOrderNo
	if f.duringCreate != nil {
		f.duringCreate(input.PaymentID)
	}
	return paymentcontract.PaymentStart{
		PaymentID:      input.PaymentID,
		GatewayOrderNo: input.GatewayOrderNo,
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
	Currency      string
	ClientIP      string
	TotalAmount   int64
	OrderNo       string
}

func seedRechargeOrder(t *testing.T, db *gorm.DB, opts rechargeOrderOpts) uint {
	t.Helper()
	digest := opts.Digest
	if digest == "" {
		digest = testRechargeDigest
	}
	currency := opts.Currency
	if currency == "" {
		currency = "CNY"
	}
	clientIP := opts.ClientIP
	if clientIP == "" {
		clientIP = "203.0.113.10"
	}
	total := opts.TotalAmount
	if total == 0 {
		total = 100
	}
	now := time.Now().UTC().Truncate(time.Second)
	slot := gptcontract.PendingSlotDigest(testRechargeSiteID, digest, testRechargeSKU)
	orderNo := opts.OrderNo
	if orderNo == "" {
		orderNo = "DJRGP-PARENT-" + fmt.Sprint(opts.ProductID)
	}
	parent := &orderdomain.Order{
		OrderNo:          orderNo,
		UserID:           0,
		Status:           constants.OrderStatusPendingPayment,
		Currency:         currency,
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(total)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(total)),
		WalletPaidAmount: money.FromDecimal(decimal.Zero),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(total)),
		BizType:          opts.BizType,
		ExpiresAt:        &opts.ExpiresAt,
		ClientIP:         clientIP,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(parent).Error; err != nil {
		t.Fatalf("create parent order failed: %v", err)
	}
	child := &orderdomain.Order{
		OrderNo:          orderNo + "-CHILD",
		ParentID:         &parent.ID,
		UserID:           0,
		Status:           constants.OrderStatusPendingPayment,
		Currency:         currency,
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(total)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(total)),
		WalletPaidAmount: money.FromDecimal(decimal.Zero),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(total)),
		BizType:          opts.BizType,
		ExpiresAt:        &opts.ExpiresAt,
		ClientIP:         clientIP,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(child).Error; err != nil {
		t.Fatalf("create child order failed: %v", err)
	}
	// 发起支付时会重查商品与 SKU 的上架状态（缺陷 N20）：夹具必须与真实下单链路一样
	// 先建出已上架商品与启用 SKU，否则"支付成功"用例会被上架重查拦下。
	productID := opts.ProductID
	if productID == 0 {
		productID = 1
	}
	skuID := productID + 100
	seedRechargeProduct(t, db, productID, skuID, now)
	item := &orderdomain.OrderItem{
		OrderID:         child.ID,
		ProductID:       productID,
		SKUID:           skuID,
		SKUSnapshotJSON: jsonmap.JSON{"sku_code": testRechargeSKU},
		TitleJSON:       jsonmap.JSON{"zh-CN": "充值套餐"},
		Quantity:        1,
		UnitPrice:       money.FromDecimal(decimal.NewFromInt(total)),
		TotalPrice:      money.FromDecimal(decimal.NewFromInt(total)),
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
		RequestKey:    "req-key-" + orderNo,
		Status:        gptdomain.StatusPendingPayment,
		PendingSlot:   &slot,
		// 浏览器摘要必须落库：支付归属只认摘要（缺陷 35），夹具不能只靠版本号过关。
		BrowserDigest: digest,
		Version:       opts.Version,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("create recharge task failed: %v", err)
	}
	// 夹具给子单预占一张可外发内部卡：支付发起闸口要求子单确实持有 reserved 卡，
	// 正路径用例必须带上这张卡才能过闸。隔离 / 释放的变体在各自用例里改动这张卡。
	keyVersion := "v1"
	fingerprint := fmt.Sprintf("fp-recharge-%d", child.ID)
	reserved := cardsecretdomain.Secret{
		ProductID:   productID,
		SKUID:       skuID,
		Secret:      "sealed-ciphertext",
		Status:      cardsecretdomain.StatusReserved,
		OrderID:     &child.ID,
		Purpose:     cardsecretdomain.PurposeRecharge,
		Fingerprint: &fingerprint,
		KeyVersion:  &keyVersion,
		ReservedAt:  &now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := db.Create(&reserved).Error; err != nil {
		t.Fatalf("seed reserved card failed: %v", err)
	}
	return parent.ID
}

type channelOpts struct {
	ProviderType    string
	ChannelType     string
	InteractionMode string
	Active          bool
	Version         string
	MerchantID      string
	TargetCurrency  string
	ExchangeRate    string
	MinAmount       decimal.Decimal
	MaxAmount       decimal.Decimal
	FeeRate         decimal.Decimal
	FixedFee        decimal.Decimal
}

func seedChannel(t *testing.T, db *gorm.DB, opts channelOpts) uint {
	t.Helper()
	version := opts.Version
	if version == "" {
		version = "v1"
	}
	merchant := opts.MerchantID
	if merchant == "" {
		merchant = testRechargeMerchant
	}
	configJSON := jsonmap.JSON{
		"merchant_id":  merchant,
		"epay_version": version,
		"gateway_url":  "https://epay.example.com",
	}
	if opts.TargetCurrency != "" {
		configJSON["target_currency"] = opts.TargetCurrency
	}
	if opts.ExchangeRate != "" {
		configJSON["exchange_rate"] = opts.ExchangeRate
	}
	interactionMode := strings.TrimSpace(opts.InteractionMode)
	if interactionMode == "" {
		interactionMode = constants.PaymentInteractionRedirect
	}
	channel := &paymentdomain.PaymentChannel{
		Name:            "易支付支付宝",
		ProviderType:    opts.ProviderType,
		ChannelType:     opts.ChannelType,
		InteractionMode: interactionMode,
		ConfigJSON:      configJSON,
		MinAmount:       money.FromDecimal(opts.MinAmount),
		MaxAmount:       money.FromDecimal(opts.MaxAmount),
		FeeRate:         money.FromDecimal(opts.FeeRate),
		FixedFee:        money.FromDecimal(opts.FixedFee),
		IsActive:        opts.Active,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}
	if err := db.Model(channel).Update("is_active", opts.Active).Error; err != nil {
		t.Fatalf("update channel active flag failed: %v", err)
	}
	return channel.ID
}

func newTestService(db *gorm.DB, cfg Config, creator Creator, verifier paymentcontract.EpayRechargeVerifier) *Service {
	return newTestServiceWithHooks(db, cfg, creator, verifier, nil, nil)
}

func newTestServiceWithHooks(db *gorm.DB, cfg Config, creator Creator, verifier paymentcontract.EpayRechargeVerifier,
	queue gptcontract.RechargeTaskQueue, alerts gptcontract.AlertSink) *Service {
	paymentStore := paymentgormstore.New(db, testRechargeSecret)
	return NewService(Options{
		Config:       cfg,
		PaymentStore: paymentStore,
		ChannelStore: paymentgormstore.NewChannelStore(db),
		Creator:      creator,
		Verifier:     verifier,
		Queue:        queue,
		Alerts:       alerts,
	})
}

func defaultConfig(channelID uint) Config {
	return Config{
		Enabled:         true,
		ProductID:       "1",
		EpayChannelID:   channelID,
		EpayVersion:     "v1",
		MerchantBaseURL: "https://epay.example.com",
		KeySource:       "app.secret_key",
	}
}

func TestEpayRechargeStart(t *testing.T) {
	t.Run("reuse_pending_attempt_single_outbound", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		creator := &fakeCreator{payURL: "https://epay.example.com/pay/RGP-1"}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)

		first, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if err != nil {
			t.Fatalf("first start failed: %v", err)
		}
		if first.GatewayOrderNo == "" {
			t.Fatal("first gateway order no must be persisted")
		}
		if first.PayURL == "" {
			t.Fatal("first result should carry provider redirect URL")
		}
		if creator.lastClientIP != "203.0.113.10" {
			t.Fatalf("creator clientIP=%q, want order client IP", creator.lastClientIP)
		}

		second, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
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
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})

		// 同商品两个订单；网关单号生成器固定为同一保留号，数据库唯一约束必须拦住第二条，
		// 且不得产生第二次外呼。
		oldGenerator := newRechargeGatewayOrderNo
		defer func() { newRechargeGatewayOrderNo = oldGenerator }()
		newRechargeGatewayOrderNo = func() string { return "RGP-DUP-1" }

		firstOrder := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		secondOrder := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1, Digest: "browser-digest-def", OrderNo: "DJRGP-PARENT-2"})

		creator := &fakeCreator{payURL: "https://epay.example.com/pay/RGP-DUP-1"}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)

		if _, err := svc.StartRechargePayment(context.Background(), firstOrder, []byte(testRechargeDigest)); err != nil {
			t.Fatalf("first order start failed: %v", err)
		}
		if creator.calls != 1 {
			t.Fatalf("first order outbound calls=%d, want 1", creator.calls)
		}

		_, err := svc.StartRechargePayment(context.Background(), secondOrder, []byte("browser-digest-def"))
		if !errors.Is(err, ErrRechargeAttemptConflict) {
			t.Fatalf("err=%v, want ErrRechargeAttemptConflict", err)
		}
		if creator.calls != 1 {
			t.Fatalf("second order outbound calls=%d, want 1 (no second outbound)", creator.calls)
		}
	})

	t.Run("lost_create_response_queries_g1_first", func(t *testing.T) {
		t.Run("query_reports_paid", func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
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
				ProofKind:      paymentcontract.EpayProofQueryKeyAuthenticated,
				Status:         constants.EpayTradeStatusSuccess,
			}}
			svc := newTestService(db, defaultConfig(channelID), creator, verifier)

			start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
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

		t.Run("query_amount_mismatch_keeps_processing", func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			creator := &fakeCreator{err: paymentcontract.ErrGatewayRequestFailed}
			verifier := &fakeVerifier{evidence: paymentcontract.EpayEvidence{
				MerchantID: testRechargeMerchant,
				AmountRaw:  "99.00",
				Currency:   "CNY",
				Source:     paymentcontract.EpayEvidenceSourceQuery,
				Status:     constants.EpayTradeStatusSuccess,
			}}
			svc := newTestService(db, defaultConfig(channelID), creator, verifier)

			start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
			if err != nil {
				t.Fatalf("start failed: %v", err)
			}
			if !start.Processing {
				t.Fatal("amount mismatch must stay processing")
			}
		})

		t.Run("query_currency_mismatch_keeps_processing", func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			creator := &fakeCreator{err: paymentcontract.ErrGatewayRequestFailed}
			verifier := &fakeVerifier{evidence: paymentcontract.EpayEvidence{
				MerchantID: testRechargeMerchant,
				AmountRaw:  "100.00",
				Currency:   "USD",
				Source:     paymentcontract.EpayEvidenceSourceQuery,
				Status:     constants.EpayTradeStatusSuccess,
			}}
			svc := newTestService(db, defaultConfig(channelID), creator, verifier)

			start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
			if err != nil {
				t.Fatalf("start failed: %v", err)
			}
			if !start.Processing {
				t.Fatal("currency mismatch must stay processing")
			}
		})

		t.Run("query_unknown_keeps_processing_no_second_link", func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			creator := &fakeCreator{err: paymentcontract.ErrGatewayRequestFailed}
			verifier := &fakeVerifier{err: paymentcontract.ErrGatewayResponseInvalid}
			svc := newTestService(db, defaultConfig(channelID), creator, verifier)

			first, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
			if err != nil {
				t.Fatalf("start failed: %v", err)
			}
			if !first.Processing {
				t.Fatal("ambiguous attempt must be marked processing")
			}
			if first.PayURL != "" {
				t.Fatal("processing attempt must not carry a second link")
			}

			second, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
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
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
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
		paid.ProviderPayload = jsonmap.JSON{"merchant_id": testRechargeMerchant, "epay_version": "v1", "biz_type": constants.FulfillmentTypeGPTRecharge}
		if err := db.Create(paid).Error; err != nil {
			t.Fatalf("seed paid payment failed: %v", err)
		}

		creator := &fakeCreator{}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)

		start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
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
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		cfg := defaultConfig(channelID)
		cfg.Enabled = false
		svc := newTestService(db, cfg, &fakeCreator{}, nil)

		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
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
				channelID = seedChannel(t, db, channelOpts{ProviderType: tc.providerType, ChannelType: tc.channelType, Active: tc.active})
			}
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

			creator := &fakeCreator{}
			svc := newTestService(db, defaultConfig(channelID), creator, nil)

			_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
			if err == nil {
				t.Fatal("expected channel rejection")
			}
			if creator.calls != 0 {
				t.Fatalf("creator calls=%d, want 0", creator.calls)
			}
		})
	}

	t.Run("rejects_version_mismatch", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true, Version: "v2"})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel", err)
		}
	})

	t.Run("rejects_currency_conversion_channel", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true, TargetCurrency: "USD", ExchangeRate: "7.2"})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel", err)
		}
	})

	t.Run("rejects_below_min_amount", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true, MinAmount: decimal.NewFromInt(200)})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel", err)
		}
	})

	t.Run("rejects_above_max_amount", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true, MaxAmount: decimal.NewFromInt(50)})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel", err)
		}
	})

	t.Run("rejects_missing_client_ip", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		if err := db.Model(&orderdomain.Order{}).Where("id = ?", orderID).Update("client_ip", "").Error; err != nil {
			t.Fatalf("clear client ip failed: %v", err)
		}

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if !errors.Is(err, ErrRechargeInvalid) {
			t.Fatalf("err=%v, want ErrRechargeInvalid", err)
		}
	})

	t.Run("rejects_non_cny_order", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1, Currency: "USD"})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if !errors.Is(err, ErrRechargeInvalid) {
			t.Fatalf("err=%v, want ErrRechargeInvalid", err)
		}
	})

	// 缺陷 N20 复审 O3：币种比较与目录/下单一同归一化——历史脏数据里的空白与
	// 大小写不应让合法 CNY 订单付不了款。
	t.Run("accepts_cny_with_noise", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1, Currency: " cny "})

		creator := &fakeCreator{payURL: "https://epay.example.com/pay/CNY-NOISE"}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)
		start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if err != nil {
			t.Fatalf("err=%v, want nil (currency noise must be normalized)", err)
		}
		if start.PayURL == "" {
			t.Fatalf("pay url missing: %+v", start)
		}
	})

	t.Run("rejects_expired_order", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(-time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if err == nil {
			t.Fatal("expected expired order rejection")
		}
	})

	// 归属校验只认浏览器摘要（缺陷 35）：改用不符的摘要必须被拒；同摘要 + 不同
	// 任务 CAS 版本（Version）必须放行——提交代次不是访问版本，拿它比对会把合法
	// 持单人挡在门外。
	t.Run("rejects_foreign_browser_digest", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 3, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte("browser-digest-foreign"))
		if !errors.Is(err, ErrRechargeAccessVersion) {
			t.Fatalf("err=%v, want ErrRechargeAccessVersion", err)
		}
		if _, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest)); err != nil {
			t.Fatalf("owner digest must pass regardless of task CAS version: %v", err)
		}
		// 资金路径 fail-closed：空摘要不得因为"库里摘要也空"而被放行。
		for _, digest := range [][]byte{nil, []byte("   ")} {
			if _, err := svc.StartRechargePayment(context.Background(), orderID, digest); !errors.Is(err, ErrRechargeAccessVersion) {
				t.Fatalf("empty digest %q must be rejected, got %v", digest, err)
			}
		}
		// 脏数据：库里任务摘要为空时，空摘要请求仍必须被前置 fail-closed 挡住
		// （否则就退化成"空 == 空"的放行，M5 型回归会从这条路径溜进来）。
		if err := db.Model(&gptdomain.Task{}).Where("parent_order_id = ?", orderID).
			Update("browser_digest", "").Error; err != nil {
			t.Fatalf("blank stored digest: %v", err)
		}
		if _, err := svc.StartRechargePayment(context.Background(), orderID, nil); !errors.Is(err, ErrRechargeAccessVersion) {
			t.Fatalf("blank stored digest + empty digest must be rejected, got %v", err)
		}
	})

	t.Run("rejects_non_recharge_order", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: "", Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if !errors.Is(err, ErrRechargeInvalid) {
			t.Fatalf("err=%v, want ErrRechargeInvalid", err)
		}
	})

	t.Run("reuse_rejects_merchant_changed", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true, MerchantID: testRechargeMerchant})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		now := time.Now().UTC().Truncate(time.Second)
		old := &paymentdomain.Payment{
			OrderID:         orderID,
			ChannelID:       channelID,
			ProviderType:    constants.PaymentProviderEpay,
			ChannelType:     constants.PaymentChannelTypeAlipay,
			InteractionMode: constants.PaymentInteractionRedirect,
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			Status:          constants.PaymentStatusInitiated,
			GatewayOrderNo:  "RGP-OLD-1",
			CreatedAt:       now,
			UpdatedAt:       now,
			ProviderPayload: jsonmap.JSON{"merchant_id": "M-OLD", "epay_version": "v1", "biz_type": constants.FulfillmentTypeGPTRecharge},
		}
		key := old.GatewayOrderNo
		old.PaymentAttemptKey = &key
		if err := db.Create(old).Error; err != nil {
			t.Fatalf("seed old attempt failed: %v", err)
		}

		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel (merchant changed)", err)
		}
	})
}

// 复用待决尝试前排除已过期 / 被替换的尝试：落入新建分支，产生第二次外呼与新链接。
func TestEpayRechargeStartRejectsExpiredOrSupersededReuse(t *testing.T) {
	t.Run("expired_pending_attempt_creates_new", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		now := time.Now().UTC().Truncate(time.Second)
		expiredAt := now.Add(-time.Hour)
		old := &paymentdomain.Payment{
			OrderID:         orderID,
			ChannelID:       channelID,
			ProviderType:    constants.PaymentProviderEpay,
			ChannelType:     constants.PaymentChannelTypeAlipay,
			InteractionMode: constants.PaymentInteractionRedirect,
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			Status:          constants.PaymentStatusInitiated,
			GatewayOrderNo:  "RGP-OLD-EXPIRED",
			ExpiredAt:       &expiredAt,
			CreatedAt:       now,
			UpdatedAt:       now,
			ProviderPayload: jsonmap.JSON{"merchant_id": testRechargeMerchant, "epay_version": "v1", "biz_type": constants.FulfillmentTypeGPTRecharge},
		}
		key := old.GatewayOrderNo
		old.PaymentAttemptKey = &key
		if err := db.Create(old).Error; err != nil {
			t.Fatalf("seed expired attempt failed: %v", err)
		}

		creator := &fakeCreator{payURL: "https://epay.example.com/pay/RGP-NEW"}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)

		start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if err != nil {
			t.Fatalf("start failed: %v", err)
		}
		if creator.calls != 1 {
			t.Fatalf("creator outbound calls=%d, want 1 (expired attempt not reused)", creator.calls)
		}
		if start.GatewayOrderNo == old.GatewayOrderNo {
			t.Fatal("expired attempt must not be reused; gateway no must be new")
		}
	})

	t.Run("superseded_pending_attempt_creates_new", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		now := time.Now().UTC().Truncate(time.Second)
		old := &paymentdomain.Payment{
			OrderID:         orderID,
			ChannelID:       channelID,
			ProviderType:    constants.PaymentProviderEpay,
			ChannelType:     constants.PaymentChannelTypeAlipay,
			InteractionMode: constants.PaymentInteractionRedirect,
			Amount:          money.FromDecimal(decimal.NewFromInt(100)),
			Currency:        "CNY",
			Status:          constants.PaymentStatusInitiated,
			GatewayOrderNo:  "RGP-OLD-SUPERSEDED",
			SupersededAt:    &now,
			CreatedAt:       now,
			UpdatedAt:       now,
			ProviderPayload: jsonmap.JSON{"merchant_id": testRechargeMerchant, "epay_version": "v1", "biz_type": constants.FulfillmentTypeGPTRecharge},
		}
		key := old.GatewayOrderNo
		old.PaymentAttemptKey = &key
		if err := db.Create(old).Error; err != nil {
			t.Fatalf("seed superseded attempt failed: %v", err)
		}

		creator := &fakeCreator{payURL: "https://epay.example.com/pay/RGP-NEW-2"}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)

		start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if err != nil {
			t.Fatalf("start failed: %v", err)
		}
		if creator.calls != 1 {
			t.Fatalf("creator outbound calls=%d, want 1 (superseded attempt not reused)", creator.calls)
		}
		if start.GatewayOrderNo == old.GatewayOrderNo {
			t.Fatal("superseded attempt must not be reused; gateway no must be new")
		}
	})
}

// TestRechargeStartPrecheckCreatorBeforePersisting 守住缺陷 03：
// 建单器缺失必须在落库 initiated 尝试之前拒绝——否则库里会留下一条永远拿不到
// 链接的尝试，买家重试只能拿到 processing。
func TestRechargeStartPrecheckCreatorBeforePersisting(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	svc := newTestService(db, defaultConfig(channelID), nil, nil)

	if _, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest)); !errors.Is(err, ErrRechargeChannel) {
		t.Fatalf("err=%v, want ErrRechargeChannel", err)
	}

	var count int64
	if err := db.Model(&paymentdomain.Payment{}).Where("order_id = ?", orderID).Count(&count).Error; err != nil {
		t.Fatalf("count payments failed: %v", err)
	}
	if count != 0 {
		t.Fatalf("payments persisted = %d, want 0（建单器缺失不得落库尝试）", count)
	}
}

// TestRechargeStartRejectsFeeChannel 守住缺陷 03：充值尝试固定 FeePolicyNone，
// 任何非零费率/固定费（含负值）都必须在落库前拒绝，否则"收款额 ≠ 上游应付额"。
func TestRechargeStartRejectsFeeChannel(t *testing.T) {
	cases := []struct {
		name string
		opts channelOpts
	}{
		{name: "fee_rate", opts: channelOpts{FeeRate: decimal.NewFromInt(2)}},
		{name: "fixed_fee", opts: channelOpts{FixedFee: decimal.NewFromInt(1)}},
		{name: "negative_fee_rate", opts: channelOpts{FeeRate: decimal.NewFromInt(-2)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			opts := tc.opts
			opts.ProviderType = constants.PaymentProviderEpay
			opts.ChannelType = constants.PaymentChannelTypeAlipay
			opts.Active = true
			channelID := seedChannel(t, db, opts)
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			creator := &fakeCreator{payURL: "https://epay.example.com/pay/RGP"}
			svc := newTestService(db, defaultConfig(channelID), creator, nil)

			if _, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest)); !errors.Is(err, ErrRechargeChannel) {
				t.Fatalf("err=%v, want ErrRechargeChannel", err)
			}
			if creator.calls != 0 {
				t.Fatalf("creator calls=%d, want 0（手续费渠道不得外呼）", creator.calls)
			}
			var count int64
			if err := db.Model(&paymentdomain.Payment{}).Where("order_id = ?", orderID).Count(&count).Error; err != nil {
				t.Fatalf("count payments failed: %v", err)
			}
			if count != 0 {
				t.Fatalf("payments persisted = %d, want 0（拒绝必须发生在落库之前）", count)
			}
		})
	}
}

// TestRechargeStartBindsOriginalAttemptToCreator 守住缺陷 03：建单必须带上原尝试标识与
// 原网关单号，双击复用同一尝试时只外呼一次；建单器拿到的是持久化事实而非新生成的编号。
func TestRechargeStartBindsOriginalAttemptToCreator(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	creator := &fakeCreator{payURL: "https://epay.example.com/pay/RGP"}
	svc := newTestService(db, defaultConfig(channelID), creator, nil)

	start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
	if err != nil {
		t.Fatalf("start payment failed: %v", err)
	}
	if start.PayURL == "" {
		t.Fatal("pay url must be returned to the buyer")
	}
	if creator.calls != 1 {
		t.Fatalf("creator calls = %d, want 1", creator.calls)
	}
	if creator.lastPaymentID != start.PaymentID {
		t.Fatalf("creator payment id = %d, want persisted attempt %d", creator.lastPaymentID, start.PaymentID)
	}
	persisted := ""
	if err := db.Model(&paymentdomain.Payment{}).Where("id = ?", start.PaymentID).Pluck("gateway_order_no", &persisted).Error; err != nil {
		t.Fatalf("load gateway order no failed: %v", err)
	}
	if creator.lastGatewayNo != persisted || persisted == "" {
		t.Fatalf("creator gateway no = %q, persisted = %q（必须是原网关单号）", creator.lastGatewayNo, persisted)
	}

	// 双击：复用同一尝试，不再外呼。
	if _, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest)); err != nil {
		t.Fatalf("second start failed: %v", err)
	}
	if creator.calls != 1 {
		t.Fatalf("creator calls after double click = %d, want 1", creator.calls)
	}
}

// TestRechargeStartPrefersPersistedTerminalState 缺陷 N19：外呼期间回调抢先成功时，
// 返回值必须以库里的终态为准——不把已成功的尝试退回 pending，也不再发一条已失效的链接。
func TestRechargeStartPrefersPersistedTerminalState(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

	creator := &fakeCreator{payURL: "https://epay.example.com/pay/late"}
	creator.duringCreate = func(paymentID uint) {
		if err := db.Model(&paymentdomain.Payment{}).Where("id = ?", paymentID).
			Update("status", constants.PaymentStatusSuccess).Error; err != nil {
			t.Errorf("simulate early callback failed: %v", err)
		}
	}
	svc := newTestService(db, defaultConfig(channelID), creator, nil)

	start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
	if err != nil {
		t.Fatalf("start failed: %v", err)
	}
	if creator.calls != 1 {
		t.Fatalf("creator calls=%d, want 1", creator.calls)
	}
	if start.Status != constants.PaymentStatusSuccess {
		t.Fatalf("status=%q, want the persisted terminal state %q", start.Status, constants.PaymentStatusSuccess)
	}
	if start.PayURL != "" || start.QRCode != "" {
		t.Fatalf("settled attempt must not hand out a payment link: pay=%q qr=%q", start.PayURL, start.QRCode)
	}
	if start.Processing {
		t.Fatal("settled attempt must not be reported as processing")
	}
}

// TestRechargeStartSeparatesRejectedFromUnknown 缺陷 N19：网关明确没受理属"明确失败"，
// 直接上报且不回落到查单；买家再点会新建一条尝试拿到新链接，已失败的尝试不留任何链接。
func TestRechargeStartSeparatesRejectedFromUnknown(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

	verifier := &fakeVerifier{}
	creator := &fakeCreator{err: paymentcontract.ErrRechargeCreateRejected}
	creator.duringCreate = func(paymentID uint) {
		// 真实建单适配器在明确失败时会把尝试 CAS 成失败并标注受控异常码。
		if err := db.Model(&paymentdomain.Payment{}).Where("id = ?", paymentID).
			Updates(map[string]any{
				"status":         constants.PaymentStatusFailed,
				"exception_code": "create_rejected_by_gateway",
			}).Error; err != nil {
			t.Errorf("mark attempt rejected failed: %v", err)
		}
	}
	svc := newTestService(db, defaultConfig(channelID), creator, verifier)

	_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
	if !errors.Is(err, paymentcontract.ErrRechargeCreateRejected) {
		t.Fatalf("err=%v, want ErrRechargeCreateRejected (definite failure)", err)
	}
	if len(verifier.queried) != 0 {
		t.Fatalf("definite failure must not fall back to query, queried=%v", verifier.queried)
	}

	// 买家再点一次：失败尝试不再被复用，新建一条尝试拿到新链接。
	creator.err = nil
	// 真实建单适配器成功时会把链接与 pending 状态条件回写到这条尝试上。
	creator.duringCreate = func(paymentID uint) {
		if err := db.Model(&paymentdomain.Payment{}).Where("id = ?", paymentID).
			Updates(map[string]any{
				"status":  constants.PaymentStatusPending,
				"pay_url": "https://epay.example.com/pay/fresh",
			}).Error; err != nil {
			t.Errorf("persist created link failed: %v", err)
		}
	}
	start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
	if err != nil {
		t.Fatalf("retry after rejection failed: %v", err)
	}
	if creator.calls != 2 {
		t.Fatalf("creator calls=%d, want 2 (retry must create a fresh attempt)", creator.calls)
	}
	if start.Status != constants.PaymentStatusPending || start.PayURL == "" {
		t.Fatalf("retry must hand out a fresh link: status=%q pay=%q", start.Status, start.PayURL)
	}
	var attempts []paymentdomain.Payment
	if err := db.Where("order_id = ?", orderID).Find(&attempts).Error; err != nil {
		t.Fatalf("load attempts failed: %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("attempts=%d, want 2 (rejected one + fresh one)", len(attempts))
	}
	for _, attempt := range attempts {
		if attempt.Status == constants.PaymentStatusFailed && (attempt.PayURL != "" || attempt.QRCode != "") {
			t.Fatalf("failed attempt must stay link-less: %+v", attempt)
		}
	}
}

// TestRechargeStartSettledDuringCreateReturnsStoredState 缺陷 N19：外呼期间尝试被
// 回调 / 钱包支付接管时，回执取库里的事实，不把本次拿到的链接当成库里的链接。
func TestRechargeStartSettledDuringCreateReturnsStoredState(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

	creator := &fakeCreator{err: paymentcontract.ErrRechargeAttemptSettled, payURL: "https://epay.example.com/pay/stale"}
	creator.duringCreate = func(paymentID uint) {
		// 回调抢先落库：库里已有自己那条链接与 pending 状态。
		if err := db.Model(&paymentdomain.Payment{}).Where("id = ?", paymentID).
			Updates(map[string]any{
				"status":  constants.PaymentStatusPending,
				"pay_url": "https://epay.example.com/pay/from-callback",
			}).Error; err != nil {
			t.Errorf("simulate concurrent takeover failed: %v", err)
		}
	}
	svc := newTestService(db, defaultConfig(channelID), creator, nil)

	start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
	if err != nil {
		t.Fatalf("start failed: %v", err)
	}
	if start.Status != constants.PaymentStatusPending {
		t.Fatalf("status=%q, want the stored pending state", start.Status)
	}
	if start.PayURL != "https://epay.example.com/pay/from-callback" {
		t.Fatalf("pay url=%q, want the persisted one (not the stale outbound link)", start.PayURL)
	}
	if start.Processing {
		t.Fatal("attempt with a stored link must not be reported as processing")
	}
}

// TestRechargeStartDefiniteFailuresDoNotQuery 缺陷 N19：明确的建单失败直接上报，
// 绝不回落到查单（查单只服务于"结果不明"）。
func TestRechargeStartDefiniteFailuresDoNotQuery(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "attempt_invalid", err: paymentcontract.ErrRechargeAttemptInvalid},
		{name: "channel_unavailable", err: paymentcontract.ErrRechargeChannelUnavailable},
		{name: "create_rejected", err: paymentcontract.ErrRechargeCreateRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

			verifier := &fakeVerifier{}
			creator := &fakeCreator{err: tc.err}
			svc := newTestService(db, defaultConfig(channelID), creator, verifier)

			_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
			if !errors.Is(err, tc.err) {
				t.Fatalf("err=%v, want %v", err, tc.err)
			}
			if len(verifier.queried) != 0 {
				t.Fatalf("definite failure must not query the gateway, queried=%v", verifier.queried)
			}
		})
	}

	t.Run("unknown_still_queries_original_attempt", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		verifier := &fakeVerifier{}
		creator := &fakeCreator{err: paymentcontract.ErrGatewayRequestFailed}
		svc := newTestService(db, defaultConfig(channelID), creator, verifier)

		start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if err != nil {
			t.Fatalf("unknown outcome must not surface as an error: %v", err)
		}
		if len(verifier.queried) != 1 {
			t.Fatalf("unknown outcome must query exactly the original attempt, queried=%v", verifier.queried)
		}
		if verifier.queried[0] != creator.lastGatewayNo {
			t.Fatalf("queried=%q, want the original gateway order no %q", verifier.queried[0], creator.lastGatewayNo)
		}
		if !start.Processing {
			t.Fatalf("unconfirmed outcome must stay processing, got status=%q", start.Status)
		}
	})
}

// TestRechargeStartReuseRejectsGatewayDrift 缺陷 N19 复审 O1：复用未决尝试时同样要绑定
// 原网关——渠道被改指到另一个网关后，这条尝试的链接已经不属于当前配置。
func TestRechargeStartReuseRejectsGatewayDrift(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

	now := time.Now().UTC().Truncate(time.Second)
	old := &paymentdomain.Payment{
		OrderID:         orderID,
		ChannelID:       channelID,
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		Amount:          money.FromDecimal(decimal.NewFromInt(100)),
		Currency:        "CNY",
		Status:          constants.PaymentStatusPending,
		GatewayOrderNo:  "RGP-GW-OLD",
		PayURL:          "https://old-gw.example.net/pay/RGP-GW-OLD",
		CreatedAt:       now,
		UpdatedAt:       now,
		ProviderPayload: jsonmap.JSON{
			"merchant_id":  testRechargeMerchant,
			"epay_version": "v1",
			"gateway_url":  "https://old-gw.example.net",
			"biz_type":     constants.FulfillmentTypeGPTRecharge,
		},
	}
	key := old.GatewayOrderNo
	old.PaymentAttemptKey = &key
	if err := db.Create(old).Error; err != nil {
		t.Fatalf("seed old attempt failed: %v", err)
	}
	// 当前渠道已改指到另一个网关（商户与版本未变）。
	if err := db.Model(&paymentdomain.PaymentChannel{}).Where("id = ?", channelID).
		Update("config_json", jsonmap.JSON{
			"merchant_id":  testRechargeMerchant,
			"epay_version": "v1",
			"gateway_url":  "https://epay.example.com",
		}).Error; err != nil {
		t.Fatalf("drift channel gateway failed: %v", err)
	}

	creator := &fakeCreator{}
	svc := newTestService(db, defaultConfig(channelID), creator, nil)
	_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
	if !errors.Is(err, ErrRechargeChannel) {
		t.Fatalf("err=%v, want ErrRechargeChannel (gateway drifted)", err)
	}
	if creator.calls != 0 {
		t.Fatalf("creator calls=%d, want 0 (reuse must not go outbound)", creator.calls)
	}
}

// seedRechargeProduct 建出已上架的充值商品与启用 SKU（幂等）：发起支付的上架重查
// （缺陷 N20）与目录可售判定都以它们为准。
func seedRechargeProduct(t *testing.T, db *gorm.DB, productID, skuID uint, now time.Time) {
	t.Helper()
	product := &productdomain.Product{}
	if err := db.Where("id = ?", productID).First(product).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("load product failed: %v", err)
		}
		product = &productdomain.Product{
			ID:              productID,
			Slug:            fmt.Sprintf("recharge-%d", productID),
			TitleJSON:       jsonmap.JSON{"zh-CN": "充值套餐"},
			PriceAmount:     money.FromDecimal(decimal.NewFromInt(100)),
			FulfillmentType: constants.FulfillmentTypeGPTRecharge,
			IsActive:        true,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := db.Create(product).Error; err != nil {
			t.Fatalf("create product failed: %v", err)
		}
	}
	sku := &productdomain.ProductSKU{}
	if err := db.Where("id = ?", skuID).First(sku).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("load sku failed: %v", err)
		}
		sku = &productdomain.ProductSKU{
			ID:          skuID,
			ProductID:   productID,
			SKUCode:     testRechargeSKU,
			PriceAmount: money.FromDecimal(decimal.NewFromInt(100)),
			IsActive:    true,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := db.Create(sku).Error; err != nil {
			t.Fatalf("create sku failed: %v", err)
		}
	}
}

// TestRechargePaymentRequiresOnSaleProduct 缺陷 N20：商品下架或 SKU 停用后，发起支付
// 必须当场拒绝且不外呼——不能先建出可支付链接，再让下架变成"照收不误"。
func TestRechargePaymentRequiresOnSaleProduct(t *testing.T) {
	cases := []struct {
		name   string
		drift  func(t *testing.T, db *gorm.DB)
		reason string
	}{
		{
			name: "product_inactive",
			drift: func(t *testing.T, db *gorm.DB) {
				if err := db.Model(&productdomain.Product{}).Where("id = ?", 1).
					Update("is_active", false).Error; err != nil {
					t.Fatalf("disable product failed: %v", err)
				}
			},
			reason: "商品下架",
		},
		{
			name: "product_no_longer_recharge",
			drift: func(t *testing.T, db *gorm.DB) {
				if err := db.Model(&productdomain.Product{}).Where("id = ?", 1).
					Update("fulfillment_type", constants.FulfillmentTypeAuto).Error; err != nil {
					t.Fatalf("switch fulfillment failed: %v", err)
				}
			},
			reason: "商品不再是充值用途",
		},
		{
			name: "sku_inactive",
			drift: func(t *testing.T, db *gorm.DB) {
				if err := db.Model(&productdomain.ProductSKU{}).Where("id = ?", 101).
					Update("is_active", false).Error; err != nil {
					t.Fatalf("disable sku failed: %v", err)
				}
			},
			reason: "SKU 停用",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			tc.drift(t, db)

			creator := &fakeCreator{payURL: "https://epay.example.com/pay/NEW"}
			svc := newTestService(db, defaultConfig(channelID), creator, nil)
			_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
			if !errors.Is(err, ErrRechargeInvalid) {
				t.Fatalf("%s: err=%v, want ErrRechargeInvalid", tc.reason, err)
			}
			if creator.calls != 0 {
				t.Fatalf("%s: creator calls=%d, want 0 (off-sale must not go outbound)", tc.reason, creator.calls)
			}
			var attempts int64
			if err := db.Model(&paymentdomain.Payment{}).Where("order_id = ?", orderID).Count(&attempts).Error; err != nil {
				t.Fatalf("count attempts failed: %v", err)
			}
			if attempts != 0 {
				t.Fatalf("%s: attempts=%d, want 0 (rejected before acceptance)", tc.reason, attempts)
			}
		})
	}
}

// TestRechargeCollectableFollowsChannelConfig 缺陷 N20：目录 / 下单 / 支付共用的收款
// 资格判定必须与渠道真实配置一致——停用、带费率、要换算、超限都要判"收不到钱"。
func TestRechargeCollectableFollowsChannelConfig(t *testing.T) {
	t.Run("enabled_channel_is_collectable", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		if err := svc.RechargeCollectable(decimal.NewFromInt(100)); err != nil {
			t.Fatalf("enabled channel must be collectable, got %v", err)
		}
		// 零金额表示"只判静态资格"：下单侧在解析出套餐价格之前就要停卖。
		if err := svc.RechargeCollectable(decimal.Zero); err != nil {
			t.Fatalf("static check with zero amount must pass, got %v", err)
		}
	})

	t.Run("disabled_channel_blocks_sale", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: false})
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		if err := svc.RechargeCollectable(decimal.NewFromInt(100)); !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel", err)
		}
	})

	t.Run("fee_channel_blocks_sale", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true, FeeRate: decimal.NewFromFloat(0.02)})
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		if err := svc.RechargeCollectable(decimal.NewFromInt(100)); !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel (fee channel)", err)
		}
	})

	t.Run("conversion_channel_blocks_sale", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true, TargetCurrency: "USD", ExchangeRate: "0.14"})
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		if err := svc.RechargeCollectable(decimal.NewFromInt(100)); !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel (currency conversion)", err)
		}
	})

	t.Run("amount_over_channel_limit_blocks_sale", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true, MaxAmount: decimal.NewFromInt(50)})
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)
		if err := svc.RechargeCollectable(decimal.NewFromInt(100)); !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel (over limit)", err)
		}
	})

	t.Run("disabled_service_blocks_sale", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		cfg := defaultConfig(channelID)
		cfg.Enabled = false
		svc := newTestService(db, cfg, &fakeCreator{}, nil)
		if err := svc.RechargeCollectable(decimal.NewFromInt(100)); !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel (service disabled)", err)
		}
	})
}

// TestReviewS03AmbiguityKeepsOriginalAttempt 缺陷 N19 / S03：结果不明时必须保留原号。
// 判成拒单会让这次尝试结束、下一次换一条新网关单号——那正是"第二笔可支付链接"的来源。
// 本用例钉两件事：不明结果后尝试仍是同一条（未置失败），重试复用同一网关单号。
func TestReviewS03AmbiguityKeepsOriginalAttempt(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

	creator := &fakeCreator{err: paymentcontract.ErrGatewayResponseInvalid}
	svc := newTestService(db, defaultConfig(channelID), creator, nil)

	start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
	if err != nil {
		t.Fatalf("ambiguous outcome must degrade to processing, not fail: %v", err)
	}
	if errors.Is(creator.err, paymentcontract.ErrRechargeCreateRejected) {
		t.Fatal("fixture error must model ambiguity, not rejection")
	}
	if start.PayURL != "" || start.QRCode != "" {
		t.Fatalf("ambiguous outcome must not hand out a link: %+v", start)
	}
	if !start.Processing {
		t.Fatalf("ambiguous outcome must stay processing for later verification: %+v", start)
	}
	firstNo := creator.lastGatewayNo
	if firstNo == "" {
		t.Fatal("attempt must be created with an original gateway order no")
	}
	var attempts []paymentdomain.Payment
	if err := db.Where("order_id = ?", orderID).Find(&attempts).Error; err != nil {
		t.Fatalf("load attempts failed: %v", err)
	}
	if len(attempts) != 1 {
		t.Fatalf("attempts=%d, want 1 (ambiguity must not create a second attempt)", len(attempts))
	}
	if attempts[0].Status == constants.PaymentStatusFailed {
		t.Fatalf("ambiguous outcome must not end the attempt: %+v", attempts[0])
	}

	// 买家再点一次：复用同一条未决尝试，**不再外呼**——再呼一次就是第二个可支付入口。
	creator.err = nil
	creator.payURL = "https://epay.example.com/pay/second"
	retry, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
	if err != nil {
		t.Fatalf("retry after ambiguity failed: %v", err)
	}
	if creator.calls != 1 {
		t.Fatalf("creator calls=%d, want 1 (retry must not create a second payable link)", creator.calls)
	}
	if creator.lastGatewayNo != firstNo {
		t.Fatalf("retry used a new gateway order no: first=%s retry=%s", firstNo, creator.lastGatewayNo)
	}
	if retry.PayURL != "" || retry.QRCode != "" {
		t.Fatalf("retry must not invent a link: %+v", retry)
	}
	attempts = nil
	if err := db.Where("order_id = ?", orderID).Find(&attempts).Error; err != nil {
		t.Fatalf("reload attempts failed: %v", err)
	}
	if len(attempts) != 1 {
		t.Fatalf("attempts=%d after retry, want 1 (a second payable link was created)", len(attempts))
	}
}

type reviewSStore struct {
	paymentcontract.Store
	paymentcontract.RechargePaymentLookup
	after func()
}

func (s *reviewSStore) WithinTransaction(fn func(paymentcontract.Transaction) error) error {
	err := s.Store.WithinTransaction(fn)
	if s.after != nil {
		after := s.after
		s.after = nil
		after()
	}
	return err
}

func TestReviewF30Conflict(t *testing.T) {
	for _, mode := range []string{"pending_pair", "interleaved"} {
		t.Run(mode, func(t *testing.T) {
			db, ch, id := localOrder(t)
			for _, no := range []string{"RGP-A", "RGP-B"} {
				seedRechargeAttempt(t, db, id, ch, no, constants.PaymentStatusPending, nil)
			}
			s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
			ctx := context.Background()
			a := localReceipt("RGP-A", "TS", "100.00")
			a.Status = "TRADE_FINISHED"
			if _, err := s.ApplyRechargeReceipt(ctx, a); err == nil {
				t.Fatal("unexpected success")
			}
			if r := loadTestReceipt(t, db, "TS"); r == nil || r.Disposition != gptdomain.ReceiptDispositionPendingEvidence {
				t.Fatal("missing pending")
			}
			replay := func() {
				_, err := s.ApplyRechargeReceipt(ctx, localReceipt("RGP-A", "TS", "100.00"))
				t.Log("A replay", err)
			}
			b := localReceipt("RGP-B", "TS", "100.00")
			if mode == "pending_pair" {
				b.Status = "TRADE_FINISHED"
			} else {
				// 在第一笔事务释放连接后、调用方继续前，调度另一笔已就绪的回调。
				s.paymentStore = &reviewSStore{s.paymentStore, s.paymentStore.(paymentcontract.RechargePaymentLookup), replay}
			}
			_, err := s.ApplyRechargeReceipt(ctx, b)
			if mode == "pending_pair" {
				replay()
			}
			r := loadTestReceipt(t, db, "TS")
			if r.Disposition != gptdomain.ReceiptDispositionPendingEvidence || !receiptEvidenceConflictMarked(r) {
				t.Fatalf("disposition=%v task=%v reason=%q B error=%v", r.Disposition, loadTestTaskByParent(t, db, id).Status, r.AuditReason, err)
			}
			assertOrderUnpaid(t, db, id)
		})
	}
}

// 冲突确认时必须把"业务拒绝"作为返回值交给调用方：调用方据此不再换号重试、
// 不再把该笔当成已受理，标记写入与拒绝返回必须同一次提交。
func TestReviewF30ConflictRejectSurface(t *testing.T) {
	for _, mode := range []string{"pending_pair", "interleaved"} {
		t.Run(mode, func(t *testing.T) {
			db, ch, id := localOrder(t)
			for _, no := range []string{"RGP-A", "RGP-B"} {
				seedRechargeAttempt(t, db, id, ch, no, constants.PaymentStatusPending, nil)
			}
			s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
			ctx := context.Background()
			a := localReceipt("RGP-A", "TS", "100.00")
			a.Status = "TRADE_FINISHED"
			if _, err := s.ApplyRechargeReceipt(ctx, a); err == nil {
				t.Fatal("unexpected success")
			}
			var replayErr error
			replay := func() {
				_, replayErr = s.ApplyRechargeReceipt(ctx, localReceipt("RGP-A", "TS", "100.00"))
			}
			b := localReceipt("RGP-B", "TS", "100.00")
			if mode == "pending_pair" {
				b.Status = "TRADE_FINISHED"
			} else {
				s.paymentStore = &reviewSStore{s.paymentStore, s.paymentStore.(paymentcontract.RechargePaymentLookup), replay}
			}
			_, err := s.ApplyRechargeReceipt(ctx, b)
			if !errors.Is(err, ErrRechargeReceiptConflict) || !errors.Is(err, paymentcontract.ErrRechargeEvidencePending) {
				t.Fatalf("B error = %v, want pending conflict", err)
			}
			if mode == "pending_pair" {
				replay()
			}
			// 两种模式下 A 的后续成功回调都必须被已提交的冲突标记挡下，不得转正。
			if !errors.Is(replayErr, ErrRechargeReceiptConflict) {
				t.Fatalf("A replay error = %v, want conflict", replayErr)
			}
			r := loadTestReceipt(t, db, "TS")
			if r.Disposition != gptdomain.ReceiptDispositionPendingEvidence || !receiptEvidenceConflictMarked(r) {
				t.Fatalf("disposition=%v reason=%q", r.Disposition, r.AuditReason)
			}
			assertOrderUnpaid(t, db, id)
			if task := loadTestTaskByParent(t, db, id); task.Status != gptdomain.StatusPendingPayment {
				t.Fatalf("task status = %s", task.Status)
			}
		})
	}
}

// 同一待核通知重放不能误冻，后续成功必须复用原行。
func TestReviewF30IdenticalReplay(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-A", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	ctx := context.Background()
	a := localReceipt("RGP-A", "TS", "100.00")
	a.Status = "TRADE_FINISHED"
	for i := 0; i < 2; i++ {
		if _, err := s.ApplyRechargeReceipt(ctx, a); !errors.Is(err, ErrRechargeTradeStatusUnexpected) {
			t.Fatalf("pending %d: %v", i, err)
		}
	}
	before := loadTestReceipt(t, db, "TS")
	if before == nil || receiptEvidenceConflictMarked(before) {
		t.Fatal("identical replay marked as conflict")
	}
	a.Status = constants.EpayTradeStatusSuccess
	if _, err := s.ApplyRechargeReceipt(ctx, a); err != nil {
		t.Fatal(err)
	}
	after := loadTestReceipt(t, db, "TS")
	if after == nil || after.ID != before.ID || after.Disposition != gptdomain.ReceiptDispositionAttributed {
		t.Fatalf("unexpected receipt: %+v", after)
	}
	assertOrderPaid(t, db, id)
}

// 模拟标记写入失败，禁止把未持久化的冲突当作已处置。
func TestReviewF30ConflictWriteFailure(t *testing.T) {
	db, ch, id := localOrder(t)
	seedRechargeAttempt(t, db, id, ch, "RGP-A", constants.PaymentStatusPending, nil)
	s := newTestService(db, defaultConfig(ch), &fakeCreator{}, nil)
	ctx := context.Background()
	a := localReceipt("RGP-A", "TS", "100.00")
	a.Status = "TRADE_FINISHED"
	if _, err := s.ApplyRechargeReceipt(ctx, a); !errors.Is(err, ErrRechargeTradeStatusUnexpected) {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TRIGGER reject_mark BEFORE UPDATE ON gpt_recharge_receipts BEGIN SELECT RAISE(ABORT, 'mark unavailable'); END").Error; err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"TRADE_FINISHED", constants.EpayTradeStatusSuccess} {
		b := localReceipt("RGP-A", "TS", "90.00")
		b.Status = status
		if _, err := s.ApplyRechargeReceipt(ctx, b); err == nil || errors.Is(err, paymentcontract.ErrRechargeEvidencePending) || errors.Is(err, ErrRechargeReceiptConflict) {
			t.Fatalf("storage failure masked: %v", err)
		}
	}
	r := loadTestReceipt(t, db, "TS")
	if r == nil || receiptEvidenceConflictMarked(r) || r.Disposition != gptdomain.ReceiptDispositionPendingEvidence {
		t.Fatal("failed mark changed receipt")
	}
	assertOrderUnpaid(t, db, id)
}

func seedChildOrderID(t *testing.T, db *gorm.DB, parentID uint) uint {
	t.Helper()
	var child orderdomain.Order
	if err := db.Where("parent_id = ?", parentID).First(&child).Error; err != nil {
		t.Fatalf("load child order failed: %v", err)
	}
	return child.ID
}

// TestStartRechargePaymentReservedGate 支付发起前最后一道闸：子单不再持有可外发预留卡
// （被释放或被隔离）时，在任何网关外呼之前拒绝，回 ErrRechargeReservedMissing；
// 有可外发预留卡的正路径仍正常回 pay_url。
func TestStartRechargePaymentReservedGate(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(db *gorm.DB, childID uint)
	}{
		{
			name: "released",
			mutate: func(db *gorm.DB, childID uint) {
				if err := db.Model(&cardsecretdomain.Secret{}).Where("order_id = ?", childID).
					Updates(map[string]any{
						"status":      cardsecretdomain.StatusAvailable,
						"order_id":    nil,
						"reserved_at": nil,
					}).Error; err != nil {
					t.Fatalf("release card failed: %v", err)
				}
			},
		},
		{
			name: "quarantined",
			mutate: func(db *gorm.DB, childID uint) {
				if err := db.Model(&cardsecretdomain.Secret{}).Where("order_id = ?", childID).
					Update("quarantined_at", time.Now()).Error; err != nil {
					t.Fatalf("quarantine card failed: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupRechargePaymentDB(t)
			channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
			orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
			childID := seedChildOrderID(t, db, orderID)
			tc.mutate(db, childID)

			creator := &fakeCreator{payURL: "https://epay.example.com/pay/ok"}
			svc := newTestService(db, defaultConfig(channelID), creator, nil)

			_, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
			if !errors.Is(err, ErrRechargeReservedMissing) {
				t.Fatalf("err=%v, want ErrRechargeReservedMissing", err)
			}
			if creator.calls != 0 {
				t.Fatalf("gate must block gateway outbound, calls=%d", creator.calls)
			}
		})
	}

	t.Run("reserved_card_present_returns_pay_url", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedChannel(t, db, channelOpts{ProviderType: constants.PaymentProviderEpay, ChannelType: constants.PaymentChannelTypeAlipay, Active: true})
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})

		creator := &fakeCreator{payURL: "https://epay.example.com/pay/ok"}
		svc := newTestService(db, defaultConfig(channelID), creator, nil)
		start, err := svc.StartRechargePayment(context.Background(), orderID, []byte(testRechargeDigest))
		if err != nil {
			t.Fatalf("start payment with reserved card failed: %v", err)
		}
		if start.PayURL == "" {
			t.Fatal("pay_url must be returned on positive path")
		}
		if creator.calls != 1 {
			t.Fatalf("creator calls=%d, want 1", creator.calls)
		}
	})
}

func TestStartRechargePaymentWithInteractionModeAndForceNew(t *testing.T) {
	db := setupRechargePaymentDB(t)
	redirectID := seedChannel(t, db, channelOpts{
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		Active:          true,
	})
	qrID := seedChannel(t, db, channelOpts{
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionQR,
		Active:          true,
	})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{
		BizType: constants.FulfillmentTypeGPTRecharge, Version: 0,
		ExpiresAt: time.Now().Add(time.Hour), ProductID: 1,
	})
	creator := &fakeCreator{payURL: "https://epay.example.com/pay/qr"}
	svc := newTestService(db, defaultConfig(redirectID), creator, nil)

	first, err := svc.StartRechargePaymentWithMode(context.Background(), orderID, []byte(testRechargeDigest), constants.PaymentInteractionQR, false)
	if err != nil {
		t.Fatalf("qr start failed: %v", err)
	}
	if creator.lastChannel != qrID {
		t.Fatalf("channel=%d, want qr channel %d", creator.lastChannel, qrID)
	}
	if first.InteractionMode != constants.PaymentInteractionQR {
		t.Fatalf("interaction_mode=%q, want qr", first.InteractionMode)
	}
	if first.CreatedAt == nil {
		t.Fatal("created_at must be returned for QR window countdown")
	}
	if first.GatewayOrderNo == "" {
		t.Fatal("gateway order no missing")
	}

	// 同模式再次发起应复用原待决尝试，不再外呼。
	second, err := svc.StartRechargePaymentWithMode(context.Background(), orderID, []byte(testRechargeDigest), constants.PaymentInteractionQR, false)
	if err != nil {
		t.Fatalf("qr reuse failed: %v", err)
	}
	if second.GatewayOrderNo != first.GatewayOrderNo || creator.calls != 1 {
		t.Fatalf("expected reuse: first=%s second=%s calls=%d", first.GatewayOrderNo, second.GatewayOrderNo, creator.calls)
	}

	// 强制刷新必须新建尝试，并作废旧尝试。
	refreshed, err := svc.StartRechargePaymentWithMode(context.Background(), orderID, []byte(testRechargeDigest), constants.PaymentInteractionQR, true)
	if err != nil {
		t.Fatalf("qr refresh failed: %v", err)
	}
	if refreshed.GatewayOrderNo == first.GatewayOrderNo {
		t.Fatal("force_new must create a new gateway order")
	}
	if creator.calls != 2 {
		t.Fatalf("creator calls=%d, want 2", creator.calls)
	}
	payments, err := paymentgormstore.New(db, testRechargeSecret).ListByOrderID(orderID)
	if err != nil {
		t.Fatalf("list payments failed: %v", err)
	}
	oldSuperseded := false
	for _, p := range payments {
		if p.GatewayOrderNo == first.GatewayOrderNo {
			oldSuperseded = p.SupersededAt != nil
		}
	}
	if !oldSuperseded {
		t.Fatal("force_new must supersede previous pending attempt")
	}

	// 切换设备模式：从 redirect 发起不应复用已有 qr 尝试，而要新建 redirect 尝试。
	redirectStart, err := svc.StartRechargePaymentWithMode(context.Background(), orderID, []byte(testRechargeDigest), constants.PaymentInteractionRedirect, false)
	if err != nil {
		t.Fatalf("redirect start failed: %v", err)
	}
	if creator.lastChannel != redirectID || redirectStart.GatewayOrderNo == refreshed.GatewayOrderNo {
		t.Fatalf("redirect start did not create redirect attempt: channel=%d gw=%s", creator.lastChannel, redirectStart.GatewayOrderNo)
	}
}

func TestStartRechargePaymentWithModeFallsBackToConfiguredChannel(t *testing.T) {
	db := setupRechargePaymentDB(t)
	redirectID := seedChannel(t, db, channelOpts{
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		Active:          true,
	})
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{
		BizType: constants.FulfillmentTypeGPTRecharge, Version: 0,
		ExpiresAt: time.Now().Add(time.Hour), ProductID: 1,
	})
	creator := &fakeCreator{payURL: "https://epay.example.com/pay/redirect"}
	svc := newTestService(db, defaultConfig(redirectID), creator, nil)
	start, err := svc.StartRechargePaymentWithMode(context.Background(), orderID, []byte(testRechargeDigest), constants.PaymentInteractionQR, false)
	if err != nil {
		t.Fatalf("fallback start failed: %v", err)
	}
	if creator.lastChannel != redirectID || start.InteractionMode != constants.PaymentInteractionRedirect {
		t.Fatalf("fallback channel=%d mode=%q, want redirect channel %d", creator.lastChannel, start.InteractionMode, redirectID)
	}
}

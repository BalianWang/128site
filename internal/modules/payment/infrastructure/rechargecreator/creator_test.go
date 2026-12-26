package rechargecreator_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/dujiao-next/internal/constants"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	paymentgormstore "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/rechargecreator"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

const testSecret = "recharge-creator-test-secret-with-32-bytes-0123456789"

func setupDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:recharge_creator_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&fulfillmentdomain.Fulfillment{},
		&paymentdomain.PaymentChannel{},
		&paymentdomain.Payment{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sqlDB failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	return db
}

// recordingGateway 记录建单入参，并可在建单期间改写数据库（模拟回调先到）。
type recordingGateway struct {
	calls    int
	lastNo   string
	lastIP   string
	onCreate func(paymentID uint)
	payURL   string
	err      error
}

func (g *recordingGateway) Type() string                              { return constants.PaymentProviderEpay }
func (g *recordingGateway) ValidateConfig(jsonmap.JSON, string) error { return nil }

func (g *recordingGateway) CreatePayment(_ context.Context, _ jsonmap.JSON, input paymentcontract.GatewayCreateInput) (*paymentcontract.GatewayCreateResult, error) {
	g.calls++
	g.lastNo = input.OrderNo
	g.lastIP = input.ClientIP
	if g.onCreate != nil {
		g.onCreate(input.PaymentID)
	}
	if g.err != nil {
		return nil, g.err
	}
	payURL := g.payURL
	if payURL == "" {
		payURL = "https://epay.example.com/pay/" + input.OrderNo
	}
	return &paymentcontract.GatewayCreateResult{RedirectURL: payURL, ProviderRef: "epay-" + input.OrderNo}, nil
}

type testRegistry struct {
	gateway paymentcontract.GatewayProvider
}

func (r testRegistry) Lookup(providerType, channelType string) (paymentcontract.GatewayProvider, bool) {
	if providerType == constants.PaymentProviderEpay && channelType == constants.PaymentChannelTypeAlipay {
		return r.gateway, true
	}
	return nil, false
}

type seed struct {
	orderID   uint
	paymentID uint
	channelID uint
	gatewayNo string
}

func seedAttempt(t *testing.T, db *gorm.DB, gatewayNo string) seed {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	channel := paymentdomain.PaymentChannel{
		Name:            "易支付支付宝",
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		ConfigJSON:      jsonmap.JSON{"merchant_id": "merchant-001", "epay_version": "v1", "gateway_url": "https://epay.example.com"},
		IsActive:        true,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(&channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}
	order := &orderdomain.Order{
		OrderNo:          "DJRGP-CREATOR-" + gatewayNo,
		Status:           constants.OrderStatusPendingPayment,
		Currency:         constants.SiteCurrencyDefault,
		OriginalAmount:   money.FromDecimal(decimal.NewFromInt(100)),
		TotalAmount:      money.FromDecimal(decimal.NewFromInt(100)),
		OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		BizType:          constants.FulfillmentTypeGPTRecharge,
		ClientIP:         "203.0.113.7",
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}
	attempt := &paymentdomain.Payment{
		OrderID:        order.ID,
		ChannelID:      channel.ID,
		ProviderType:   constants.PaymentProviderEpay,
		ChannelType:    constants.PaymentChannelTypeAlipay,
		Amount:         money.FromDecimal(decimal.NewFromInt(100)),
		Currency:       constants.SiteCurrencyDefault,
		FeePolicy:      constants.PaymentFeePolicyNone,
		Status:         constants.PaymentStatusInitiated,
		GatewayOrderNo: gatewayNo,
		ProviderPayload: jsonmap.JSON{
			"merchant_id":  "merchant-001",
			"epay_version": "v1",
			"gateway_url":  "https://epay.example.com",
			"biz_type":     constants.FulfillmentTypeGPTRecharge,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	attempt.PaymentAttemptKey = &attempt.GatewayOrderNo
	if err := db.Create(attempt).Error; err != nil {
		t.Fatalf("create attempt failed: %v", err)
	}
	return seed{orderID: order.ID, paymentID: attempt.ID, channelID: channel.ID, gatewayNo: gatewayNo}
}

func newCreator(t *testing.T, db *gorm.DB, gateway paymentcontract.GatewayProvider) *rechargecreator.Creator {
	t.Helper()
	creator, err := rechargecreator.New(rechargecreator.Options{
		Payments: paymentgormstore.New(db, testSecret),
		Channels: paymentgormstore.NewChannelStore(db),
		Orders:   ordergormstore.New(db, testSecret),
		Registry: testRegistry{gateway: gateway},
	})
	if err != nil {
		t.Fatalf("new creator failed: %v", err)
	}
	return creator
}

// TestCreateRechargePaymentGuardsOriginalAttempt 守住缺陷 03：网关单号与尝试状态是硬前提，
// 不一致或已结算一律不外呼。
func TestCreateRechargePaymentGuardsOriginalAttempt(t *testing.T) {
	t.Run("gateway_order_no_mismatch", func(t *testing.T) {
		db := setupDB(t)
		gateway := &recordingGateway{}
		creator := newCreator(t, db, gateway)
		s := seedAttempt(t, db, "RGP-A")

		_, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
			OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: "RGP-B",
		})
		if !errors.Is(err, rechargecreator.ErrRechargeAttemptInvalid) {
			t.Fatalf("err=%v, want ErrRechargeAttemptInvalid", err)
		}
		if gateway.calls != 0 {
			t.Fatalf("gateway calls=%d, want 0", gateway.calls)
		}
	})

	t.Run("settled_attempt_not_reopened", func(t *testing.T) {
		db := setupDB(t)
		gateway := &recordingGateway{}
		creator := newCreator(t, db, gateway)
		s := seedAttempt(t, db, "RGP-C")
		if err := db.Model(&paymentdomain.Payment{}).Where("id = ?", s.paymentID).
			Update("status", constants.PaymentStatusSuccess).Error; err != nil {
			t.Fatalf("mark success failed: %v", err)
		}

		_, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
			OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: s.gatewayNo,
		})
		if !errors.Is(err, rechargecreator.ErrRechargeAttemptSettled) {
			t.Fatalf("err=%v, want ErrRechargeAttemptSettled", err)
		}
		if gateway.calls != 0 {
			t.Fatalf("gateway calls=%d, want 0", gateway.calls)
		}
	})

	t.Run("non_recharge_order_rejected", func(t *testing.T) {
		db := setupDB(t)
		gateway := &recordingGateway{}
		creator := newCreator(t, db, gateway)
		s := seedAttempt(t, db, "RGP-D")
		if err := db.Model(&orderdomain.Order{}).Where("id = ?", s.orderID).
			Update("biz_type", "shop").Error; err != nil {
			t.Fatalf("change biz type failed: %v", err)
		}

		_, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
			OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: s.gatewayNo,
		})
		if !errors.Is(err, rechargecreator.ErrRechargeAttemptInvalid) {
			t.Fatalf("err=%v, want ErrRechargeAttemptInvalid", err)
		}
		if gateway.calls != 0 {
			t.Fatalf("gateway calls=%d, want 0", gateway.calls)
		}
	})
}

// TestCreateRechargePaymentUsesOriginalGatewayOrderNo 守住缺陷 03：
// 外呼用已落库的原网关单号，回写只落到这一行，且不新建第二条尝试。
func TestCreateRechargePaymentUsesOriginalGatewayOrderNo(t *testing.T) {
	db := setupDB(t)
	gateway := &recordingGateway{payURL: "https://epay.example.com/pay/RGP-E"}
	creator := newCreator(t, db, gateway)
	s := seedAttempt(t, db, "RGP-E")

	start, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
		OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: s.gatewayNo, ClientIP: "203.0.113.9",
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if gateway.lastNo != s.gatewayNo {
		t.Fatalf("gateway order no=%q, want %q", gateway.lastNo, s.gatewayNo)
	}
	if gateway.lastIP != "203.0.113.9" {
		t.Fatalf("gateway client ip=%q", gateway.lastIP)
	}
	if start.PayURL != "https://epay.example.com/pay/RGP-E" || start.GatewayOrderNo != s.gatewayNo {
		t.Fatalf("start=%+v", start)
	}

	var persisted paymentdomain.Payment
	if err := db.First(&persisted, s.paymentID).Error; err != nil {
		t.Fatalf("reload payment failed: %v", err)
	}
	if persisted.PayURL != start.PayURL || persisted.Status != constants.PaymentStatusPending {
		t.Fatalf("writeback mismatch: %+v", persisted)
	}
	var count int64
	if err := db.Model(&paymentdomain.Payment{}).Where("order_id = ?", s.orderID).Count(&count).Error; err != nil {
		t.Fatalf("count payments failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("payments=%d, want 1（不得新建第二条尝试）", count)
	}
}

// TestCreateRechargePaymentDoesNotOverwriteCallback 守住缺陷 03：外呼期间回调先到并
// 把尝试改成成功时，建单回写不得覆盖成功状态与既有链接。
func TestCreateRechargePaymentDoesNotOverwriteCallback(t *testing.T) {
	db := setupDB(t)
	gateway := &recordingGateway{}
	creator := newCreator(t, db, gateway)
	s := seedAttempt(t, db, "RGP-F")
	gateway.onCreate = func(paymentID uint) {
		if err := db.Model(&paymentdomain.Payment{}).Where("id = ?", paymentID).
			Updates(map[string]any{"status": constants.PaymentStatusSuccess, "pay_url": ""}).Error; err != nil {
			t.Errorf("flip to success failed: %v", err)
		}
	}

	start, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
		OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: s.gatewayNo,
	})
	if err != nil {
		t.Fatalf("create must not fail when callback already settled: %v", err)
	}
	if start.PayURL == "" {
		t.Fatal("current request should still receive the link")
	}

	var persisted paymentdomain.Payment
	if err := db.First(&persisted, s.paymentID).Error; err != nil {
		t.Fatalf("reload payment failed: %v", err)
	}
	if persisted.Status != constants.PaymentStatusSuccess {
		t.Fatalf("status=%q, want success（不得被建单回写覆盖）", persisted.Status)
	}
	if persisted.PayURL != "" {
		t.Fatalf("pay url=%q, want untouched", persisted.PayURL)
	}
}

// TestNewRequiresAllDependencies 依赖预检：缺任一端口即拒绝构造，避免运行期才失败。
func TestNewRequiresAllDependencies(t *testing.T) {
	db := setupDB(t)
	if _, err := rechargecreator.New(rechargecreator.Options{
		Payments: paymentgormstore.New(db, testSecret),
		Channels: paymentgormstore.NewChannelStore(db),
		Orders:   nil,
		Registry: testRegistry{gateway: &recordingGateway{}},
	}); err == nil {
		t.Fatal("missing orders port must be rejected at construction")
	}
}

// TestRechargeCreateRejectsChannelSnapshotDrift 缺陷 N19：建单前必须复核渠道身份。
// 渠道被改指到另一个商户 / 版本 / 网关后，用当前配置外呼等于把钱发给错的商户。
func TestRechargeCreateRejectsChannelSnapshotDrift(t *testing.T) {
	drifted := func(overrides jsonmap.JSON) jsonmap.JSON {
		config := jsonmap.JSON{
			"merchant_id":  "merchant-001",
			"epay_version": "v1",
			"gateway_url":  "https://epay.example.com",
		}
		for key, value := range overrides {
			config[key] = value
		}
		return config
	}
	cases := []struct {
		name   string
		config jsonmap.JSON
		want   error
	}{
		{name: "merchant_changed", config: drifted(jsonmap.JSON{"merchant_id": "merchant-999"}), want: rechargecreator.ErrRechargeAttemptInvalid},
		{name: "version_changed", config: drifted(jsonmap.JSON{"epay_version": "v2"}), want: rechargecreator.ErrRechargeAttemptInvalid},
		{name: "gateway_changed", config: drifted(jsonmap.JSON{"gateway_url": "https://other-gw.example.net"}), want: rechargecreator.ErrRechargeAttemptInvalid},
		{name: "gateway_url_missing", config: jsonmap.JSON{"merchant_id": "merchant-001", "epay_version": "v1"}, want: rechargecreator.ErrRechargeChannelUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			gateway := &recordingGateway{}
			creator := newCreator(t, db, gateway)
			s := seedAttempt(t, db, "RGP-DRIFT")
			if err := db.Model(&paymentdomain.PaymentChannel{}).Where("id = ?", s.channelID).
				Update("config_json", tc.config).Error; err != nil {
				t.Fatalf("drift channel config failed: %v", err)
			}

			_, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
				OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: s.gatewayNo,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v, want %v", err, tc.want)
			}
			if gateway.calls != 0 {
				t.Fatalf("gateway calls=%d, want 0 (drifted identity must not go outbound)", gateway.calls)
			}
		})
	}
}

// TestRechargeCreateRejectedMarksAttemptFailed 缺陷 N19：网关明确没受理时把尝试 CAS 成
// 失败并标注受控异常码，买家下次点击就会走新尝试；网络类错误则绝不置失败；已被回调
// 接管的记录绝不被翻成失败。
func TestRechargeCreateRejectedMarksAttemptFailed(t *testing.T) {
	rejections := []struct {
		name string
		err  error
	}{
		{name: "config_invalid", err: paymentcontract.ErrGatewayConfigInvalid},
		{name: "auth_failed", err: paymentcontract.ErrGatewayAuthFailed},
		{name: "signature_invalid", err: paymentcontract.ErrGatewaySignatureInvalid},
		{name: "unsupported_channel", err: paymentcontract.ErrGatewayUnsupportedChannel},
		{name: "provider_not_found", err: paymentcontract.ErrGatewayProviderNotFound},
		// 上游明确拒单（失败码且无回单号）同样属于"可证实未建单"（缺陷 N19）。
		{name: "gateway_rejected", err: paymentcontract.ErrGatewayRejected},
	}
	for _, rejection := range rejections {
		t.Run("rejected_"+rejection.name, func(t *testing.T) {
			db := setupDB(t)
			gateway := &recordingGateway{err: rejection.err}
			creator := newCreator(t, db, gateway)
			s := seedAttempt(t, db, "RGP-REJ")

			_, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
				OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: s.gatewayNo,
			})
			if !errors.Is(err, paymentcontract.ErrRechargeCreateRejected) {
				t.Fatalf("err=%v, want ErrRechargeCreateRejected", err)
			}
			var after paymentdomain.Payment
			if err := db.First(&after, s.paymentID).Error; err != nil {
				t.Fatalf("reload attempt failed: %v", err)
			}
			if after.Status != constants.PaymentStatusFailed {
				t.Fatalf("status=%q, want failed", after.Status)
			}
			if after.ExceptionCode != "create_rejected_by_gateway" {
				t.Fatalf("exception_code=%q, want controlled code", after.ExceptionCode)
			}
			if after.PayURL != "" || after.QRCode != "" {
				t.Fatalf("rejected attempt must stay link-less: pay=%q qr=%q", after.PayURL, after.QRCode)
			}
		})
	}

	t.Run("network_failure_stays_undecided", func(t *testing.T) {
		db := setupDB(t)
		gateway := &recordingGateway{err: paymentcontract.ErrGatewayRequestFailed}
		creator := newCreator(t, db, gateway)
		s := seedAttempt(t, db, "RGP-NET")

		_, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
			OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: s.gatewayNo,
		})
		if !errors.Is(err, paymentcontract.ErrGatewayRequestFailed) {
			t.Fatalf("err=%v, want the raw gateway error", err)
		}
		if errors.Is(err, paymentcontract.ErrRechargeCreateRejected) {
			t.Fatal("network failure must not be reported as a definite rejection")
		}
		var after paymentdomain.Payment
		if err := db.First(&after, s.paymentID).Error; err != nil {
			t.Fatalf("reload attempt failed: %v", err)
		}
		if after.Status != constants.PaymentStatusInitiated || after.ExceptionCode != "" {
			t.Fatalf("undecided attempt must stay initiated: status=%q code=%q", after.Status, after.ExceptionCode)
		}
	})

	t.Run("parse_failure_stays_undecided", func(t *testing.T) {
		db := setupDB(t)
		gateway := &recordingGateway{err: paymentcontract.ErrGatewayResponseInvalid}
		creator := newCreator(t, db, gateway)
		s := seedAttempt(t, db, "RGP-PARSE")

		_, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
			OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: s.gatewayNo,
		})
		if !errors.Is(err, paymentcontract.ErrGatewayResponseInvalid) {
			t.Fatalf("err=%v, want the raw gateway error", err)
		}
		var after paymentdomain.Payment
		if err := db.First(&after, s.paymentID).Error; err != nil {
			t.Fatalf("reload attempt failed: %v", err)
		}
		if after.Status != constants.PaymentStatusInitiated {
			t.Fatalf("parse failure must stay undecided, got status=%q", after.Status)
		}
	})

	// 外呼期间尝试已被回调接管：失败写入的 CAS 不得覆盖已经落库的事实。
	t.Run("concurrent_takeover_is_not_overwritten", func(t *testing.T) {
		db := setupDB(t)
		gateway := &recordingGateway{err: paymentcontract.ErrGatewayAuthFailed}
		gateway.onCreate = func(paymentID uint) {
			if err := db.Model(&paymentdomain.Payment{}).Where("id = ?", paymentID).
				Updates(map[string]any{
					"status":  constants.PaymentStatusPending,
					"pay_url": "https://epay.example.com/pay/taken-over",
				}).Error; err != nil {
				t.Errorf("simulate takeover failed: %v", err)
			}
		}
		creator := newCreator(t, db, gateway)
		s := seedAttempt(t, db, "RGP-CAS")

		_, err := creator.CreateRechargePayment(context.Background(), paymentcontract.RechargeCreateInput{
			OrderID: s.orderID, PaymentID: s.paymentID, ChannelID: s.channelID, GatewayOrderNo: s.gatewayNo,
		})
		if !errors.Is(err, paymentcontract.ErrRechargeCreateRejected) {
			t.Fatalf("err=%v, want ErrRechargeCreateRejected", err)
		}
		var after paymentdomain.Payment
		if err := db.First(&after, s.paymentID).Error; err != nil {
			t.Fatalf("reload attempt failed: %v", err)
		}
		if after.Status != constants.PaymentStatusPending || after.ExceptionCode != "" {
			t.Fatalf("taken-over attempt must not be flipped to failed: status=%q code=%q", after.Status, after.ExceptionCode)
		}
		if after.PayURL != "https://epay.example.com/pay/taken-over" {
			t.Fatalf("taken-over link must not be cleared: pay=%q", after.PayURL)
		}
	})
}

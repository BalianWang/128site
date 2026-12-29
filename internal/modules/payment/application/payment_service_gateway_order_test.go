package application

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"

	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"

	userdomain "github.com/dujiao-next/internal/modules/identity/user/domain"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	walletcontract "github.com/dujiao-next/internal/modules/wallet/contract"
	walletdomain "github.com/dujiao-next/internal/modules/wallet/domain"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/jsonslice"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func TestValidateOrderChannelEligibilityUsesPersistedOrderIdentity(t *testing.T) {
	levelID := uint(2)
	channel := paymentdomain.PaymentChannel{
		PaymentRoles: jsonslice.Strings{constants.PaymentRoleMember},
		MemberLevels: jsonslice.Uints{levelID},
		PaymentTypes: jsonslice.Strings{constants.PaymentTypeOrder},
	}
	memberOrder := &orderdomain.Order{UserID: 10, MemberLevelID: &levelID}
	if err := validateOrderChannelEligibility(channel, memberOrder); err != nil {
		t.Fatalf("eligible persisted member order rejected: %v", err)
	}
	if err := validateOrderChannelEligibility(channel, &orderdomain.Order{}); err != ErrPaymentChannelNotAllowedForProduct {
		t.Fatalf("guest bypass error = %v, want channel rejection", err)
	}
	wrongLevel := uint(3)
	if err := validateOrderChannelEligibility(channel, &orderdomain.Order{UserID: 10, MemberLevelID: &wrongLevel}); err != ErrPaymentChannelNotAllowedForProduct {
		t.Fatalf("member-level bypass error = %v, want channel rejection", err)
	}
}

func TestFilterOrderEligibleChannelsDropsChannelsCreatePaymentWouldReject(t *testing.T) {
	levelID := uint(2)
	open := paymentdomain.PaymentChannel{ID: 1}
	vipOnly := paymentdomain.PaymentChannel{ID: 2, MemberLevels: jsonslice.Uints{3}}
	rechargeOnly := paymentdomain.PaymentChannel{ID: 3, PaymentTypes: jsonslice.Strings{constants.PaymentTypeWallet}}
	order := &orderdomain.Order{UserID: 10, MemberLevelID: &levelID}

	got := (&PaymentService{}).FilterOrderEligibleChannels([]paymentdomain.PaymentChannel{open, vipOnly, rechargeOnly}, order)
	if len(got) != 1 || got[0].ID != open.ID {
		t.Fatalf("filtered channels = %+v, want only channel 1", got)
	}
}

func TestValidateWalletChannelEligibilityRejectsOrderOnlyChannel(t *testing.T) {
	channel := paymentdomain.PaymentChannel{
		PaymentRoles: jsonslice.Strings{constants.PaymentRoleMember},
		PaymentTypes: jsonslice.Strings{constants.PaymentTypeOrder},
	}
	user := &userdomain.User{ID: 10}
	if err := validateWalletChannelEligibility(channel, user); err != ErrPaymentChannelNotAllowedForRecharge {
		t.Fatalf("wallet payment-type bypass error = %v, want recharge rejection", err)
	}
}

func TestBuildOrderSubject(t *testing.T) {
	tests := []struct {
		name  string
		order *orderdomain.Order
		want  string
	}{
		{
			name: "nil order",
			want: "",
		},
		{
			name: "always uses order number regardless of item titles",
			order: &orderdomain.Order{
				OrderNo: "DJ-LEGACY-1",
				Items: []orderdomain.OrderItem{
					{TitleJSON: jsonmap.JSON{"zh-CN": "父订单商品"}},
				},
			},
			want: "DJ-LEGACY-1",
		},
		{
			name: "trims order number",
			order: &orderdomain.Order{
				OrderNo: " DJ-FALLBACK-1 ",
			},
			want: "DJ-FALLBACK-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildOrderSubject(tt.order); got != tt.want {
				t.Fatalf("buildOrderSubject() = %q, want %q", got, tt.want)
			}
		})
	}
}

type emptyProviderRefProvider struct {
	onCreate           func(paymentcontract.GatewayCreateInput)
	displayChannelType string
	createErr          error
}

func registerTestGateway(t *testing.T, svc *PaymentService, providerType, channelType string, gateway paymentcontract.GatewayProvider) {
	t.Helper()
	registry, ok := svc.paymentProviderRegistry.(interface {
		Register(string, string, paymentcontract.GatewayProvider)
	})
	if !ok {
		t.Fatal("payment provider registry does not support test registration")
	}
	registry.Register(providerType, channelType, gateway)
}

func (p emptyProviderRefProvider) Type() string {
	return constants.PaymentProviderOfficial + ":" + constants.PaymentChannelTypeWechat
}

func (p emptyProviderRefProvider) ValidateConfig(jsonmap.JSON, string) error {
	return nil
}

func (p emptyProviderRefProvider) CreatePayment(_ context.Context, _ jsonmap.JSON, input paymentcontract.GatewayCreateInput) (*paymentcontract.GatewayCreateResult, error) {
	if p.onCreate != nil {
		p.onCreate(input)
	}
	if p.createErr != nil {
		return nil, p.createErr
	}
	return &paymentcontract.GatewayCreateResult{
		QRCodeURL:          "weixin://wxpay/bizpayurl?pr=test",
		DisplayChannelType: p.displayChannelType,
	}, nil
}

type fakeGatewaySecurityTester struct {
	emptyProviderRefProvider
	result *paymentcontract.GatewaySecurityTestResult
	err    error
}

func (p fakeGatewaySecurityTester) TestSecurity(context.Context, jsonmap.JSON) (*paymentcontract.GatewaySecurityTestResult, error) {
	return p.result, p.err
}

func TestChannelSecurityUsesSavedWechatPayChannel(t *testing.T) {
	service, db := setupPaymentServiceWalletTest(t)
	channel := &paymentdomain.PaymentChannel{
		Name:            "WeChat Pay",
		ProviderType:    constants.PaymentProviderOfficial,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionQR,
		ConfigJSON: jsonmap.JSON{
			"verification_mode": "combined",
		},
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel: %v", err)
	}
	expected := &paymentcontract.GatewaySecurityTestResult{
		VerificationMode:         "wechatpay_public_key",
		ResponseSerial:           "PUB_KEY_ID_3000000001",
		RequestSignatureAccepted: true,
		ResponseSignatureValid:   true,
		EchoMessageMatched:       true,
	}
	registerTestGateway(t, service, constants.PaymentProviderOfficial, constants.PaymentChannelTypeWechat, fakeGatewaySecurityTester{
		result: expected,
	})

	result, err := service.TestChannelSecurity(context.Background(), channel.ID)
	if err != nil {
		t.Fatalf("test channel security: %v", err)
	}
	if result != expected {
		t.Fatalf("security result = %+v, want %+v", result, expected)
	}
}

func TestChannelSecurityMapsSignatureFailure(t *testing.T) {
	service, db := setupPaymentServiceWalletTest(t)
	channel := &paymentdomain.PaymentChannel{
		Name:            "WeChat Pay",
		ProviderType:    constants.PaymentProviderOfficial,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionQR,
		ConfigJSON:      jsonmap.JSON{},
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel: %v", err)
	}
	registerTestGateway(t, service, constants.PaymentProviderOfficial, constants.PaymentChannelTypeWechat, fakeGatewaySecurityTester{
		err: paymentcontract.ErrGatewaySignatureInvalid,
	})

	_, err := service.TestChannelSecurity(context.Background(), channel.ID)
	if !errors.Is(err, ErrPaymentGatewayResponseInvalid) {
		t.Fatalf("signature failure = %v, want ErrPaymentGatewayResponseInvalid", err)
	}
}

func TestShouldUseGatewayOrderNo(t *testing.T) {
	tests := []struct {
		name    string
		channel *paymentdomain.PaymentChannel
		want    bool
	}{
		{
			name: "epay",
			channel: &paymentdomain.PaymentChannel{
				ProviderType: constants.PaymentProviderEpay,
			},
			want: true,
		},
		{
			name: "epusdt",
			channel: &paymentdomain.PaymentChannel{
				ProviderType: constants.PaymentProviderBepusdt,
			},
			want: true,
		},
		{
			name: "okpay",
			channel: &paymentdomain.PaymentChannel{
				ProviderType: constants.PaymentProviderOkpay,
			},
			want: true,
		},
		{
			name: "tokenpay",
			channel: &paymentdomain.PaymentChannel{
				ProviderType: constants.PaymentProviderTokenpay,
			},
			want: true,
		},
		{
			name: "official wechat",
			channel: &paymentdomain.PaymentChannel{
				ProviderType: constants.PaymentProviderOfficial,
				ChannelType:  constants.PaymentChannelTypeWechat,
			},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldUseGatewayOrderNo(tc.channel); got != tc.want {
				t.Fatalf("shouldUseGatewayOrderNo() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveGatewayOrderNo(t *testing.T) {
	channel := &paymentdomain.PaymentChannel{ProviderType: constants.PaymentProviderBepusdt}
	payment := &paymentdomain.Payment{ID: 123}

	gotFirst := resolveGatewayOrderNo(channel, payment)
	if gotFirst == "" {
		t.Fatalf("resolveGatewayOrderNo() should generate gateway order no")
	}
	if gotFirst == "DJP123" {
		t.Fatalf("resolveGatewayOrderNo() should not leak payment id, got %s", gotFirst)
	}
	if !strings.HasPrefix(gotFirst, "DJP") {
		t.Fatalf("resolveGatewayOrderNo() should keep DJP prefix, got %s", gotFirst)
	}

	payment.GatewayOrderNo = "CUSTOM-1"
	if got := resolveGatewayOrderNo(channel, payment); got != "CUSTOM-1" {
		t.Fatalf("resolveGatewayOrderNo() should reuse stored value, got %s", got)
	}
	payment.GatewayOrderNo = ""

	gotFallback := resolveGatewayOrderNo(channel, payment)
	if gotFallback == "" {
		t.Fatalf("resolveGatewayOrderNo() fallback should not be empty")
	}
	if gotFallback == "DJP123" {
		t.Fatalf("resolveGatewayOrderNo() fallback should not leak payment id, got %s", gotFallback)
	}
	if !strings.HasPrefix(gotFallback, "DJP") {
		t.Fatalf("resolveGatewayOrderNo() fallback should keep DJP prefix, got %s", gotFallback)
	}
	if gotFallback == gotFirst {
		t.Fatalf("resolveGatewayOrderNo() should generate new gateway order no for a new payment attempt")
	}

	official := &paymentdomain.PaymentChannel{ProviderType: constants.PaymentProviderOfficial}
	if got := resolveGatewayOrderNo(official, payment); got == "" {
		t.Fatalf("official provider should also use gateway order no")
	}
}

func TestApplyProviderPaymentFallsBackToWechatGatewayOrderNoWhenProviderRefEmpty(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()

	order := &orderdomain.Order{
		OrderNo:                 "DJTESTWECHAT001",
		UserID:                  1,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          money.FromDecimal(decimal.NewFromInt(1)),
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		TotalAmount:             money.FromDecimal(decimal.NewFromInt(1)),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(decimal.NewFromInt(1)),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	channel := &paymentdomain.PaymentChannel{
		ProviderType:    constants.PaymentProviderOfficial,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionQR,
		FeeRate:         money.FromDecimal(decimal.Zero),
		ConfigJSON: jsonmap.JSON{
			"notify_url": "https://api.example.com/api/v1/payments/callback",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}

	payment := &paymentdomain.Payment{
		OrderID:         order.ID,
		ChannelID:       channel.ID,
		ProviderType:    channel.ProviderType,
		ChannelType:     channel.ChannelType,
		InteractionMode: channel.InteractionMode,
		Amount:          money.FromDecimal(decimal.RequireFromString("1.00")),
		FeeRate:         money.FromDecimal(decimal.Zero),
		FeeAmount:       money.FromDecimal(decimal.Zero),
		Currency:        "CNY",
		Status:          constants.PaymentStatusInitiated,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}

	var providerInputOrderNo string
	registerTestGateway(t, svc, constants.PaymentProviderOfficial, constants.PaymentChannelTypeWechat, emptyProviderRefProvider{
		onCreate: func(input paymentcontract.GatewayCreateInput) {
			providerInputOrderNo = strings.TrimSpace(input.OrderNo)
		},
	})

	if err := svc.applyProviderPayment(CreatePaymentInput{
		ClientIP: "127.0.0.1",
		Context:  context.Background(),
	}, order, channel, payment); err != nil {
		t.Fatalf("applyProviderPayment failed: %v", err)
	}

	if payment.GatewayOrderNo == "" {
		t.Fatalf("payment gateway order no should not be empty")
	}
	if !strings.HasPrefix(payment.GatewayOrderNo, "DJP") {
		t.Fatalf("payment gateway order no should keep DJP prefix, got %s", payment.GatewayOrderNo)
	}
	if providerInputOrderNo != payment.GatewayOrderNo {
		t.Fatalf("wechat create order no = %s, want %s", providerInputOrderNo, payment.GatewayOrderNo)
	}
	if payment.ProviderRef != payment.GatewayOrderNo {
		t.Fatalf("provider ref fallback = %s, want gateway order no %s", payment.ProviderRef, payment.GatewayOrderNo)
	}
	if payment.ProviderRef == order.OrderNo {
		t.Fatalf("provider ref should not fall back to business order no")
	}
}

func TestApplyProviderPaymentStoresDisplayChannelType(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()

	order := &orderdomain.Order{
		OrderNo:                 "DJTESTDISPLAY001",
		UserID:                  1,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          money.FromDecimal(decimal.NewFromInt(10)),
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		TotalAmount:             money.FromDecimal(decimal.NewFromInt(10)),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(decimal.NewFromInt(10)),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	channel := &paymentdomain.PaymentChannel{
		ProviderType:    constants.PaymentProviderOfficial,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionQR,
		FeeRate:         money.FromDecimal(decimal.Zero),
		ConfigJSON: jsonmap.JSON{
			"notify_url": "https://api.example.com/api/v1/payments/callback",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}

	payment := &paymentdomain.Payment{
		OrderID:         order.ID,
		ChannelID:       channel.ID,
		ProviderType:    channel.ProviderType,
		ChannelType:     channel.ChannelType,
		InteractionMode: channel.InteractionMode,
		Amount:          money.FromDecimal(decimal.RequireFromString("10.00")),
		FeeRate:         money.FromDecimal(decimal.Zero),
		FeeAmount:       money.FromDecimal(decimal.Zero),
		Currency:        "CNY",
		Status:          constants.PaymentStatusInitiated,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}

	registerTestGateway(t, svc, constants.PaymentProviderOfficial, constants.PaymentChannelTypeWechat, emptyProviderRefProvider{
		displayChannelType: "usdt.arbitrum",
	})

	if err := svc.applyProviderPayment(CreatePaymentInput{
		ClientIP: "127.0.0.1",
		Context:  context.Background(),
	}, order, channel, payment); err != nil {
		t.Fatalf("applyProviderPayment failed: %v", err)
	}

	if payment.ProviderPayload == nil {
		t.Fatalf("provider payload should be recorded")
	}
	if got := payment.ProviderPayload["display_channel_type"]; got != "usdt.arbitrum" {
		t.Fatalf("display_channel_type = %v, want usdt.arbitrum", got)
	}
}

func TestPaymentDisplayChannelTypeLifecycle(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()

	order := &orderdomain.Order{
		OrderNo:                 "DJTESTDISPLAYLIFECYCLE001",
		UserID:                  1,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          money.FromDecimal(decimal.NewFromInt(10)),
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		TotalAmount:             money.FromDecimal(decimal.NewFromInt(10)),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(decimal.NewFromInt(10)),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	channel := &paymentdomain.PaymentChannel{
		Name:            "BEpusdt Arbitrum",
		ProviderType:    constants.PaymentProviderBepusdt,
		ChannelType:     constants.PaymentProviderBepusdt,
		InteractionMode: constants.PaymentInteractionRedirect,
		FeeRate:         money.FromDecimal(decimal.Zero),
		ConfigJSON: jsonmap.JSON{
			"notify_url": "https://api.example.com/api/v1/payments/callback",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}

	payment := &paymentdomain.Payment{
		OrderID:         order.ID,
		ChannelID:       channel.ID,
		ProviderType:    channel.ProviderType,
		ChannelType:     channel.ChannelType,
		InteractionMode: channel.InteractionMode,
		Amount:          money.FromDecimal(decimal.NewFromInt(10)),
		FeeRate:         money.FromDecimal(decimal.Zero),
		FeeAmount:       money.FromDecimal(decimal.Zero),
		Currency:        "CNY",
		Status:          constants.PaymentStatusInitiated,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}

	registerTestGateway(t, svc, constants.PaymentProviderBepusdt, "", emptyProviderRefProvider{
		displayChannelType: "usdt.arbitrum",
	})
	if err := svc.applyProviderPayment(CreatePaymentInput{
		ClientIP: "127.0.0.1",
		Context:  context.Background(),
	}, order, channel, payment); err != nil {
		t.Fatalf("create provider payment failed: %v", err)
	}
	if got := notificationPayloadString(payment.ProviderPayload, "display_channel_type"); got != "usdt.arbitrum" {
		t.Fatalf("display_channel_type after create = %q, want usdt.arbitrum", got)
	}

	paidAt := time.Now()
	if _, err := svc.HandleCallback(PaymentCallbackInput{
		PaymentID:   payment.ID,
		OrderNo:     payment.GatewayOrderNo,
		ChannelID:   channel.ID,
		Status:      constants.PaymentStatusSuccess,
		ProviderRef: "BEP-CALLBACK-1",
		Amount:      payment.Amount,
		Currency:    payment.Currency,
		PaidAt:      &paidAt,
		Payload: jsonmap.JSON{
			"trade_id": "BEP-CALLBACK-1",
			"status":   float64(2),
		},
	}); err != nil {
		t.Fatalf("handle callback failed: %v", err)
	}

	storedPayment, err := svc.GetPayment(payment.ID)
	if err != nil {
		t.Fatalf("reload payment failed: %v", err)
	}
	if got := notificationPayloadString(storedPayment.ProviderPayload, "display_channel_type"); got != "usdt.arbitrum" {
		t.Fatalf("display_channel_type after callback reload = %q, want usdt.arbitrum", got)
	}
	if got := notificationPayloadString(storedPayment.ProviderPayload, "trade_id"); got != "BEP-CALLBACK-1" {
		t.Fatalf("callback trade_id after reload = %q, want BEP-CALLBACK-1", got)
	}

	notificationPayload := svc.buildOrderNotificationPayload(order, storedPayment)
	if got := notificationPayloadString(notificationPayload, "payment_channel"); got != "bepusdt/usdt.arbitrum" {
		t.Fatalf("notification payment_channel = %q, want bepusdt/usdt.arbitrum", got)
	}

	adminPayments, _, err := svc.ListPayments(paymentcontract.ListFilter{
		Page:        1,
		PageSize:    10,
		OrderID:     order.ID,
		Lightweight: true,
	})
	if err != nil {
		t.Fatalf("list admin payments failed: %v", err)
	}
	if len(adminPayments) != 1 {
		t.Fatalf("admin payment count = %d, want 1", len(adminPayments))
	}
	if got := adminPayments[0].DisplayChannelType; got != "usdt.arbitrum" {
		t.Fatalf("admin display_channel_type = %q, want usdt.arbitrum", got)
	}
}

func TestApplyProviderPaymentUsesGatewayOrderNoForBepusdt(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()

	order := &orderdomain.Order{
		OrderNo:                 "DJTESTGATEWAY001",
		UserID:                  1,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          money.FromDecimal(decimal.NewFromInt(50)),
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		TotalAmount:             money.FromDecimal(decimal.NewFromInt(50)),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(decimal.NewFromInt(50)),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	var gotOrderID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var payload map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request failed: %v", err)
		}
		gotOrderID = strings.TrimSpace(payload["order_id"].(string))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status_code":200,"message":"ok","data":{"trade_id":"TRX-1001","order_id":"` + gotOrderID + `","amount":"50.00","actual_amount":"7.00","token":"USDT","expiration_time":1800,"payment_url":"https://pay.example.com/checkout"}}`))
	}))
	defer server.Close()

	channel := &paymentdomain.PaymentChannel{
		ProviderType:    constants.PaymentProviderBepusdt,
		ChannelType:     constants.PaymentChannelTypeUsdtTrc20,
		InteractionMode: constants.PaymentInteractionRedirect,
		FeeRate:         money.FromDecimal(decimal.Zero),
		ConfigJSON: jsonmap.JSON{
			"gateway_url": server.URL,
			"auth_token":  "token-001",
			"trade_type":  "usdt.trc20",
			"fiat":        "CNY",
			"notify_url":  "https://example.com/callback",
			"return_url":  "https://example.com/pay-return",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}

	payment := &paymentdomain.Payment{
		OrderID:         order.ID,
		ChannelID:       channel.ID,
		ProviderType:    channel.ProviderType,
		ChannelType:     channel.ChannelType,
		InteractionMode: channel.InteractionMode,
		Amount:          money.FromDecimal(decimal.RequireFromString("50.00")),
		FeeRate:         money.FromDecimal(decimal.Zero),
		FeeAmount:       money.FromDecimal(decimal.Zero),
		Currency:        "CNY",
		Status:          constants.PaymentStatusInitiated,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}

	if err := svc.applyProviderPayment(CreatePaymentInput{
		ClientIP: "127.0.0.1",
		Context:  context.Background(),
	}, order, channel, payment); err != nil {
		t.Fatalf("applyProviderPayment failed: %v", err)
	}

	if payment.GatewayOrderNo == "" {
		t.Fatalf("payment gateway order no should not be empty")
	}
	if payment.GatewayOrderNo == order.OrderNo {
		t.Fatalf("payment gateway order no should differ from business order no, got %s", payment.GatewayOrderNo)
	}
	if !strings.HasPrefix(payment.GatewayOrderNo, "DJP") {
		t.Fatalf("payment gateway order no should keep DJP prefix, got %s", payment.GatewayOrderNo)
	}
	if gotOrderID != payment.GatewayOrderNo {
		t.Fatalf("epusdt order_id = %s, want %s", gotOrderID, payment.GatewayOrderNo)
	}
	if payment.ProviderRef != "TRX-1001" {
		t.Fatalf("provider ref = %s, want TRX-1001", payment.ProviderRef)
	}
}

func TestApplyProviderPaymentUsesGatewayOrderNoForOkpay(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()

	order := &orderdomain.Order{
		OrderNo:                 "DJTESTOKPAY001",
		UserID:                  1,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          money.FromDecimal(decimal.NewFromInt(88)),
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		TotalAmount:             money.FromDecimal(decimal.NewFromInt(88)),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(decimal.NewFromInt(88)),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	var gotUniqueID string
	var gotAmount string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form failed: %v", err)
		}
		gotUniqueID = strings.TrimSpace(r.PostForm.Get("unique_id"))
		gotAmount = strings.TrimSpace(r.PostForm.Get("amount"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","code":200,"data":{"order_id":"OKPAY-ORDER-1001","pay_url":"https://pay.example.com/okpay"}}`))
	}))
	defer server.Close()

	channel := &paymentdomain.PaymentChannel{
		ProviderType:    constants.PaymentProviderOkpay,
		ChannelType:     constants.PaymentChannelTypeUsdt,
		InteractionMode: constants.PaymentInteractionQR,
		FeeRate:         money.FromDecimal(decimal.Zero),
		ConfigJSON: jsonmap.JSON{
			"gateway_url":    server.URL,
			"merchant_id":    "shop-1001",
			"merchant_token": "token-1001",
			"return_url":     "https://example.com/pay",
			"callback_url":   "https://api.example.com/api/v1/payments/callback",
			"exchange_rate":  "7",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}

	payment := &paymentdomain.Payment{
		OrderID:         order.ID,
		ChannelID:       channel.ID,
		ProviderType:    channel.ProviderType,
		ChannelType:     channel.ChannelType,
		InteractionMode: channel.InteractionMode,
		Amount:          money.FromDecimal(decimal.RequireFromString("88.00")),
		FeeRate:         money.FromDecimal(decimal.Zero),
		FeeAmount:       money.FromDecimal(decimal.Zero),
		Currency:        "CNY",
		Status:          constants.PaymentStatusInitiated,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}

	if err := svc.applyProviderPayment(CreatePaymentInput{
		ClientIP: "127.0.0.1",
		Context:  context.Background(),
	}, order, channel, payment); err != nil {
		t.Fatalf("applyProviderPayment failed: %v", err)
	}

	if payment.GatewayOrderNo == "" {
		t.Fatalf("payment gateway order no should not be empty")
	}
	if gotUniqueID != payment.GatewayOrderNo {
		t.Fatalf("okpay unique_id = %s, want %s", gotUniqueID, payment.GatewayOrderNo)
	}
	if gotAmount != "616.00000000" {
		t.Fatalf("okpay amount = %s, want 616.00000000", gotAmount)
	}
	if payment.ProviderRef != "OKPAY-ORDER-1001" {
		t.Fatalf("provider ref = %s, want OKPAY-ORDER-1001", payment.ProviderRef)
	}
	if payment.PayURL != "https://pay.example.com/okpay" {
		t.Fatalf("unexpected pay url: %s", payment.PayURL)
	}
	if payment.QRCode != "https://pay.example.com/okpay" {
		t.Fatalf("unexpected qr code: %s", payment.QRCode)
	}
}

func TestApplyProviderPaymentBuildsRedirectURLForEpay(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()

	order := &orderdomain.Order{
		OrderNo:                 "DJTESTEPAYREDIRECT001",
		UserID:                  1,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          money.FromDecimal(decimal.NewFromInt(20)),
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		TotalAmount:             money.FromDecimal(decimal.NewFromInt(20)),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(decimal.NewFromInt(20)),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	channel := &paymentdomain.PaymentChannel{
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		FeeRate:         money.FromDecimal(decimal.Zero),
		ConfigJSON: jsonmap.JSON{
			"gateway_url":  "https://gateway.example.com",
			"epay_version": "v1",
			"merchant_id":  "1001",
			"merchant_key": "key-001",
			"notify_url":   "https://api.example.com/api/v1/payments/callback",
			"return_url":   "https://shop.example.com/pay",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}

	payment := &paymentdomain.Payment{
		OrderID:         order.ID,
		ChannelID:       channel.ID,
		ProviderType:    channel.ProviderType,
		ChannelType:     channel.ChannelType,
		InteractionMode: channel.InteractionMode,
		Amount:          money.FromDecimal(decimal.RequireFromString("20.00")),
		FeeRate:         money.FromDecimal(decimal.Zero),
		FeeAmount:       money.FromDecimal(decimal.Zero),
		Currency:        "CNY",
		Status:          constants.PaymentStatusInitiated,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}

	if err := svc.applyProviderPayment(CreatePaymentInput{
		ClientIP: "127.0.0.1",
		Context:  context.Background(),
	}, order, channel, payment); err != nil {
		t.Fatalf("applyProviderPayment redirect failed: %v", err)
	}

	if payment.PayURL == "" {
		t.Fatalf("pay url should not be empty")
	}
	if !strings.HasPrefix(payment.PayURL, "https://gateway.example.com/submit.php?") {
		t.Fatalf("unexpected pay url: %s", payment.PayURL)
	}
	if payment.QRCode != "" {
		t.Fatalf("qr code should stay empty in redirect mode")
	}
	if payment.ProviderPayload == nil {
		t.Fatalf("provider payload should be recorded")
	}
}

func TestValidateChannelRejectsInvalidEpayInteractionMode(t *testing.T) {
	svc, _ := setupPaymentServiceWalletTest(t)
	channel := &paymentdomain.PaymentChannel{
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionPage,
		ConfigJSON: jsonmap.JSON{
			"gateway_url":  "https://gateway.example.com",
			"epay_version": "v1",
			"merchant_id":  "1001",
			"merchant_key": "key-001",
			"notify_url":   "https://api.example.com/api/v1/payments/callback",
			"return_url":   "https://shop.example.com/pay",
		},
	}
	if err := svc.ValidateChannel(channel); err == nil {
		t.Fatalf("ValidateChannel should reject invalid epay interaction mode")
	}
}

func TestValidateChannelRejectsBepusdtCashierQR(t *testing.T) {
	svc, _ := setupPaymentServiceWalletTest(t)
	channel := &paymentdomain.PaymentChannel{
		ProviderType:    constants.PaymentProviderBepusdt,
		ChannelType:     constants.PaymentProviderBepusdt,
		InteractionMode: constants.PaymentInteractionQR,
		ConfigJSON: jsonmap.JSON{
			"gateway_url": "https://bepusdt.example.com",
			"auth_token":  "token-001",
			"order_mode":  constants.PaymentBepusdtOrderModeCashier,
			"notify_url":  "https://api.example.com/api/v1/payments/callback",
			"return_url":  "https://shop.example.com/pay",
		},
	}
	if err := svc.ValidateChannel(channel); err == nil {
		t.Fatal("ValidateChannel should reject bepusdt cashier + qr")
	}
}

func TestValidateChannelAllowsUnlimitedMaxAmount(t *testing.T) {
	svc, _ := setupPaymentServiceWalletTest(t)
	channel := &paymentdomain.PaymentChannel{
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionRedirect,
		MinAmount:       money.FromDecimal(decimal.RequireFromString("10.00")),
		MaxAmount:       money.FromDecimal(decimal.Zero),
		ConfigJSON: jsonmap.JSON{
			"gateway_url":  "https://gateway.example.com",
			"epay_version": "v1",
			"merchant_id":  "1001",
			"merchant_key": "key-001",
			"notify_url":   "https://api.example.com/api/v1/payments/callback",
			"return_url":   "https://shop.example.com/pay",
		},
	}

	if err := svc.ValidateChannel(channel); err != nil {
		t.Fatalf("ValidateChannel should allow max_amount=0 (unlimited): %v", err)
	}
}

func TestHandleCallbackAcceptsGatewayOrderNoForOrderPayment(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()

	order := &orderdomain.Order{
		OrderNo:                 "DJTESTCALLBACK001",
		UserID:                  1,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          money.FromDecimal(decimal.NewFromInt(88)),
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		TotalAmount:             money.FromDecimal(decimal.NewFromInt(88)),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(decimal.NewFromInt(88)),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	payment := &paymentdomain.Payment{
		OrderID:         order.ID,
		ChannelID:       1,
		ProviderType:    constants.PaymentProviderBepusdt,
		ChannelType:     constants.PaymentChannelTypeUsdtTrc20,
		InteractionMode: constants.PaymentInteractionRedirect,
		Amount:          money.FromDecimal(decimal.NewFromInt(88)),
		FeeRate:         money.FromDecimal(decimal.Zero),
		FeeAmount:       money.FromDecimal(decimal.Zero),
		Currency:        "CNY",
		Status:          constants.PaymentStatusPending,
		GatewayOrderNo:  "DJP501",
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}

	updated, err := svc.HandleCallback(PaymentCallbackInput{
		PaymentID:   payment.ID,
		OrderNo:     payment.GatewayOrderNo,
		ChannelID:   payment.ChannelID,
		Status:      constants.PaymentStatusPending,
		ProviderRef: "TRX-PENDING-1",
		Amount:      payment.Amount,
		Currency:    payment.Currency,
		PaidAt:      ptrTime(time.Now()),
	})
	if err != nil {
		t.Fatalf("HandleCallback should accept gateway order no, got: %v", err)
	}
	if updated == nil || updated.ID != payment.ID {
		t.Fatalf("expected updated payment")
	}
}

func TestHandleCallbackAcceptsGatewayOrderNoForWalletRecharge(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	payment, recharge := createWalletRechargeFixture(t, db, constants.PaymentStatusPending, constants.WalletRechargeStatusPending)

	payment.GatewayOrderNo = "DJP8801"
	if err := db.Save(payment).Error; err != nil {
		t.Fatalf("save payment gateway order no failed: %v", err)
	}

	input := buildWalletRechargeCallbackInput(payment, recharge, constants.PaymentStatusPending, "CALLBACK-PENDING-GATEWAY")
	input.OrderNo = payment.GatewayOrderNo

	updated, err := svc.HandleCallback(input)
	if err != nil {
		t.Fatalf("HandleCallback should accept recharge gateway order no, got: %v", err)
	}
	if updated == nil || updated.ID != payment.ID {
		t.Fatalf("expected updated payment")
	}
}

func TestCalculatePaymentAmountsKeepsChannelFeeOutOfUserPayment(t *testing.T) {
	tests := []struct {
		name        string
		baseAmount  string
		feeRate     string
		fixedFee    string
		customerFee bool
		wantPayment string
		wantFee     string
		wantPolicy  string
	}{
		{
			name:        "percentage and fixed fee",
			baseAmount:  "100.00",
			feeRate:     "2.00",
			fixedFee:    "1.00",
			wantPayment: "100.00",
			wantFee:     "3.00",
			wantPolicy:  constants.PaymentFeePolicyMerchantAbsorbed,
		},
		{
			name:        "rounds payment and fee independently",
			baseAmount:  "12.345",
			feeRate:     "1.50",
			fixedFee:    "0.10",
			wantPayment: "12.35",
			wantFee:     "0.29",
			wantPolicy:  constants.PaymentFeePolicyMerchantAbsorbed,
		},
		{
			name:        "customer surcharge compatibility mode",
			baseAmount:  "100.00",
			feeRate:     "2.00",
			fixedFee:    "1.00",
			customerFee: true,
			wantPayment: "103.00",
			wantFee:     "3.00",
			wantPolicy:  constants.PaymentFeePolicyCustomerSurcharge,
		},
		{
			name:        "zero fee",
			baseAmount:  "88.00",
			feeRate:     "0",
			fixedFee:    "0",
			wantPayment: "88.00",
			wantFee:     "0.00",
			wantPolicy:  constants.PaymentFeePolicyNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paymentAmount, feeAmount, feePolicy := calculatePaymentAmounts(
				decimal.RequireFromString(tt.baseAmount),
				decimal.RequireFromString(tt.feeRate),
				decimal.RequireFromString(tt.fixedFee),
				tt.customerFee,
			)
			if got := paymentAmount.StringFixed(2); got != tt.wantPayment {
				t.Fatalf("payment amount want %s got %s", tt.wantPayment, got)
			}
			if got := feeAmount.StringFixed(2); got != tt.wantFee {
				t.Fatalf("fee amount want %s got %s", tt.wantFee, got)
			}
			if feePolicy != tt.wantPolicy {
				t.Fatalf("fee policy want %s got %s", tt.wantPolicy, feePolicy)
			}
		})
	}
}

func TestCreateOrderPaymentSendsBaseAmountToGatewayAndStoresMerchantFee(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()
	channel := &paymentdomain.PaymentChannel{
		Name:            "Merchant Fee Gateway",
		ProviderType:    constants.PaymentProviderOfficial,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionQR,
		FeeRate:         money.FromDecimal(decimal.RequireFromString("2.00")),
		FixedFee:        money.FromDecimal(decimal.RequireFromString("1.00")),
		ConfigJSON:      jsonmap.JSON{},
		IsActive:        true,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create payment channel failed: %v", err)
	}
	order := &orderdomain.Order{
		OrderNo:                 "DJ-MERCHANT-FEE-ORDER",
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          money.FromDecimal(decimal.NewFromInt(100)),
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		TotalAmount:             money.FromDecimal(decimal.NewFromInt(100)),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(decimal.NewFromInt(100)),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}

	var gatewayAmount money.Amount
	registerTestGateway(t, svc, channel.ProviderType, channel.ChannelType, emptyProviderRefProvider{
		onCreate: func(input paymentcontract.GatewayCreateInput) {
			gatewayAmount = input.Amount
		},
	})

	result, err := svc.CreatePayment(CreatePaymentInput{
		OrderID:   order.ID,
		ChannelID: channel.ID,
		Context:   context.Background(),
	})
	if err != nil {
		t.Fatalf("create payment failed: %v", err)
	}
	if result.Payment == nil {
		t.Fatal("expected payment result")
	}
	if got := gatewayAmount.StringFixed(2); got != "100.00" {
		t.Fatalf("gateway amount want 100.00 got %s", got)
	}
	if got := result.Payment.Amount.StringFixed(2); got != "100.00" {
		t.Fatalf("payment amount want 100.00 got %s", got)
	}
	if got := result.Payment.FeeAmount.StringFixed(2); got != "3.00" {
		t.Fatalf("merchant fee want 3.00 got %s", got)
	}
	if result.Payment.FeePolicy != constants.PaymentFeePolicyMerchantAbsorbed {
		t.Fatalf("fee policy want %s got %s", constants.PaymentFeePolicyMerchantAbsorbed, result.Payment.FeePolicy)
	}
}

func TestCreateWalletRechargeSendsRechargeAmountToGatewayAndStoresMerchantFee(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()
	user := &userdomain.User{
		Email:        "merchant-fee-recharge@example.com",
		PasswordHash: "hash",
		Status:       constants.UserStatusActive,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := db.Create(user).Error; err != nil {
		t.Fatalf("create user failed: %v", err)
	}
	channel := &paymentdomain.PaymentChannel{
		Name:            "Merchant Fee Recharge Gateway",
		ProviderType:    constants.PaymentProviderOfficial,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionQR,
		FeeRate:         money.FromDecimal(decimal.RequireFromString("2.00")),
		FixedFee:        money.FromDecimal(decimal.RequireFromString("1.00")),
		ConfigJSON:      jsonmap.JSON{},
		IsActive:        true,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create payment channel failed: %v", err)
	}

	var gatewayAmount money.Amount
	registerTestGateway(t, svc, channel.ProviderType, channel.ChannelType, emptyProviderRefProvider{
		onCreate: func(input paymentcontract.GatewayCreateInput) {
			gatewayAmount = input.Amount
		},
	})

	result, err := svc.CreateWalletRechargePayment(CreateWalletRechargePaymentInput{
		UserID:    user.ID,
		ChannelID: channel.ID,
		Amount:    money.FromDecimal(decimal.NewFromInt(100)),
		Currency:  "CNY",
		Context:   context.Background(),
	})
	if err != nil {
		t.Fatalf("create wallet recharge failed: %v", err)
	}
	if got := gatewayAmount.StringFixed(2); got != "100.00" {
		t.Fatalf("gateway amount want 100.00 got %s", got)
	}
	if got := result.Payment.Amount.StringFixed(2); got != "100.00" {
		t.Fatalf("payment amount want 100.00 got %s", got)
	}
	if got := result.Payment.FeeAmount.StringFixed(2); got != "3.00" {
		t.Fatalf("merchant fee want 3.00 got %s", got)
	}
	if result.Payment.FeePolicy != constants.PaymentFeePolicyMerchantAbsorbed {
		t.Fatalf("fee policy want %s got %s", constants.PaymentFeePolicyMerchantAbsorbed, result.Payment.FeePolicy)
	}
	if got := result.Recharge.Amount.StringFixed(2); got != "100.00" {
		t.Fatalf("recharge amount want 100.00 got %s", got)
	}
	if got := result.Recharge.PayableAmount.StringFixed(2); got != "100.00" {
		t.Fatalf("recharge payable amount want 100.00 got %s", got)
	}
}

func createFeePolicyOrderFixture(t *testing.T, db *gorm.DB, channelName, orderNo string) (*paymentdomain.PaymentChannel, *orderdomain.Order) {
	t.Helper()
	now := time.Now()
	channel := &paymentdomain.PaymentChannel{
		Name: channelName, ProviderType: constants.PaymentProviderOfficial,
		ChannelType: constants.PaymentChannelTypeWechat, InteractionMode: constants.PaymentInteractionQR,
		FeeRate: money.FromDecimal(decimal.RequireFromString("2.00")), FixedFee: money.FromDecimal(decimal.RequireFromString("1.00")),
		ConfigJSON: jsonmap.JSON{}, IsActive: true, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create payment channel failed: %v", err)
	}
	order := &orderdomain.Order{
		OrderNo: orderNo, Status: constants.OrderStatusPendingPayment, Currency: "CNY",
		OriginalAmount: money.FromDecimal(decimal.NewFromInt(100)), TotalAmount: money.FromDecimal(decimal.NewFromInt(100)),
		DiscountAmount: money.FromDecimal(decimal.Zero), PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		WalletPaidAmount: money.FromDecimal(decimal.Zero), OnlinePaidAmount: money.FromDecimal(decimal.NewFromInt(100)),
		RefundedAmount: money.FromDecimal(decimal.Zero), CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}
	return channel, order
}

func TestCreateOrderPaymentSnapshotsCustomerSurchargeCompatibilityMode(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	if _, err := svc.settingService.Update(constants.SettingKeyPaymentConfig, map[string]interface{}{
		constants.SettingFieldCustomerFeeEnabled: true,
	}); err != nil {
		t.Fatalf("enable customer fee compatibility mode: %v", err)
	}
	channel, order := createFeePolicyOrderFixture(t, db, "Customer Fee Gateway", "DJ-CUSTOMER-FEE")

	var gatewayAmount money.Amount
	registerTestGateway(t, svc, channel.ProviderType, channel.ChannelType, emptyProviderRefProvider{onCreate: func(input paymentcontract.GatewayCreateInput) {
		gatewayAmount = input.Amount
	}})
	result, err := svc.CreatePayment(CreatePaymentInput{OrderID: order.ID, ChannelID: channel.ID, Context: context.Background()})
	if err != nil {
		t.Fatalf("create customer fee payment failed: %v", err)
	}
	if got := gatewayAmount.StringFixed(2); got != "103.00" {
		t.Fatalf("gateway amount want 103.00 got %s", got)
	}
	if result.Payment.FeePolicy != constants.PaymentFeePolicyCustomerSurcharge {
		t.Fatalf("fee policy want %s got %s", constants.PaymentFeePolicyCustomerSurcharge, result.Payment.FeePolicy)
	}
}

func TestCreateOrderPaymentSupersedesLegacyFeeLinkByDefault(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	channel, order := createFeePolicyOrderFixture(t, db, "Legacy Replacement Gateway", "DJ-LEGACY-REPLACE")
	now := time.Now()
	legacy := &paymentdomain.Payment{
		OrderID: order.ID, ChannelID: channel.ID, ProviderType: channel.ProviderType,
		ChannelType: channel.ChannelType, InteractionMode: channel.InteractionMode,
		Amount: money.FromDecimal(decimal.NewFromInt(103)), FeeRate: channel.FeeRate, FixedFee: channel.FixedFee,
		FeeAmount: money.FromDecimal(decimal.NewFromInt(3)), FeePolicy: constants.PaymentFeePolicyLegacyCustomerSurcharge,
		Currency: "CNY", Status: constants.PaymentStatusPending, QRCode: "legacy-fee-link", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(legacy).Error; err != nil {
		t.Fatalf("create legacy payment failed: %v", err)
	}
	registerTestGateway(t, svc, channel.ProviderType, channel.ChannelType, emptyProviderRefProvider{})

	result, err := svc.CreatePayment(CreatePaymentInput{OrderID: order.ID, ChannelID: channel.ID, Context: context.Background()})
	if err != nil {
		t.Fatalf("replace legacy payment failed: %v", err)
	}
	if result.Payment.ID == legacy.ID {
		t.Fatal("legacy fee payment should be replaced")
	}
	if result.Payment.FeePolicy != constants.PaymentFeePolicyMerchantAbsorbed || result.Payment.Amount.StringFixed(2) != "100.00" {
		t.Fatalf("unexpected replacement payment: %+v", result.Payment)
	}
	var storedLegacy paymentdomain.Payment
	if err := db.First(&storedLegacy, legacy.ID).Error; err != nil {
		t.Fatalf("reload legacy payment failed: %v", err)
	}
	if storedLegacy.Status != constants.PaymentStatusExpired || storedLegacy.SupersededAt == nil || storedLegacy.SupersededByPaymentID == nil || *storedLegacy.SupersededByPaymentID != result.Payment.ID {
		t.Fatalf("legacy payment was not superseded correctly: %+v", storedLegacy)
	}
}

func TestCreateOrderPaymentKeepsLegacyFeeLinkWhenReplacementGatewayFails(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	channel, order := createFeePolicyOrderFixture(t, db, "Failed Legacy Replacement Gateway", "DJ-LEGACY-REPLACE-FAIL")
	now := time.Now()
	legacy := &paymentdomain.Payment{
		OrderID: order.ID, ChannelID: channel.ID, ProviderType: channel.ProviderType,
		ChannelType: channel.ChannelType, InteractionMode: channel.InteractionMode,
		Amount: money.FromDecimal(decimal.NewFromInt(103)), FeeRate: channel.FeeRate, FixedFee: channel.FixedFee,
		FeeAmount: money.FromDecimal(decimal.NewFromInt(3)), FeePolicy: constants.PaymentFeePolicyLegacyCustomerSurcharge,
		Currency: "CNY", Status: constants.PaymentStatusPending, QRCode: "legacy-fee-link", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(legacy).Error; err != nil {
		t.Fatalf("create legacy payment failed: %v", err)
	}
	registerTestGateway(t, svc, channel.ProviderType, channel.ChannelType, emptyProviderRefProvider{createErr: errors.New("gateway unavailable")})

	if _, err := svc.CreatePayment(CreatePaymentInput{OrderID: order.ID, ChannelID: channel.ID, Context: context.Background()}); err == nil {
		t.Fatal("expected replacement gateway failure")
	}
	var storedLegacy paymentdomain.Payment
	if err := db.First(&storedLegacy, legacy.ID).Error; err != nil {
		t.Fatalf("reload legacy payment failed: %v", err)
	}
	if storedLegacy.Status != constants.PaymentStatusPending || storedLegacy.SupersededAt != nil || storedLegacy.SupersededByPaymentID != nil {
		t.Fatalf("failed replacement must leave legacy payment usable: %+v", storedLegacy)
	}
}

func TestCreateOrderPaymentCanReuseLegacyFeeLinkUntilExpiry(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	if _, err := svc.settingService.Update(constants.SettingKeyPaymentConfig, map[string]interface{}{
		constants.SettingFieldReuseLegacyOrderFeePayment: true,
	}); err != nil {
		t.Fatalf("enable legacy payment reuse: %v", err)
	}
	channel, order := createFeePolicyOrderFixture(t, db, "Legacy Reuse Gateway", "DJ-LEGACY-REUSE")
	now := time.Now()
	legacy := &paymentdomain.Payment{
		OrderID: order.ID, ChannelID: channel.ID, ProviderType: channel.ProviderType,
		ChannelType: channel.ChannelType, InteractionMode: channel.InteractionMode,
		Amount: money.FromDecimal(decimal.NewFromInt(103)), FeeRate: channel.FeeRate, FixedFee: channel.FixedFee,
		FeeAmount: money.FromDecimal(decimal.NewFromInt(3)), FeePolicy: constants.PaymentFeePolicyLegacyCustomerSurcharge,
		Currency: "CNY", Status: constants.PaymentStatusPending, QRCode: "legacy-fee-link", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(legacy).Error; err != nil {
		t.Fatalf("create legacy payment failed: %v", err)
	}

	result, err := svc.CreatePayment(CreatePaymentInput{OrderID: order.ID, ChannelID: channel.ID, Context: context.Background()})
	if err != nil {
		t.Fatalf("reuse legacy payment failed: %v", err)
	}
	if result.Payment.ID != legacy.ID || result.Payment.FeePolicy != constants.PaymentFeePolicyLegacyCustomerSurcharge {
		t.Fatalf("legacy payment was not reused: %+v", result.Payment)
	}
}

func TestSupersededPaymentLateSuccessIsRecordedWithoutDuplicateFulfillment(t *testing.T) {
	svc, db := setupPaymentServiceWalletTest(t)
	channel, order := createFeePolicyOrderFixture(t, db, "Late Callback Gateway", "DJ-LATE-CALLBACK")
	now := time.Now()
	replacement := &paymentdomain.Payment{
		OrderID: order.ID, ChannelID: channel.ID, ProviderType: channel.ProviderType, ChannelType: channel.ChannelType,
		InteractionMode: channel.InteractionMode, Amount: money.FromDecimal(decimal.NewFromInt(100)),
		FeeAmount: money.FromDecimal(decimal.NewFromInt(3)), FeePolicy: constants.PaymentFeePolicyMerchantAbsorbed,
		Currency: "CNY", Status: constants.PaymentStatusPending, QRCode: "replacement-link", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(replacement).Error; err != nil {
		t.Fatalf("create replacement payment failed: %v", err)
	}
	supersededAt := now.Add(-time.Minute)
	superseded := &paymentdomain.Payment{
		OrderID: order.ID, ChannelID: channel.ID, ProviderType: channel.ProviderType, ChannelType: channel.ChannelType,
		InteractionMode: channel.InteractionMode, Amount: money.FromDecimal(decimal.NewFromInt(103)),
		FeeAmount: money.FromDecimal(decimal.NewFromInt(3)), FeePolicy: constants.PaymentFeePolicyLegacyCustomerSurcharge,
		Currency: "CNY", Status: constants.PaymentStatusExpired, QRCode: "legacy-link", ExpiredAt: &supersededAt,
		SupersededAt: &supersededAt, SupersededByPaymentID: &replacement.ID, CreatedAt: now.Add(-time.Hour), UpdatedAt: supersededAt,
	}
	if err := db.Create(superseded).Error; err != nil {
		t.Fatalf("create superseded payment failed: %v", err)
	}

	oldSuccess, err := svc.HandleCallback(PaymentCallbackInput{
		PaymentID: superseded.ID, OrderNo: order.OrderNo, ChannelID: channel.ID,
		Status: constants.PaymentStatusSuccess, Amount: superseded.Amount, Currency: "CNY", ProviderRef: "late-old-success",
	})
	if err != nil {
		t.Fatalf("handle superseded success failed: %v", err)
	}
	if oldSuccess.ExceptionCode != constants.PaymentExceptionSupersededSucceeded {
		t.Fatalf("superseded success exception = %q", oldSuccess.ExceptionCode)
	}
	var storedOrder orderdomain.Order
	if err := db.First(&storedOrder, order.ID).Error; err != nil {
		t.Fatalf("reload paid order failed: %v", err)
	}
	if storedOrder.Status != constants.OrderStatusPaid || storedOrder.PaidAt == nil {
		t.Fatalf("superseded payment did not fulfill pending order: %+v", storedOrder)
	}
	var expiredReplacement paymentdomain.Payment
	if err := db.First(&expiredReplacement, replacement.ID).Error; err != nil {
		t.Fatalf("reload replacement payment failed: %v", err)
	}
	if expiredReplacement.Status != constants.PaymentStatusExpired {
		t.Fatalf("replacement link should expire after old success: %+v", expiredReplacement)
	}

	duplicate, err := svc.HandleCallback(PaymentCallbackInput{
		PaymentID: replacement.ID, OrderNo: order.OrderNo, ChannelID: channel.ID,
		Status: constants.PaymentStatusSuccess, Amount: replacement.Amount, Currency: "CNY", ProviderRef: "late-replacement-success",
	})
	if err != nil {
		t.Fatalf("handle duplicate success failed: %v", err)
	}
	if duplicate.Status != constants.PaymentStatusSuccess || duplicate.ExceptionCode != constants.PaymentExceptionDuplicateSucceeded {
		t.Fatalf("duplicate payment was not flagged: %+v", duplicate)
	}
}

// scriptedGateway 第 N 次网关调用执行 steps[N]，用来在旧请求等待网关期间插入并发操作。
type scriptedGateway struct {
	steps []func(paymentcontract.GatewayCreateInput) error
	calls *int
}

func (g scriptedGateway) Type() string                              { return "scripted" }
func (g scriptedGateway) ValidateConfig(jsonmap.JSON, string) error { return nil }
func (g scriptedGateway) CreatePayment(_ context.Context, _ jsonmap.JSON, input paymentcontract.GatewayCreateInput) (*paymentcontract.GatewayCreateResult, error) {
	n := *g.calls
	*g.calls++
	if n < len(g.steps) && g.steps[n] != nil {
		if err := g.steps[n](input); err != nil {
			return nil, err
		}
	}
	return &paymentcontract.GatewayCreateResult{QRCodeURL: "weixin://wxpay/bizpayurl?pr=scripted"}, nil
}

var errScriptedGatewayDown = errors.New("gateway 502")

func setupCreateRaceFixture(t *testing.T, balance int64, steps ...func(paymentcontract.GatewayCreateInput) error) (*PaymentService, *gorm.DB, *orderdomain.Order, *paymentdomain.PaymentChannel) {
	t.Helper()
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()
	user := &userdomain.User{Email: "race@example.com", PasswordHash: "hash", Status: constants.UserStatusActive, CreatedAt: now, UpdatedAt: now}
	if err := db.Create(user).Error; err != nil {
		t.Fatalf("create user failed: %v", err)
	}
	if err := db.Create(&walletdomain.Account{UserID: user.ID, Balance: money.FromDecimal(decimal.NewFromInt(balance)), CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("create wallet account failed: %v", err)
	}
	channel, order := createFeePolicyOrderFixture(t, db, "Race Gateway", "DJ-CREATE-RACE")
	if err := db.Model(order).Updates(map[string]interface{}{
		"user_id": user.ID, "total_amount": "50.00", "original_amount": "50.00", "online_paid_amount": "50.00",
	}).Error; err != nil {
		t.Fatalf("update order failed: %v", err)
	}
	if err := db.Model(channel).Updates(map[string]interface{}{"fee_rate": "0", "fixed_fee": "0"}).Error; err != nil {
		t.Fatalf("update channel failed: %v", err)
	}
	calls := 0
	registerTestGateway(t, svc, channel.ProviderType, channel.ChannelType, scriptedGateway{steps: steps, calls: &calls})
	return svc, db, order, channel
}

func payByWalletDuringGateway(t *testing.T, svc *PaymentService, orderID uint) {
	t.Helper()
	result, err := svc.CreatePayment(CreatePaymentInput{OrderID: orderID, UseBalance: true, Context: context.Background()})
	if err != nil || !result.OrderPaid {
		t.Fatalf("concurrent wallet payment failed: result=%+v err=%v", result, err)
	}
}

func loadRaceState(t *testing.T, db *gorm.DB, orderID uint) (orderdomain.Order, walletdomain.Account, []paymentdomain.Payment, int64) {
	t.Helper()
	var order orderdomain.Order
	if err := db.First(&order, orderID).Error; err != nil {
		t.Fatalf("reload order failed: %v", err)
	}
	var account walletdomain.Account
	if err := db.Where("user_id = ?", order.UserID).First(&account).Error; err != nil {
		t.Fatalf("reload account failed: %v", err)
	}
	var payments []paymentdomain.Payment
	if err := db.Where("order_id = ?", orderID).Order("id asc").Find(&payments).Error; err != nil {
		t.Fatalf("reload payments failed: %v", err)
	}
	var refunds int64
	if err := db.Model(&walletdomain.Transaction{}).Where("type = ?", constants.WalletTxnTypeOrderRefund).Count(&refunds).Error; err != nil {
		t.Fatalf("count refunds failed: %v", err)
	}
	return order, account, payments, refunds
}

func assertSupersededBy(t *testing.T, p paymentdomain.Payment, replacementID uint) {
	t.Helper()
	if p.Status != constants.PaymentStatusExpired || p.SupersededByPaymentID == nil || *p.SupersededByPaymentID != replacementID {
		t.Fatalf("payment %d want expired superseded by %d, got status=%s superseded_by=%v", p.ID, replacementID, p.Status, p.SupersededByPaymentID)
	}
}

func TestCreatePaymentGatewayFailureAfterWalletPayKeepsWalletDebit(t *testing.T) {
	var svc *PaymentService
	var orderID uint
	svc, db, order, channel := setupCreateRaceFixture(t, 100, func(paymentcontract.GatewayCreateInput) error {
		payByWalletDuringGateway(t, svc, orderID)
		return errScriptedGatewayDown
	})
	orderID = order.ID

	assertReportedOrderPaid(t, svc, order.ID, channel.ID)

	stored, account, payments, refunds := loadRaceState(t, db, order.ID)
	if got := account.Balance.StringFixed(2); got != "50.00" {
		t.Fatalf("wallet balance want 50.00 got %s", got)
	}
	if refunds != 0 {
		t.Fatalf("stale gateway failure must not refund wallet, got %d refunds", refunds)
	}
	if stored.Status != constants.OrderStatusPaid || stored.WalletPaidAmount.StringFixed(2) != "50.00" || stored.OnlinePaidAmount.StringFixed(2) != "0.00" {
		t.Fatalf("order allocation changed: status=%s wallet=%s online=%s", stored.Status, stored.WalletPaidAmount.String(), stored.OnlinePaidAmount.String())
	}
	if len(payments) != 2 {
		t.Fatalf("want 2 payments got %d", len(payments))
	}
	assertSupersededBy(t, payments[0], payments[1].ID)
}

func TestCreatePaymentLateGatewaySuccessAfterWalletPayStaysSuperseded(t *testing.T) {
	var svc *PaymentService
	var orderID uint
	svc, db, order, channel := setupCreateRaceFixture(t, 100, func(paymentcontract.GatewayCreateInput) error {
		payByWalletDuringGateway(t, svc, orderID)
		return nil
	})
	orderID = order.ID

	assertReportedOrderPaid(t, svc, order.ID, channel.ID)

	_, account, payments, _ := loadRaceState(t, db, order.ID)
	if got := account.Balance.StringFixed(2); got != "50.00" {
		t.Fatalf("wallet balance want 50.00 got %s", got)
	}
	assertSupersededBy(t, payments[0], payments[1].ID)
}

func TestCreatePaymentStaleFailureKeepsNewerMixedPaymentWallet(t *testing.T) {
	var svc *PaymentService
	var orderID, channelID uint
	svc, db, order, channel := setupCreateRaceFixture(t, 30, func(paymentcontract.GatewayCreateInput) error {
		if _, err := svc.CreatePayment(CreatePaymentInput{OrderID: orderID, ChannelID: channelID, UseBalance: true, Context: context.Background()}); err != nil {
			t.Fatalf("newer mixed payment failed: %v", err)
		}
		return errScriptedGatewayDown
	})
	orderID, channelID = order.ID, channel.ID

	if _, err := svc.CreatePayment(CreatePaymentInput{OrderID: order.ID, ChannelID: channel.ID, Context: context.Background()}); !errors.Is(err, orderapp.ErrOrderStatusInvalid) {
		t.Fatalf("taken-over attempt want ErrOrderStatusInvalid got %v", err)
	}

	stored, account, payments, refunds := loadRaceState(t, db, order.ID)
	if got := account.Balance.StringFixed(2); got != "0.00" || refunds != 0 {
		t.Fatalf("newer attempt's wallet debit was released: balance=%s refunds=%d", got, refunds)
	}
	if stored.WalletPaidAmount.StringFixed(2) != "30.00" || stored.OnlinePaidAmount.StringFixed(2) != "20.00" {
		t.Fatalf("order allocation changed: wallet=%s online=%s", stored.WalletPaidAmount.String(), stored.OnlinePaidAmount.String())
	}
	assertSupersededBy(t, payments[0], payments[1].ID)
	if payments[1].Status != constants.PaymentStatusPending || payments[1].Amount.StringFixed(2) != "20.00" {
		t.Fatalf("newer attempt want pending 20.00 got %s %s", payments[1].Status, payments[1].Amount.String())
	}
}

func TestCreatePaymentLateSuccessDoesNotSupersedeNewerAttempt(t *testing.T) {
	var db *gorm.DB
	var newer paymentdomain.Payment
	svc, db, order, channel := setupCreateRaceFixture(t, 30, func(input paymentcontract.GatewayCreateInput) error {
		// 模拟一条仍在等待网关的更新尝试。
		if err := db.First(&newer, input.PaymentID).Error; err != nil {
			t.Fatalf("load attempt failed: %v", err)
		}
		newer.ID, newer.GatewayOrderNo, newer.Status = 0, "", constants.PaymentStatusInitiated
		if err := db.Create(&newer).Error; err != nil {
			t.Fatalf("create newer attempt failed: %v", err)
		}
		return nil
	})

	if _, err := svc.CreatePayment(CreatePaymentInput{OrderID: order.ID, ChannelID: channel.ID, Context: context.Background()}); !errors.Is(err, orderapp.ErrOrderStatusInvalid) {
		t.Fatalf("older attempt must not hand out its link after a newer attempt, got %v", err)
	}

	_, _, payments, _ := loadRaceState(t, db, order.ID)
	assertSupersededBy(t, payments[0], newer.ID)
	if payments[1].Status != constants.PaymentStatusInitiated {
		t.Fatalf("newer attempt want untouched initiated got %s", payments[1].Status)
	}
}

func TestStalePaymentFailedCallbackKeepsNewerAttemptWallet(t *testing.T) {
	var svc *PaymentService
	var db *gorm.DB
	var oldPaymentID uint
	svc, db, order, channel := setupCreateRaceFixture(t, 30, nil, func(paymentcontract.GatewayCreateInput) error {
		// 新的混合支付还在等网关时，网关推来旧链接的失败通知。
		var old paymentdomain.Payment
		if err := db.First(&old, oldPaymentID).Error; err != nil {
			t.Fatalf("load old payment failed: %v", err)
		}
		if _, err := svc.HandleCallback(PaymentCallbackInput{
			PaymentID: old.ID, OrderNo: old.GatewayOrderNo, ChannelID: old.ChannelID,
			Status: constants.PaymentStatusFailed, Amount: old.Amount, Currency: old.Currency,
		}); err != nil {
			t.Fatalf("old payment failed callback: %v", err)
		}
		return nil
	})
	first, err := svc.CreatePayment(CreatePaymentInput{OrderID: order.ID, ChannelID: channel.ID, Context: context.Background()})
	if err != nil {
		t.Fatalf("create old online payment failed: %v", err)
	}
	oldPaymentID = first.Payment.ID
	second := *channel
	second.ID, second.Name = 0, "Race Gateway 2"
	if err := db.Create(&second).Error; err != nil {
		t.Fatalf("create second channel failed: %v", err)
	}

	if _, err := svc.CreatePayment(CreatePaymentInput{OrderID: order.ID, ChannelID: second.ID, UseBalance: true, Context: context.Background()}); err != nil {
		t.Fatalf("newer mixed payment failed: %v", err)
	}

	stored, account, _, refunds := loadRaceState(t, db, order.ID)
	if got := account.Balance.StringFixed(2); got != "0.00" || refunds != 0 {
		t.Fatalf("stale failed callback released newer attempt's wallet: balance=%s refunds=%d", got, refunds)
	}
	if stored.WalletPaidAmount.StringFixed(2) != "30.00" {
		t.Fatalf("order wallet allocation want 30.00 got %s", stored.WalletPaidAmount.String())
	}
}

func assertReportedOrderPaid(t *testing.T, svc *PaymentService, orderID, channelID uint) {
	t.Helper()
	result, err := svc.CreatePayment(CreatePaymentInput{OrderID: orderID, ChannelID: channelID, Context: context.Background()})
	if err != nil || result == nil || !result.OrderPaid || result.Payment != nil {
		t.Fatalf("taken-over attempt on a paid order want order_paid without link, got result=%+v err=%v", result, err)
	}
}

func TestCreateWalletRechargeGatewayFailureAfterEarlyCallbackKeepsSuccess(t *testing.T) {
	var svc *PaymentService
	var db *gorm.DB
	svc, db, _, channel := setupCreateRaceFixture(t, 0, func(input paymentcontract.GatewayCreateInput) error {
		var payment paymentdomain.Payment
		if err := db.First(&payment, input.PaymentID).Error; err != nil {
			t.Fatalf("early callback cannot locate payment: %v", err)
		}
		if payment.GatewayOrderNo == "" || payment.GatewayOrderNo != input.OrderNo {
			t.Fatalf("gateway order no must be persisted before the gateway request, db=%q sent=%q", payment.GatewayOrderNo, input.OrderNo)
		}
		var recharge walletdomain.RechargeOrder
		if err := db.Where("payment_id = ?", payment.ID).First(&recharge).Error; err != nil {
			t.Fatalf("load recharge failed: %v", err)
		}
		if _, err := svc.HandleCallback(buildWalletRechargeCallbackInput(&payment, &recharge, constants.PaymentStatusSuccess, "EARLY-1")); err != nil {
			t.Fatalf("early callback failed: %v", err)
		}
		return errScriptedGatewayDown
	})
	var user userdomain.User
	if err := db.Where("email = ?", "race@example.com").First(&user).Error; err != nil {
		t.Fatalf("load user failed: %v", err)
	}

	if _, err := svc.CreateWalletRechargePayment(CreateWalletRechargePaymentInput{
		UserID: user.ID, ChannelID: channel.ID, Amount: money.FromDecimal(decimal.NewFromInt(100)), Currency: "CNY", Context: context.Background(),
	}); err == nil {
		t.Fatal("expected gateway failure")
	}

	var payment paymentdomain.Payment
	if err := db.Where("channel_id = ? AND order_id = 0", channel.ID).First(&payment).Error; err != nil {
		t.Fatalf("reload payment failed: %v", err)
	}
	var recharge walletdomain.RechargeOrder
	if err := db.Where("payment_id = ?", payment.ID).First(&recharge).Error; err != nil {
		t.Fatalf("reload recharge failed: %v", err)
	}
	if payment.Status != constants.PaymentStatusSuccess || recharge.Status != constants.WalletRechargeStatusSuccess {
		t.Fatalf("credited recharge was overwritten: payment=%s recharge=%s", payment.Status, recharge.Status)
	}
}

type forceNewGateway struct {
	calls int
}

func (g *forceNewGateway) Type() string {
	return constants.PaymentProviderOfficial + ":" + constants.PaymentChannelTypeWechat
}

func (g *forceNewGateway) ValidateConfig(jsonmap.JSON, string) error {
	return nil
}

func (g *forceNewGateway) CreatePayment(_ context.Context, _ jsonmap.JSON, _ paymentcontract.GatewayCreateInput) (*paymentcontract.GatewayCreateResult, error) {
	g.calls++
	return &paymentcontract.GatewayCreateResult{
		QRCodeURL: "weixin://wxpay/bizpayurl?pr=force-new",
		Payload:   jsonmap.JSON{"force_new_attempt": g.calls},
	}, nil
}

func TestCreatePaymentForceNewCreatesNewAttempt(t *testing.T) {
	t.Run("false reuses existing pending payment", func(t *testing.T) {
		svc, db := setupPaymentServiceWalletTest(t)
		channel, order := createFeePolicyOrderFixture(t, db, "Force New Reuse Gateway", "DJ-FORCE-NEW-REUSE")
		now := time.Now()
		expiresAt := now.Add(15 * time.Minute)
		old := &paymentdomain.Payment{
			OrderID: order.ID, ChannelID: channel.ID,
			ProviderType: channel.ProviderType, ChannelType: channel.ChannelType, InteractionMode: channel.InteractionMode,
			Amount: money.FromDecimal(decimal.NewFromInt(100)), FeeRate: channel.FeeRate, FixedFee: channel.FixedFee,
			FeeAmount: money.FromDecimal(decimal.NewFromInt(3)), FeePolicy: constants.PaymentFeePolicyMerchantAbsorbed,
			Currency: "CNY", Status: constants.PaymentStatusPending, QRCode: "force-new-old-qr",
			ProviderPayload: jsonmap.JSON{"force_new_attempt": "old"},
			ExpiredAt:       &expiresAt, CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute),
		}
		if err := db.Create(old).Error; err != nil {
			t.Fatalf("create old payment failed: %v", err)
		}
		gateway := &forceNewGateway{}
		registerTestGateway(t, svc, channel.ProviderType, channel.ChannelType, gateway)

		result, err := svc.CreatePayment(CreatePaymentInput{
			OrderID: order.ID, ChannelID: channel.ID, Context: context.Background(),
		})
		if err != nil {
			t.Fatalf("reuse pending payment failed: %v", err)
		}
		if result.Payment == nil || result.Payment.ID != old.ID {
			t.Fatalf("reused payment ID = %v, want %d", result.Payment, old.ID)
		}
		if got := result.Payment.ProviderPayload["force_new_attempt"]; got != "old" {
			t.Fatalf("reused payload = %#v, want old payload", result.Payment.ProviderPayload)
		}
		if gateway.calls != 0 {
			t.Fatalf("gateway calls = %d, want 0", gateway.calls)
		}

		var stored paymentdomain.Payment
		if err := db.First(&stored, old.ID).Error; err != nil {
			t.Fatalf("reload reused payment failed: %v", err)
		}
		if stored.Status != constants.PaymentStatusPending || stored.SupersededAt != nil || stored.SupersededByPaymentID != nil {
			t.Fatalf("reused payment was changed: status=%s superseded_at=%v superseded_by=%v",
				stored.Status, stored.SupersededAt, stored.SupersededByPaymentID)
		}
	})

	t.Run("true creates and supersedes a new payment attempt", func(t *testing.T) {
		svc, db := setupPaymentServiceWalletTest(t)
		channel, order := createFeePolicyOrderFixture(t, db, "Force New Create Gateway", "DJ-FORCE-NEW-CREATE")
		now := time.Now()
		expiresAt := now.Add(15 * time.Minute)
		oldCreatedAt := now.Add(-time.Minute)
		old := &paymentdomain.Payment{
			OrderID: order.ID, ChannelID: channel.ID,
			ProviderType: channel.ProviderType, ChannelType: channel.ChannelType, InteractionMode: channel.InteractionMode,
			Amount: money.FromDecimal(decimal.NewFromInt(100)), FeeRate: channel.FeeRate, FixedFee: channel.FixedFee,
			FeeAmount: money.FromDecimal(decimal.NewFromInt(3)), FeePolicy: constants.PaymentFeePolicyMerchantAbsorbed,
			Currency: "CNY", Status: constants.PaymentStatusPending, QRCode: "force-new-old-qr",
			ProviderPayload: jsonmap.JSON{"force_new_attempt": "old"},
			ExpiredAt:       &expiresAt, CreatedAt: oldCreatedAt, UpdatedAt: oldCreatedAt,
		}
		if err := db.Create(old).Error; err != nil {
			t.Fatalf("create old payment failed: %v", err)
		}
		gateway := &forceNewGateway{}
		registerTestGateway(t, svc, channel.ProviderType, channel.ChannelType, gateway)

		result, err := svc.CreatePayment(CreatePaymentInput{
			OrderID: order.ID, ChannelID: channel.ID, ForceNew: true, Context: context.Background(),
		})
		if err != nil {
			t.Fatalf("force new payment failed: %v", err)
		}
		if result.Payment == nil {
			t.Fatal("expected new payment result")
		}
		if result.Payment.ID == old.ID {
			t.Fatalf("ForceNew reused old payment ID %d", old.ID)
		}
		if !result.Payment.CreatedAt.After(oldCreatedAt) {
			t.Fatalf("new CreatedAt = %s, want after %s", result.Payment.CreatedAt, oldCreatedAt)
		}
		if got := result.Payment.ProviderPayload["force_new_attempt"]; got != 1 {
			t.Fatalf("new provider payload = %#v, want regenerated attempt marker 1", result.Payment.ProviderPayload)
		}
		if gateway.calls != 1 {
			t.Fatalf("gateway calls = %d, want 1", gateway.calls)
		}

		var storedOld paymentdomain.Payment
		if err := db.First(&storedOld, old.ID).Error; err != nil {
			t.Fatalf("reload old payment failed: %v", err)
		}
		if storedOld.Status != constants.PaymentStatusExpired {
			t.Fatalf("old status = %s, want expired", storedOld.Status)
		}
		if storedOld.SupersededAt == nil {
			t.Fatal("old payment SupersededAt is nil")
		}
		if storedOld.SupersededByPaymentID == nil || *storedOld.SupersededByPaymentID != result.Payment.ID {
			t.Fatalf("old superseded_by = %v, want new ID %d", storedOld.SupersededByPaymentID, result.Payment.ID)
		}
	})

	for _, tc := range []struct {
		name      string
		orderNo   string
		status    string
		expired   bool
		wantError error
	}{
		{name: "expired order", orderNo: "DJ-FORCE-NEW-EXPIRED", status: constants.OrderStatusPendingPayment, expired: true, wantError: orderapp.ErrOrderStatusInvalid},
		{name: "canceled order", orderNo: "DJ-FORCE-NEW-CANCELED", status: constants.OrderStatusCanceled, wantError: orderapp.ErrOrderStatusInvalid},
		{name: "paid order", orderNo: "DJ-FORCE-NEW-PAID", status: constants.OrderStatusPaid, wantError: orderapp.ErrOrderStatusInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := setupPaymentServiceWalletTest(t)
			channel, order := createFeePolicyOrderFixture(t, db, "Force New Invalid Gateway "+tc.name, tc.orderNo)
			updates := map[string]interface{}{"status": tc.status}
			if tc.expired {
				expiredAt := time.Now().Add(-time.Minute)
				updates["expires_at"] = expiredAt
			}
			if err := db.Model(order).Updates(updates).Error; err != nil {
				t.Fatalf("update order status failed: %v", err)
			}
			old := &paymentdomain.Payment{
				OrderID: order.ID, ChannelID: channel.ID,
				ProviderType: channel.ProviderType, ChannelType: channel.ChannelType, InteractionMode: channel.InteractionMode,
				Amount: money.FromDecimal(decimal.NewFromInt(100)), Currency: "CNY",
				Status: constants.PaymentStatusPending, QRCode: "force-new-invalid-old-qr",
				CreatedAt: time.Now().Add(-time.Minute), UpdatedAt: time.Now().Add(-time.Minute),
			}
			if err := db.Create(old).Error; err != nil {
				t.Fatalf("create old payment failed: %v", err)
			}
			registerTestGateway(t, svc, channel.ProviderType, channel.ChannelType, &forceNewGateway{})

			_, err := svc.CreatePayment(CreatePaymentInput{
				OrderID: order.ID, ChannelID: channel.ID, ForceNew: true, Context: context.Background(),
			})
			if !errors.Is(err, tc.wantError) {
				t.Fatalf("error = %v, want %v", err, tc.wantError)
			}

			var count int64
			if err := db.Model(&paymentdomain.Payment{}).Where("order_id = ?", order.ID).Count(&count).Error; err != nil {
				t.Fatalf("count payments failed: %v", err)
			}
			if count != 1 {
				t.Fatalf("payment count = %d, want 1", count)
			}
		})
	}
}

type createPaymentCoverageFixture struct {
	svc     *PaymentService
	db      *gorm.DB
	user    *userdomain.User
	order   *orderdomain.Order
	channel *paymentdomain.PaymentChannel
}

func newPaymentCoverageOrder(userID uint, orderNo string, total int64) *orderdomain.Order {
	now := time.Now()
	amount := money.FromDecimal(decimal.NewFromInt(total))
	return &orderdomain.Order{
		OrderNo:                 orderNo,
		UserID:                  userID,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          amount,
		TotalAmount:             amount,
		DiscountAmount:          money.FromDecimal(decimal.Zero),
		PromotionDiscountAmount: money.FromDecimal(decimal.Zero),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        amount,
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		ExpiresAt:               func() *time.Time { expires := now.Add(15 * time.Minute); return &expires }(),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
}

func newCreatePaymentCoverageFixture(t *testing.T) *createPaymentCoverageFixture {
	t.Helper()
	svc, db := setupPaymentServiceWalletTest(t)
	now := time.Now()
	user := &userdomain.User{
		Email:        "coverage-member@example.com",
		PasswordHash: "hash",
		Status:       constants.UserStatusActive,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := db.Create(user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	order := newPaymentCoverageOrder(user.ID, "COVERAGE-ORDER-1", 100)
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order: %v", err)
	}
	channel := &paymentdomain.PaymentChannel{
		Name:            "Coverage Gateway",
		ProviderType:    constants.PaymentProviderOfficial,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionQR,
		IsActive:        true,
		ConfigJSON:      jsonmap.JSON{},
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel: %v", err)
	}
	return &createPaymentCoverageFixture{svc: svc, db: db, user: user, order: order, channel: channel}
}

func createCoverageWalletAccount(t *testing.T, db *gorm.DB, userID uint, balance int64) {
	t.Helper()
	now := time.Now()
	if err := db.Create(&walletdomain.Account{
		UserID:    userID,
		Balance:   money.FromDecimal(decimal.NewFromInt(balance)),
		CreatedAt: now,
		UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create wallet account: %v", err)
	}
}

func createCoverageOrderItem(t *testing.T, db *gorm.DB, orderID, productID uint) {
	t.Helper()
	amount := money.FromDecimal(decimal.NewFromInt(100))
	item := &orderdomain.OrderItem{
		OrderID:            orderID,
		ProductID:          productID,
		TitleJSON:          jsonmap.JSON{"zh-CN": "覆盖测试商品"},
		OriginalUnitPrice:  amount,
		UnitPrice:          amount,
		OriginalTotalPrice: amount,
		TotalPrice:         amount,
		Quantity:           1,
		FulfillmentType:    constants.FulfillmentTypeManual,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}
	if err := db.Create(item).Error; err != nil {
		t.Fatalf("create order item: %v", err)
	}
}

func execCoverageSQL(t *testing.T, db *gorm.DB, sql string) {
	t.Helper()
	if err := db.Exec(sql).Error; err != nil {
		t.Fatalf("execute coverage SQL %q: %v", sql, err)
	}
}

func assertCoverageWalletReleaseRollback(
	t *testing.T,
	db *gorm.DB,
	userID, orderID uint,
	wantWalletPaid, wantOnlinePaid, wantBalance string,
) {
	t.Helper()

	var order orderdomain.Order
	if err := db.First(&order, orderID).Error; err != nil {
		t.Fatalf("reload order after failed release: %v", err)
	}
	if got := order.WalletPaidAmount.StringFixed(2); got != wantWalletPaid {
		t.Fatalf("wallet_paid_amount = %s, want %s", got, wantWalletPaid)
	}
	if got := order.OnlinePaidAmount.StringFixed(2); got != wantOnlinePaid {
		t.Fatalf("online_paid_amount = %s, want %s", got, wantOnlinePaid)
	}

	var account walletdomain.Account
	if err := db.Where("user_id = ?", userID).First(&account).Error; err != nil {
		t.Fatalf("reload wallet account after failed release: %v", err)
	}
	if got := account.Balance.StringFixed(2); got != wantBalance {
		t.Fatalf("wallet balance = %s, want %s", got, wantBalance)
	}

	var refundCount int64
	if err := db.Model(&walletdomain.Transaction{}).
		Where("user_id = ? AND order_id = ? AND type = ?",
			userID, orderID, constants.WalletTxnTypeOrderRefund).
		Count(&refundCount).Error; err != nil {
		t.Fatalf("count refund transactions after failed release: %v", err)
	}
	if refundCount != 0 {
		t.Fatalf("refund transaction count = %d, want 0", refundCount)
	}
}

func TestCreatePaymentValidationAndPersistenceErrorBranches(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(t *testing.T, f *createPaymentCoverageFixture)
		input       func(input *CreatePaymentInput, f *createPaymentCoverageFixture)
		wantErr     error
		wantErrText string
		wantAnyErr  bool
		assertAfter func(t *testing.T, f *createPaymentCoverageFixture, result *CreatePaymentResult)
	}{
		{
			name: "zero order id",
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.OrderID = 0
			},
			wantErr: ErrPaymentInvalid,
		},
		{
			name: "wallet only rejects online channel",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				if _, err := f.svc.settingService.Update(
					constants.SettingKeyWalletConfig,
					jsonmap.JSON{constants.SettingFieldWalletOnlyPayment: true},
				); err != nil {
					t.Fatalf("enable wallet-only: %v", err)
				}
			},
			wantErr: walletcontract.ErrOnlyPaymentRequired,
		},
		{
			name: "partial wallet leaves online amount without channel",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				createCoverageWalletAccount(t, f.db, f.user.ID, 40)
				if _, err := f.svc.settingService.Update(
					constants.SettingKeyWalletConfig,
					jsonmap.JSON{constants.SettingFieldWalletOnlyPayment: true},
				); err != nil {
					t.Fatalf("enable wallet-only: %v", err)
				}
			},
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.ChannelID = 0
			},
			wantErr: walletcontract.ErrOnlyPaymentRequired,
			assertAfter: func(t *testing.T, f *createPaymentCoverageFixture, _ *CreatePaymentResult) {
				if got := walletBalance(t, f.db, f.user.ID); got != "40.00" {
					t.Fatalf("rolled-back wallet balance = %s, want 40.00", got)
				}
				var order orderdomain.Order
				if err := f.db.First(&order, f.order.ID).Error; err != nil {
					t.Fatalf("reload order: %v", err)
				}
				if order.WalletPaidAmount.StringFixed(2) != "0.00" {
					t.Fatalf("rolled-back wallet paid amount = %s, want 0.00", order.WalletPaidAmount.StringFixed(2))
				}
			},
		},
		{
			name: "guest cannot use wallet balance",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.order.UserID = 0
				if err := f.db.Save(f.order).Error; err != nil {
					t.Fatalf("make order guest: %v", err)
				}
			},
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.UseBalance = true
			},
			wantErr: walletcontract.ErrNotSupportedForGuest,
		},
		{
			name: "order lookup database failure",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				sqlDB, err := f.db.DB()
				if err != nil {
					t.Fatalf("get sql db: %v", err)
				}
				sqlDB.SetMaxOpenConns(1)
				t.Cleanup(func() { _ = sqlDB.Close() })
				if err := sqlDB.Close(); err != nil {
					t.Fatalf("close db: %v", err)
				}
			},
			wantErrText: "sql: database is closed",
		},
		{
			name: "missing order",
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.OrderID = 999999
			},
			wantErr: orderapp.ErrOrderNotFound,
		},
		{
			name: "child order cannot be paid directly",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				parentID := f.order.ID
				child := newPaymentCoverageOrder(f.user.ID, "COVERAGE-CHILD-1", 100)
				child.ParentID = &parentID
				if err := f.db.Create(child).Error; err != nil {
					t.Fatalf("create child order: %v", err)
				}
				f.order = child
			},
			wantErr: ErrPaymentInvalid,
		},
		{
			name: "gpt recharge biz type rejected",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.order.BizType = "gpt_recharge"
				if err := f.db.Save(f.order).Error; err != nil {
					t.Fatalf("set biz type: %v", err)
				}
			},
			wantErr: ErrPaymentInvalid,
		},
		{
			name: "non pending status rejected",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.order.Status = constants.OrderStatusPaid
				if err := f.db.Save(f.order).Error; err != nil {
					t.Fatalf("set status: %v", err)
				}
			},
			wantErr: orderapp.ErrOrderStatusInvalid,
		},
		{
			name: "expired order rejected",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				expired := time.Now().Add(-time.Minute)
				f.order.ExpiresAt = &expired
				if err := f.db.Save(f.order).Error; err != nil {
					t.Fatalf("set expiry: %v", err)
				}
			},
			wantErr: orderapp.ErrOrderStatusInvalid,
		},
		{
			name: "channel lookup failure",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				if err := f.db.Migrator().DropTable(&paymentdomain.PaymentChannel{}); err != nil {
					t.Fatalf("drop channels: %v", err)
				}
			},
			wantAnyErr: true,
		},
		{
			name: "channel not found",
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.ChannelID = 999999
			},
			wantErr: ErrPaymentChannelNotFound,
		},
		{
			name: "inactive channel",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.channel.IsActive = false
				if err := f.db.Save(f.channel).Error; err != nil {
					t.Fatalf("deactivate channel: %v", err)
				}
			},
			wantErr: ErrPaymentChannelInactive,
		},
		{
			name: "negative fee rate rejected",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.channel.FeeRate = money.FromDecimal(decimal.NewFromInt(-1))
				if err := f.db.Save(f.channel).Error; err != nil {
					t.Fatalf("set negative fee: %v", err)
				}
			},
			wantErr: ErrPaymentChannelConfigInvalid,
		},
		{
			name: "fee rate above one hundred rejected",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.channel.FeeRate = money.FromDecimal(decimal.NewFromInt(101))
				if err := f.db.Save(f.channel).Error; err != nil {
					t.Fatalf("set excessive fee: %v", err)
				}
			},
			wantErr: ErrPaymentChannelConfigInvalid,
		},
		{
			name: "member level eligibility rejected",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				levelID := uint(3)
				f.order.MemberLevelID = &levelID
				f.channel.PaymentRoles = jsonslice.Strings{constants.PaymentRoleMember}
				f.channel.MemberLevels = jsonslice.Uints{2}
				if err := f.db.Save(f.order).Error; err != nil {
					t.Fatalf("update order level: %v", err)
				}
				if err := f.db.Save(f.channel).Error; err != nil {
					t.Fatalf("update channel rules: %v", err)
				}
			},
			wantErr: ErrPaymentChannelNotAllowedForProduct,
		},
		{
			name: "product payment whitelist rejected",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				now := time.Now()
				product := &productdomain.Product{
					Slug:              "coverage-whitelist-product",
					TitleJSON:         jsonmap.JSON{"zh-CN": "白名单商品"},
					PriceAmount:       money.FromDecimal(decimal.NewFromInt(100)),
					FulfillmentType:   constants.FulfillmentTypeManual,
					IsActive:          true,
					PaymentChannelIDs: productdomain.EncodePaymentChannelIDs([]uint{999}),
					CreatedAt:         now,
					UpdatedAt:         now,
				}
				if err := f.db.Create(product).Error; err != nil {
					t.Fatalf("create product: %v", err)
				}
				createCoverageOrderItem(t, f.db, f.order.ID, product.ID)
			},
			wantErr: ErrPaymentChannelNotAllowedForProduct,
		},
		{
			name: "currency mismatch rejected",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.order.Currency = "USD"
				if err := f.db.Save(f.order).Error; err != nil {
					t.Fatalf("set order currency: %v", err)
				}
			},
			wantErr: ErrPaymentCurrencyMismatch,
		},
		{
			name: "online amount below channel minimum",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.channel.MinAmount = money.FromDecimal(decimal.NewFromInt(1000))
				if err := f.db.Save(f.channel).Error; err != nil {
					t.Fatalf("set channel minimum: %v", err)
				}
			},
			wantErr: ErrPaymentAmountTooSmall,
		},
		{
			name: "missing channel after wallet release",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.order.WalletPaidAmount = money.FromDecimal(decimal.NewFromInt(40))
				f.order.OnlinePaidAmount = money.FromDecimal(decimal.NewFromInt(60))
				if err := f.db.Save(f.order).Error; err != nil {
					t.Fatalf("set allocated wallet amount: %v", err)
				}
				createCoverageWalletAccount(t, f.db, f.user.ID, 100)
			},
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.ChannelID = 0
			},
			wantErr: ErrPaymentInvalid,
			assertAfter: func(t *testing.T, f *createPaymentCoverageFixture, _ *CreatePaymentResult) {
				assertCoverageWalletReleaseRollback(
					t, f.db, f.user.ID, f.order.ID, "40.00", "60.00", "100.00",
				)
			},
		},
		{
			name: "pending payment lookup error",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				if err := f.db.Migrator().DropTable(&paymentdomain.Payment{}); err != nil {
					t.Fatalf("drop payments: %v", err)
				}
			},
			wantErr: ErrPaymentCreateFailed,
		},
		{
			name: "supersede pending payment error",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				now := time.Now()
				expiresAt := now.Add(time.Minute)
				old := &paymentdomain.Payment{
					OrderID: f.order.ID, ChannelID: f.channel.ID,
					ProviderType: f.channel.ProviderType, ChannelType: f.channel.ChannelType,
					InteractionMode: f.channel.InteractionMode,
					Amount:          money.FromDecimal(decimal.NewFromInt(100)), Currency: "CNY",
					Status: constants.PaymentStatusPending, QRCode: "coverage-old-qr",
					ExpiredAt: &expiresAt, CreatedAt: now, UpdatedAt: now,
				}
				if err := f.db.Create(old).Error; err != nil {
					t.Fatalf("create latest payment: %v", err)
				}
				previous := *old
				previous.ID = 0
				previous.QRCode = "coverage-previous-qr"
				previous.CreatedAt = now.Add(-time.Minute)
				previous.UpdatedAt = now.Add(-time.Minute)
				if err := f.db.Create(&previous).Error; err != nil {
					t.Fatalf("create previous payment: %v", err)
				}
				execCoverageSQL(t, f.db, `
					CREATE TRIGGER fail_payment_supersede
					BEFORE UPDATE ON payments
					BEGIN
						SELECT RAISE(ABORT, 'coverage supersede failure');
					END;
				`)
			},
			wantErr: ErrPaymentCreateFailed,
		},
		{
			name: "new payment create error",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				if err := f.db.Migrator().DropTable(&paymentdomain.Payment{}); err != nil {
					t.Fatalf("drop payments: %v", err)
				}
			},
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.ForceNew = true
			},
			wantErr: ErrPaymentCreateFailed,
		},
		{
			name: "online order update error",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				execCoverageSQL(t, f.db, `
					CREATE TRIGGER fail_online_order_update
					BEFORE UPDATE ON orders
					BEGIN
						SELECT RAISE(ABORT, 'coverage order update failure');
					END;
				`)
			},
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.ForceNew = true
			},
			wantErr: orderapp.ErrOrderUpdateFailed,
		},
		{
			name: "wallet balance release error before online payment",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				f.order.WalletPaidAmount = money.FromDecimal(decimal.NewFromInt(40))
				f.order.OnlinePaidAmount = money.FromDecimal(decimal.NewFromInt(60))
				if err := f.db.Save(f.order).Error; err != nil {
					t.Fatalf("set allocated wallet amount: %v", err)
				}
				createCoverageWalletAccount(t, f.db, f.user.ID, 100)
				execCoverageSQL(t, f.db, `
					CREATE TRIGGER fail_initial_wallet_release
					BEFORE UPDATE ON orders
					WHEN NEW.wallet_paid_amount = 0 AND OLD.wallet_paid_amount > 0
					BEGIN
						SELECT RAISE(ABORT, 'coverage initial wallet release failed');
					END;
				`)
			},
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.UseBalance = false
			},
			wantErr: orderapp.ErrOrderUpdateFailed,
			assertAfter: func(t *testing.T, f *createPaymentCoverageFixture, _ *CreatePaymentResult) {
				assertCoverageWalletReleaseRollback(
					t, f.db, f.user.ID, f.order.ID, "40.00", "60.00", "100.00",
				)
			},
		},
		{
			name: "wallet full payment create error",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				createCoverageWalletAccount(t, f.db, f.user.ID, 100)
				if err := f.db.Migrator().DropTable(&paymentdomain.Payment{}); err != nil {
					t.Fatalf("drop payments: %v", err)
				}
			},
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.UseBalance = true
				input.ForceNew = true
			},
			wantErr: ErrPaymentCreateFailed,
		},
		{
			name: "wallet full payment supersede error",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				createCoverageWalletAccount(t, f.db, f.user.ID, 100)
				now := time.Now()
				expiresAt := now.Add(time.Minute)
				old := &paymentdomain.Payment{
					OrderID: f.order.ID, ChannelID: f.channel.ID,
					ProviderType: f.channel.ProviderType, ChannelType: f.channel.ChannelType,
					InteractionMode: f.channel.InteractionMode,
					Amount:          money.FromDecimal(decimal.NewFromInt(100)), Currency: "CNY",
					Status: constants.PaymentStatusPending, QRCode: "coverage-wallet-old-qr",
					ExpiredAt: &expiresAt, CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute),
				}
				if err := f.db.Create(old).Error; err != nil {
					t.Fatalf("create old payment: %v", err)
				}
				execCoverageSQL(t, f.db, `
					CREATE TRIGGER fail_wallet_supersede
					BEFORE UPDATE ON payments
					WHEN NEW.status = 'expired'
					BEGIN
						SELECT RAISE(ABORT, 'coverage wallet supersede failed');
					END;
				`)
			},
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.UseBalance = true
				input.ForceNew = true
			},
			wantErr: ErrPaymentCreateFailed,
		},
		{
			name: "wallet paid order marking error",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				createCoverageWalletAccount(t, f.db, f.user.ID, 100)
				execCoverageSQL(t, f.db, `
					CREATE TRIGGER fail_wallet_order_paid_update
					BEFORE UPDATE ON orders
					WHEN NEW.paid_at IS NOT NULL
					BEGIN
						SELECT RAISE(ABORT, 'coverage paid order update failure');
					END;
				`)
			},
			input: func(input *CreatePaymentInput, _ *createPaymentCoverageFixture) {
				input.UseBalance = true
			},
			wantErr: orderapp.ErrOrderUpdateFailed,
		},
		{
			name: "parent child items are collected before payment creation",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				child := newPaymentCoverageOrder(f.user.ID, "COVERAGE-CHILD-ITEMS", 100)
				child.ParentID = &f.order.ID
				if err := f.db.Create(child).Error; err != nil {
					t.Fatalf("create child order: %v", err)
				}
				product := &productdomain.Product{
					Slug:              "coverage-child-product",
					TitleJSON:         jsonmap.JSON{"zh-CN": "子单商品"},
					PriceAmount:       money.FromDecimal(decimal.NewFromInt(100)),
					FulfillmentType:   constants.FulfillmentTypeManual,
					IsActive:          true,
					PaymentChannelIDs: productdomain.EncodePaymentChannelIDs([]uint{999}),
					CreatedAt:         time.Now(),
					UpdatedAt:         time.Now(),
				}
				if err := f.db.Create(product).Error; err != nil {
					t.Fatalf("create product: %v", err)
				}
				createCoverageOrderItem(t, f.db, child.ID, product.ID)
			},
			wantErr: ErrPaymentChannelNotAllowedForProduct,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCreatePaymentCoverageFixture(t)
			if tt.setup != nil {
				tt.setup(t, f)
			}
			input := CreatePaymentInput{
				OrderID:   f.order.ID,
				ChannelID: f.channel.ID,
				Context:   context.Background(),
			}
			if tt.input != nil {
				tt.input(&input, f)
			}

			result, err := f.svc.CreatePayment(input)
			if tt.wantAnyErr && err == nil {
				t.Fatalf("expected error, got result=%+v", result)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErrText != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErrText)) {
				t.Fatalf("error = %v, want message containing %q", err, tt.wantErrText)
			}
			if err != nil {
				if result != nil {
					t.Fatalf("error result = %+v, want nil", result)
				}
			}
			if tt.assertAfter != nil {
				tt.assertAfter(t, f, result)
			}
		})
	}
}

func TestHasProviderResult(t *testing.T) {
	if hasProviderResult(nil) {
		t.Fatal("nil payment should be false")
	}
	if hasProviderResult(&paymentdomain.Payment{}) {
		t.Fatal("blank provider fields should be false")
	}
	if !hasProviderResult(&paymentdomain.Payment{PayURL: "  https://example.com/pay  "}) {
		t.Fatal("non-blank pay URL should be true")
	}
	if !hasProviderResult(&paymentdomain.Payment{QRCode: "weixin://qr"}) {
		t.Fatal("non-blank QR code should be true")
	}
}

func TestCreatePaymentProviderFailureRollbackBranches(t *testing.T) {
	gatewayErr := errors.New("simulated gateway failure")
	tests := []struct {
		name          string
		setup         func(t *testing.T, f *createPaymentCoverageFixture)
		beforeGateway func(t *testing.T, f *createPaymentCoverageFixture)
		useWallet     bool
		success       bool
		wantErr       error
		assert        func(t *testing.T, f *createPaymentCoverageFixture)
	}{
		{
			name: "order lock failure preserves gateway error",
			beforeGateway: func(t *testing.T, f *createPaymentCoverageFixture) {
				execCoverageSQL(t, f.db, "DROP TABLE orders")
			},
			wantErr: gatewayErr,
		},
		{
			name: "failed payment update failure preserves gateway error",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				execCoverageSQL(t, f.db, `
					CREATE TRIGGER fail_rollback_payment_update
					BEFORE UPDATE ON payments
					WHEN NEW.status = 'failed'
					BEGIN
						SELECT RAISE(ABORT, 'coverage rollback payment update failed');
					END;
				`)
			},
			wantErr: gatewayErr,
		},
		{
			name: "wallet refund failure preserves gateway error and allocation",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				createCoverageWalletAccount(t, f.db, f.user.ID, 40)
				execCoverageSQL(t, f.db, `
					CREATE TRIGGER fail_wallet_release_order_update
					BEFORE UPDATE ON orders
					WHEN NEW.wallet_paid_amount = 0 AND OLD.wallet_paid_amount > 0
					BEGIN
						SELECT RAISE(ABORT, 'coverage wallet release failed');
					END;
				`)
			},
			useWallet: true,
			wantErr:   gatewayErr,
			assert: func(t *testing.T, f *createPaymentCoverageFixture) {
				if got := walletBalance(t, f.db, f.user.ID); got != "0.00" {
					t.Fatalf("wallet balance after failed release = %s, want 0.00", got)
				}
				var order orderdomain.Order
				if err := f.db.First(&order, f.order.ID).Error; err != nil {
					t.Fatalf("reload order: %v", err)
				}
				if order.WalletPaidAmount.StringFixed(2) != "40.00" {
					t.Fatalf("wallet allocation after failed release = %s, want 40.00", order.WalletPaidAmount.StringFixed(2))
				}
			},
		},
		{
			name: "successful provider result with order lock failure returns create failure",
			beforeGateway: func(t *testing.T, f *createPaymentCoverageFixture) {
				execCoverageSQL(t, f.db, "DROP TABLE orders")
			},
			success: true,
			wantErr: ErrPaymentCreateFailed,
		},
		{
			name: "successful provider result fails superseding previous payment",
			setup: func(t *testing.T, f *createPaymentCoverageFixture) {
				now := time.Now()
				expiresAt := now.Add(time.Minute)
				previous := &paymentdomain.Payment{
					OrderID: f.order.ID, ChannelID: f.channel.ID,
					ProviderType: f.channel.ProviderType, ChannelType: f.channel.ChannelType,
					InteractionMode: f.channel.InteractionMode,
					Amount:          money.FromDecimal(decimal.NewFromInt(100)), Currency: "CNY",
					Status: constants.PaymentStatusPending, QRCode: "coverage-previous-qr",
					ExpiredAt: &expiresAt, CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute),
				}
				if err := f.db.Create(previous).Error; err != nil {
					t.Fatalf("create previous payment: %v", err)
				}
				execCoverageSQL(t, f.db, `
					CREATE TRIGGER fail_success_supersede
					BEFORE UPDATE ON payments
					WHEN NEW.status = 'expired'
					BEGIN
						SELECT RAISE(ABORT, 'coverage success supersede failed');
					END;
				`)
			},
			success: true,
			wantErr: ErrPaymentCreateFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCreatePaymentCoverageFixture(t)
			if tt.setup != nil {
				tt.setup(t, f)
			}
			gateway := emptyProviderRefProvider{
				createErr: gatewayErr,
				onCreate: func(paymentcontract.GatewayCreateInput) {
					if tt.beforeGateway != nil {
						tt.beforeGateway(t, f)
					}
				},
			}
			if tt.success {
				gateway.createErr = nil
			}
			registerTestGateway(t, f.svc, f.channel.ProviderType, f.channel.ChannelType, gateway)

			_, err := f.svc.CreatePayment(CreatePaymentInput{
				OrderID: f.order.ID, ChannelID: f.channel.ID, ForceNew: true,
				UseBalance: tt.useWallet, Context: context.Background(),
			})
			if tt.wantErr == gatewayErr {
				if !errors.Is(err, ErrPaymentGatewayRequestFailed) || !strings.Contains(err.Error(), gatewayErr.Error()) {
					t.Fatalf("CreatePayment error = %v, want wrapped gateway error containing %q", err, gatewayErr.Error())
				}
			} else if !errors.Is(err, tt.wantErr) {
				t.Fatalf("CreatePayment error = %v, want %v", err, tt.wantErr)
			}
			if tt.assert != nil {
				tt.assert(t, f)
			}
		})
	}
}

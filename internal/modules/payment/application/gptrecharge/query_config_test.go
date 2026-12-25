package gptrecharge

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/dujiao-next/internal/constants"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/epay"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

const (
	testGatewayURL   = "https://pay.epay-gw.example.net"
	testMerchantKey  = "recharge-merchant-key-001"
	testNotifyURL    = "https://shop.example.com/api/v1/payments/epay/notify?channel=7"
	testReturnURL    = "https://shop.example.com/recharge/return"
	testMerchantID02 = "M1002"
)

// fullGatewayConfig 返回与真实易支付适配器兼容的完整渠道配置（含签名密钥与回调地址）。
func fullGatewayConfig() jsonmap.JSON {
	return jsonmap.JSON{
		"merchant_id":  testRechargeMerchant,
		"epay_version": epay.VersionV1,
		"merchant_key": testMerchantKey,
		"gateway_url":  testGatewayURL,
		"notify_url":   testNotifyURL,
		"return_url":   testReturnURL,
	}
}

// seedGatewayChannel 直接落一条带完整网关配置的易支付支付宝渠道。
func seedGatewayChannel(t *testing.T, db *gorm.DB, config jsonmap.JSON) uint {
	t.Helper()
	channel := &paymentdomain.PaymentChannel{
		Name:            "易支付支付宝",
		ProviderType:    constants.PaymentProviderEpay,
		ChannelType:     constants.PaymentChannelTypeAlipay,
		InteractionMode: constants.PaymentInteractionRedirect,
		ConfigJSON:      config,
		IsActive:        true,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create gateway channel failed: %v", err)
	}
	return channel.ID
}

// seedAttemptWithSnapshot 落一条已发起的充值支付尝试，快照带商户号与版本。
func seedAttemptWithSnapshot(t *testing.T, db *gorm.DB, orderID, channelID uint, gatewayNo, merchantID, version string) uint {
	t.Helper()
	payload := jsonmap.JSON{"biz_type": constants.FulfillmentTypeGPTRecharge}
	if merchantID != "" {
		payload["merchant_id"] = merchantID
	}
	if version != "" {
		payload["epay_version"] = version
	}
	return seedRechargeAttempt(t, db, orderID, channelID, gatewayNo, constants.PaymentStatusInitiated, func(p *paymentdomain.Payment) {
		p.ProviderPayload = payload
	})
}

// recordingVerifier 记录查单入参，用于断言"查单配置来自原渠道"。
type recordingVerifier struct {
	raws     []jsonmap.JSON
	gateways []string
	evidence paymentcontract.EpayEvidence
}

func (r *recordingVerifier) VerifyRecharge(_ jsonmap.JSON, _ map[string][]string) (paymentcontract.EpayEvidence, error) {
	return r.evidence, nil
}

func (r *recordingVerifier) QueryRecharge(_ context.Context, raw jsonmap.JSON, gatewayNo string) (paymentcontract.EpayEvidence, error) {
	copied := make(jsonmap.JSON, len(raw))
	for key, value := range raw {
		copied[key] = value
	}
	r.raws = append(r.raws, copied)
	r.gateways = append(r.gateways, gatewayNo)
	evidence := r.evidence
	evidence.GatewayOrderNo = gatewayNo
	return evidence, nil
}

func paidQueryEvidence(merchantID string) paymentcontract.EpayEvidence {
	return paymentcontract.EpayEvidence{
		MerchantID:  merchantID,
		TradeNo:     "T-Q1",
		PaymentType: constants.PaymentChannelTypeAlipay,
		AmountRaw:   "100.00",
		Currency:    "CNY",
		Source:      paymentcontract.EpayEvidenceSourceQuery,
		ProofKind:   paymentcontract.EpayProofQueryKeyAuthenticated,
		Status:      constants.EpayTradeStatusSuccess,
	}
}

// TestChannelQueryConfigCarriesWholeChannelConfig 守住缺陷 04：主动查单必须拿到原渠道的
// 完整配置（商户号 + 版本 + 商户密钥 + 网关地址 + 回调地址），而不是只拼商户号与版本。
// 同时用真实适配器的配置校验证明：新配置能过校验，旧的拼接式配置过不了。
func TestChannelQueryConfigCarriesWholeChannelConfig(t *testing.T) {
	db := setupRechargePaymentDB(t)
	config := fullGatewayConfig()
	channelID := seedGatewayChannel(t, db, config)
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	attemptID := seedAttemptWithSnapshot(t, db, orderID, channelID, "RGP-Q1", testRechargeMerchant, epay.VersionV1)
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

	attempt, err := svc.paymentStore.GetByID(attemptID)
	if err != nil || attempt == nil {
		t.Fatalf("load attempt failed: %v", err)
	}
	raw, err := svc.channelQueryConfig(attempt)
	if err != nil {
		t.Fatalf("channelQueryConfig failed: %v", err)
	}

	if len(raw) != len(config) {
		t.Fatalf("query config keys=%v, want channel config keys=%v", raw, config)
	}
	for key, want := range config {
		if got, _ := raw[key].(string); got != want {
			t.Fatalf("query config %s=%q, want %q", key, got, want)
		}
	}
	if gatewayURL, _ := raw["gateway_url"].(string); gatewayURL == svc.cfg.MerchantBaseURL {
		t.Fatalf("gateway_url must be the channel gateway, not the recharge merchant base url %q", gatewayURL)
	}

	// 真实适配器的解析与校验：完整配置可过；旧的"只拼商户号/版本/商户地址"过不了。
	cfg, parseErr := epay.ParseConfig(raw)
	if parseErr != nil {
		t.Fatalf("real epay adapter rejects channel config: %v", parseErr)
	}
	if err := epay.ValidateConfig(cfg); err != nil {
		t.Fatalf("real epay adapter config validation failed: %v", err)
	}
	legacyCfg, parseErr := epay.ParseConfig(jsonmap.JSON{
		"merchant_id":  testRechargeMerchant,
		"epay_version": epay.VersionV1,
		"gateway_url":  svc.cfg.MerchantBaseURL,
	})
	if parseErr != nil {
		t.Fatalf("parse legacy config failed: %v", parseErr)
	}
	if err := epay.ValidateConfig(legacyCfg); err == nil {
		t.Fatal("legacy partial config must be rejected by the real adapter")
	}
}

// TestChannelQueryConfigRejectsForeignOrIncompleteChannel 守住缺陷 04 的护栏：
// 快照与渠道商户/版本不一致、渠道类型不符、缺网关地址都必须拒查，不得拿错密钥去问。
func TestChannelQueryConfigRejectsForeignOrIncompleteChannel(t *testing.T) {
	t.Run("snapshot_merchant_mismatch", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedGatewayChannel(t, db, fullGatewayConfig())
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedAttemptWithSnapshot(t, db, orderID, channelID, "RGP-Q2", testMerchantID02, epay.VersionV1)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		attempt, _ := svc.paymentStore.GetByID(attemptID)
		if _, err := svc.channelQueryConfig(attempt); !errors.Is(err, ErrRechargeChannelMismatch) {
			t.Fatalf("err=%v, want ErrRechargeChannelMismatch", err)
		}
	})

	t.Run("snapshot_version_mismatch", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedGatewayChannel(t, db, fullGatewayConfig())
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedAttemptWithSnapshot(t, db, orderID, channelID, "RGP-Q3", testRechargeMerchant, "v2")
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		attempt, _ := svc.paymentStore.GetByID(attemptID)
		if _, err := svc.channelQueryConfig(attempt); !errors.Is(err, ErrRechargeChannelMismatch) {
			t.Fatalf("err=%v, want ErrRechargeChannelMismatch", err)
		}
	})

	t.Run("missing_gateway_url_does_not_fall_back", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		config := fullGatewayConfig()
		delete(config, "gateway_url")
		channelID := seedGatewayChannel(t, db, config)
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedAttemptWithSnapshot(t, db, orderID, channelID, "RGP-Q4", testRechargeMerchant, epay.VersionV1)
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		attempt, _ := svc.paymentStore.GetByID(attemptID)
		if _, err := svc.channelQueryConfig(attempt); !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel（不得回退到充值商户地址）", err)
		}
	})

	t.Run("channel_missing", func(t *testing.T) {
		db := setupRechargePaymentDB(t)
		channelID := seedGatewayChannel(t, db, fullGatewayConfig())
		orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
		attemptID := seedAttemptWithSnapshot(t, db, orderID, channelID, "RGP-Q5", testRechargeMerchant, epay.VersionV1)
		if err := db.Exec("DELETE FROM payment_channels WHERE id = ?", channelID).Error; err != nil {
			t.Fatalf("delete channel failed: %v", err)
		}
		svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

		attempt, _ := svc.paymentStore.GetByID(attemptID)
		if _, err := svc.channelQueryConfig(attempt); !errors.Is(err, ErrRechargeChannel) {
			t.Fatalf("err=%v, want ErrRechargeChannel", err)
		}
	})
}

// TestRecheckRechargePaymentQueriesWithChannelConfig 守住缺陷 04 的主链路：
// 主动查单真的带着渠道完整配置出去，命中后完成归属，且签名密钥不落进尝试快照。
func TestRecheckRechargePaymentQueriesWithChannelConfig(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedGatewayChannel(t, db, fullGatewayConfig())
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	attemptID := seedAttemptWithSnapshot(t, db, orderID, channelID, "RGP-Q6", testRechargeMerchant, epay.VersionV1)
	verifier := &recordingVerifier{evidence: paidQueryEvidence(testRechargeMerchant)}
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)

	if err := svc.RecheckRechargePayment(context.Background(), attemptID); err != nil {
		t.Fatalf("recheck failed: %v", err)
	}
	if len(verifier.raws) != 1 || verifier.gateways[0] != "RGP-Q6" {
		t.Fatalf("queried=%v gateways=%v, want one query for RGP-Q6", verifier.raws, verifier.gateways)
	}
	raw := verifier.raws[0]
	if key, _ := raw["merchant_key"].(string); key != testMerchantKey {
		t.Fatalf("query config merchant_key=%q, want channel key", key)
	}
	if notify, _ := raw["notify_url"].(string); notify != testNotifyURL {
		t.Fatalf("query config notify_url=%q", notify)
	}
	if gatewayURL, _ := raw["gateway_url"].(string); gatewayURL != testGatewayURL {
		t.Fatalf("query config gateway_url=%q, want %q", gatewayURL, testGatewayURL)
	}
	assertPaymentStatus(t, db, attemptID, constants.PaymentStatusSuccess)

	// 密钥只交给支付网关适配器，不得写进支付尝试快照（商户提交按快照构造，快照有密钥就等于外泄）。
	attempt, err := svc.paymentStore.GetByID(attemptID)
	if err != nil || attempt == nil {
		t.Fatalf("reload attempt failed: %v", err)
	}
	for _, key := range []string{"merchant_key", "private_key", "platform_public_key"} {
		if _, ok := attempt.ProviderPayload[key]; ok {
			t.Fatalf("attempt snapshot must not carry %s", key)
		}
	}
}

// TestRecoverOrphanReceiptsQueriesWithChannelConfig 守住缺陷 04 的补偿扫描：
// 孤儿回收同样按原渠道完整配置查单，配置拿不到时跳过而不是用错密钥硬查。
func TestRecoverOrphanReceiptsQueriesWithChannelConfig(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedGatewayChannel(t, db, fullGatewayConfig())
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	payload := jsonmap.JSON{
		"biz_type":     constants.FulfillmentTypeGPTRecharge,
		"merchant_id":  testRechargeMerchant,
		"epay_version": epay.VersionV1,
	}
	gatewayNo := "RGP-Q7"
	now := time.Now().UTC().Truncate(time.Second)
	orphan := &paymentdomain.Payment{
		OrderID:           orderID,
		ChannelID:         channelID,
		ProviderType:      constants.PaymentProviderEpay,
		ChannelType:       constants.PaymentChannelTypeAlipay,
		Amount:            money.FromDecimal(decimal.NewFromInt(100)),
		Currency:          constants.SiteCurrencyDefault,
		Status:            constants.PaymentStatusSuccess,
		GatewayOrderNo:    gatewayNo,
		PaymentAttemptKey: &gatewayNo,
		ProviderPayload:   payload,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := db.Create(orphan).Error; err != nil {
		t.Fatalf("seed orphan payment failed: %v", err)
	}
	verifier := &recordingVerifier{evidence: paidQueryEvidence(testRechargeMerchant)}
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, verifier)

	if err := svc.RecoverOrphanReceipts(context.Background()); err != nil {
		t.Fatalf("recover orphan receipts failed: %v", err)
	}
	if len(verifier.raws) == 0 {
		t.Fatal("orphan recovery must query the gateway")
	}
	raw := verifier.raws[0]
	if key, _ := raw["merchant_key"].(string); key != testMerchantKey {
		t.Fatalf("orphan query merchant_key=%q, want channel key", key)
	}
	if gatewayURL, _ := raw["gateway_url"].(string); gatewayURL != testGatewayURL {
		t.Fatalf("orphan query gateway_url=%q, want %q", gatewayURL, testGatewayURL)
	}
}

// TestChannelQueryConfigBindsOriginalGateway 缺陷 N19：查单必须问"当初下发的那个网关"。
// 同商户同版本但网关地址被改指时，查到的证据不属于本尝试，必须拒查。
func TestChannelQueryConfigBindsOriginalGateway(t *testing.T) {
	db := setupRechargePaymentDB(t)
	channelID := seedGatewayChannel(t, db, fullGatewayConfig())
	orderID := seedRechargeOrder(t, db, rechargeOrderOpts{BizType: constants.FulfillmentTypeGPTRecharge, Version: 0, ExpiresAt: time.Now().Add(time.Hour), ProductID: 1})
	attemptID := seedAttemptWithSnapshot(t, db, orderID, channelID, "RGP-GW", testRechargeMerchant, epay.VersionV1)
	svc := newTestService(db, defaultConfig(channelID), &fakeCreator{}, nil)

	snapshot := func(gatewayURL string) {
		t.Helper()
		payload := jsonmap.JSON{
			"biz_type":     constants.FulfillmentTypeGPTRecharge,
			"merchant_id":  testRechargeMerchant,
			"epay_version": epay.VersionV1,
		}
		if gatewayURL != "" {
			payload["gateway_url"] = gatewayURL
		}
		if err := db.Model(&paymentdomain.Payment{}).Where("id = ?", attemptID).
			Update("provider_payload", payload).Error; err != nil {
			t.Fatalf("update attempt snapshot failed: %v", err)
		}
	}
	query := func() error {
		t.Helper()
		attempt, err := svc.paymentStore.GetByID(attemptID)
		if err != nil || attempt == nil {
			t.Fatalf("load attempt failed: %v", err)
		}
		_, err = svc.channelQueryConfig(attempt)
		return err
	}

	// 快照与当前网关一致：放行。
	snapshot(testGatewayURL)
	if err := query(); err != nil {
		t.Fatalf("same gateway must be queryable: %v", err)
	}

	// 快照指向另一个网关：拒查，不能问到别处的证据。
	snapshot("https://old-gw.example.net")
	if err := query(); !errors.Is(err, ErrRechargeChannelMismatch) {
		t.Fatalf("err=%v, want ErrRechargeChannelMismatch (gateway drifted)", err)
	}

	// 历史尝试没有网关快照：按既有商户 / 版本口径放行（不因缺快照整体拒查）。
	snapshot("")
	if err := query(); err != nil {
		t.Fatalf("legacy attempt without gateway snapshot must stay queryable: %v", err)
	}
}

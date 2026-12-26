package epay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dujiao-next/internal/constants"
)

func TestCreatePaymentV1HandlesDoubleEncodedJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "identity" {
			t.Fatalf("Accept-Encoding = %s, want identity", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("\"{\\\"code\\\":1,\\\"msg\\\":\\\"success\\\",\\\"trade_no\\\":\\\"T20260322001\\\",\\\"payurl\\\":\\\"https://pay.example.com/v1\\\"}\""))
	}))
	defer server.Close()

	cfg := &Config{
		GatewayURL:  server.URL,
		EpayVersion: VersionV1,
		MerchantID:  "1001",
		MerchantKey: "key-001",
		NotifyURL:   "https://api.example.com/api/v1/payments/callback",
		ReturnURL:   "https://shop.example.com/pay",
		SignType:    epaySignTypeMD5,
	}
	cfg.Normalize()

	result, err := CreatePayment(context.Background(), cfg, CreateInput{
		OrderNo:     "DJP-V1-001",
		Amount:      "10.00",
		Subject:     "测试订单",
		ChannelType: constants.PaymentChannelTypeAlipay,
		ClientIP:    "127.0.0.1",
		NotifyURL:   cfg.NotifyURL,
		ReturnURL:   cfg.ReturnURL,
	})
	if err != nil {
		t.Fatalf("CreatePayment v1 failed: %v", err)
	}
	if result.TradeNo != "T20260322001" {
		t.Fatalf("trade no = %s", result.TradeNo)
	}
	if result.PayURL != "https://pay.example.com/v1" {
		t.Fatalf("pay url = %s", result.PayURL)
	}
	if result.Raw == nil || result.Raw["code"] != float64(1) {
		t.Fatalf("raw response should be decoded into object, got %#v", result.Raw)
	}
}

func TestCreatePaymentV2HandlesDoubleEncodedJSON(t *testing.T) {
	privateKeyPEM, publicKeyPEM := generateEpayRSAKeyPair(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "identity" {
			t.Fatalf("Accept-Encoding = %s, want identity", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("\"{\\\"code\\\":0,\\\"msg\\\":\\\"success\\\",\\\"trade_no\\\":\\\"T20260322002\\\",\\\"pay_type\\\":\\\"qrcode\\\",\\\"pay_info\\\":\\\"https://pay.example.com/v2-qr\\\"}\""))
	}))
	defer server.Close()

	cfg := &Config{
		GatewayURL:  server.URL,
		EpayVersion: VersionV2,
		MerchantID:  "1002",
		PrivateKey:  privateKeyPEM,
		PublicKey:   publicKeyPEM,
		NotifyURL:   "https://api.example.com/api/v1/payments/callback",
		ReturnURL:   "https://shop.example.com/pay",
		SignType:    epaySignTypeRSA,
	}
	cfg.Normalize()

	result, err := CreatePayment(context.Background(), cfg, CreateInput{
		OrderNo:     "DJP-V2-001",
		Amount:      "20.00",
		Subject:     "测试订单2",
		ChannelType: constants.PaymentChannelTypeWechat,
		ClientIP:    "127.0.0.1",
		NotifyURL:   cfg.NotifyURL,
		ReturnURL:   cfg.ReturnURL,
	})
	if err != nil {
		t.Fatalf("CreatePayment v2 failed: %v", err)
	}
	if result.TradeNo != "T20260322002" {
		t.Fatalf("trade no = %s", result.TradeNo)
	}
	if result.QRCode != "https://pay.example.com/v2-qr" {
		t.Fatalf("qr code = %s", result.QRCode)
	}
	if result.PayType != constants.EpayPayTypeQRCode {
		t.Fatalf("pay type = %s", result.PayType)
	}
	if result.Raw == nil || result.Raw["code"] != float64(0) {
		t.Fatalf("raw response should be decoded into object, got %#v", result.Raw)
	}
}

// R07 验收（第三轮复核 N19 残留）：网关"明确拒单"与"响应解析不了"必须分开。
// 前者契约可证实未建单（成功解析出失败码、且没有 trade_no），可以结束这次尝试、
// 让买家重新支付；后者结果不明，若当成失败重开就可能在上游多建一单。
func TestCreatePaymentDistinguishesRejectedFromUnparseable(t *testing.T) {
	newServer := func(body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
	}
	v1Cfg := func(server *httptest.Server) *Config {
		cfg := &Config{
			GatewayURL:  server.URL,
			EpayVersion: VersionV1,
			MerchantID:  "1001",
			MerchantKey: "key-001",
			NotifyURL:   "https://api.example.com/api/v1/payments/callback",
			ReturnURL:   "https://shop.example.com/pay",
			SignType:    epaySignTypeMD5,
		}
		cfg.Normalize()
		return cfg
	}
	create := func(cfg *Config) error {
		_, err := CreatePayment(context.Background(), cfg, CreateInput{
			OrderNo:     "DJP-V1-REJ",
			Amount:      "10.00",
			Subject:     "测试订单",
			ChannelType: constants.PaymentChannelTypeAlipay,
			ClientIP:    "127.0.0.1",
			NotifyURL:   cfg.NotifyURL,
			ReturnURL:   cfg.ReturnURL,
		})
		return err
	}

	// ① 明确拒单：失败码 + 无 trade_no。
	rejected := newServer(`{"code":-1,"msg":"商户不可用"}`)
	defer rejected.Close()
	if err := create(v1Cfg(rejected)); !errors.Is(err, ErrGatewayRejected) {
		t.Fatalf("explicit rejection err=%v, want ErrGatewayRejected", err)
	}

	// ② 失败码却回了 trade_no：契约上不该出现，按"结果不明"处理，绝不重开。
	ambiguous := newServer(`{"code":-1,"msg":"order exists","trade_no":"T-2026-01"}`)
	defer ambiguous.Close()
	err := create(v1Cfg(ambiguous))
	if errors.Is(err, ErrGatewayRejected) {
		t.Fatalf("failed code with trade no treated as safe rejection: %v", err)
	}
	if !errors.Is(err, ErrResponseInvalid) {
		t.Fatalf("failed code with trade no err=%v, want ErrResponseInvalid", err)
	}

	// ③ 根本解析不了：结果不明。
	broken := newServer(`<html>502 Bad Gateway</html>`)
	defer broken.Close()
	if err := create(v1Cfg(broken)); !errors.Is(err, ErrResponseInvalid) {
		t.Fatalf("unparseable err=%v, want ErrResponseInvalid", err)
	}
}

// R07（v2 分支）：唯一失败码语义与 v1 不同（成功=0），拒单/不明的划分必须同样成立。
func TestCreatePaymentV2DistinguishesRejectedFromUnparseable(t *testing.T) {
	privateKeyPEM, publicKeyPEM := generateEpayRSAKeyPair(t)
	newServer := func(body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
	}
	v2Cfg := func(server *httptest.Server) *Config {
		cfg := &Config{
			GatewayURL:  server.URL,
			EpayVersion: VersionV2,
			MerchantID:  "1002",
			PrivateKey:  privateKeyPEM,
			PublicKey:   publicKeyPEM,
			NotifyURL:   "https://api.example.com/api/v1/payments/callback",
			ReturnURL:   "https://shop.example.com/pay",
			SignType:    epaySignTypeRSA,
		}
		cfg.Normalize()
		return cfg
	}
	create := func(cfg *Config) error {
		_, err := CreatePayment(context.Background(), cfg, CreateInput{
			OrderNo:     "DJP-V2-REJ",
			Amount:      "20.00",
			Subject:     "测试订单2",
			ChannelType: constants.PaymentChannelTypeWechat,
			ClientIP:    "127.0.0.1",
			NotifyURL:   cfg.NotifyURL,
			ReturnURL:   cfg.ReturnURL,
		})
		return err
	}

	rejected := newServer(`{"code":-1,"msg":"渠道关闭"}`)
	defer rejected.Close()
	if err := create(v2Cfg(rejected)); !errors.Is(err, ErrGatewayRejected) {
		t.Fatalf("v2 explicit rejection err=%v, want ErrGatewayRejected", err)
	}

	ambiguous := newServer(`{"code":-1,"msg":"order exists","trade_no":"T-2026-02"}`)
	defer ambiguous.Close()
	if err := create(v2Cfg(ambiguous)); !errors.Is(err, ErrResponseInvalid) || errors.Is(err, ErrGatewayRejected) {
		t.Fatalf("v2 failed code with trade no err=%v, want ErrResponseInvalid only", err)
	}
}

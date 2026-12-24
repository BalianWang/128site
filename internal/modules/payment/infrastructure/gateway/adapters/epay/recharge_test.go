package epayadapter

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

func TestEpayRechargeEvidence(t *testing.T) {
	a := NewEpayAdapter()
	verifier, ok := a.(paymentcontract.EpayRechargeVerifier)
	if !ok {
		t.Fatalf("epayAdapter must implement paymentcontract.EpayRechargeVerifier")
	}

	merchantPriv, _ := generateAdapterRSAKeyPair(t)
	platformPriv, platformPub := generateAdapterRSAKeyPair(t)

	rawCfg := jsonmap.JSON{
		"gateway_url":         "https://epay.example.com",
		"epay_version":        "v2",
		"merchant_id":         "1001",
		"private_key":         merchantPriv,
		"platform_public_key": platformPub,
		"notify_url":          "https://api.example.com/notify",
		"return_url":          "https://shop.example.com/return",
		"sign_type":           "RSA",
	}

	baseCallback := map[string]string{
		"pid":          "1001",
		"out_trade_no": "G1",
		"trade_no":     "T1",
		"type":         constants.PaymentChannelTypeAlipay,
		"trade_status": constants.EpayTradeStatusSuccess,
		"money":        "100.00",
		"timestamp":    "1721206072",
	}

	signCallback := func(params map[string]string, privPEM string) map[string][]string {
		t.Helper()
		block, _ := pem.Decode([]byte(privPEM))
		parsedPriv, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			t.Fatalf("parse platform private key: %v", err)
		}
		hashed := sha256.Sum256([]byte(buildEpayAdapterSignContent(params)))
		sig, err := rsa.SignPKCS1v15(rand.Reader, parsedPriv, crypto.SHA256, hashed[:])
		if err != nil {
			t.Fatalf("sign callback: %v", err)
		}
		form := make(map[string][]string, len(params)+2)
		for key, value := range params {
			form[key] = []string{value}
		}
		form["sign_type"] = []string{"RSA"}
		form["sign"] = []string{base64.StdEncoding.EncodeToString(sig)}
		return form
	}

	// signedQueryHandler 用平台私钥给响应字段签名，模拟易支付 V2 查单响应。
	signedQueryHandler := func(resp map[string]interface{}) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			block, _ := pem.Decode([]byte(platformPriv))
			parsedPriv, err := x509.ParsePKCS1PrivateKey(block.Bytes)
			if err != nil {
				t.Fatalf("parse platform private key: %v", err)
			}
			payload := make(map[string]string, len(resp))
			for key, value := range resp {
				switch v := value.(type) {
				case string:
					payload[key] = v
				case int:
					payload[key] = strconv.Itoa(v)
				}
			}
			hashed := sha256.Sum256([]byte(buildEpayAdapterSignContent(payload)))
			sig, err := rsa.SignPKCS1v15(rand.Reader, parsedPriv, crypto.SHA256, hashed[:])
			if err != nil {
				t.Fatalf("sign query response: %v", err)
			}
			resp["sign"] = base64.StdEncoding.EncodeToString(sig)
			resp["sign_type"] = "RSA"
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		}
	}

	newQueryServer := func(resp map[string]interface{}) *httptest.Server {
		return httptest.NewTLSServer(signedQueryHandler(resp))
	}

	queryVerifier := func(srv *httptest.Server) paymentcontract.EpayRechargeVerifier {
		return &epayAdapter{httpClient: srv.Client()}
	}

	t.Run("callback success carries signed evidence", func(t *testing.T) {
		form := signCallback(baseCallback, platformPriv)
		ev, err := verifier.VerifyRecharge(rawCfg, form)
		if err != nil {
			t.Fatalf("VerifyRecharge success case failed: %v", err)
		}
		if ev.MerchantID != "1001" || ev.GatewayOrderNo != "G1" || ev.TradeNo != "T1" {
			t.Fatalf("identity fields mismatch: %#v", ev)
		}
		if ev.PaymentType != constants.PaymentChannelTypeAlipay {
			t.Fatalf("PaymentType = %q", ev.PaymentType)
		}
		if ev.AmountRaw != "100.00" {
			t.Fatalf("AmountRaw = %q", ev.AmountRaw)
		}
		if ev.Currency != "CNY" || ev.Source != paymentcontract.EpayEvidenceSourceCallback {
			t.Fatalf("currency/source mismatch: %#v", ev)
		}
		if ev.Status != constants.EpayTradeStatusSuccess {
			t.Fatalf("Status = %q", ev.Status)
		}
	})

	t.Run("callback TRADE_FINISHED accepted", func(t *testing.T) {
		params := cloneStringMap(baseCallback)
		params["trade_status"] = "TRADE_FINISHED"
		form := signCallback(params, platformPriv)
		ev, err := verifier.VerifyRecharge(rawCfg, form)
		if err != nil {
			t.Fatalf("TRADE_FINISHED should be accepted: %v", err)
		}
		if ev.Status != "TRADE_FINISHED" {
			t.Fatalf("Status = %q", ev.Status)
		}
	})

	t.Run("callback amount decimal matrix", func(t *testing.T) {
		cases := []struct {
			money  string
			wantOK bool
		}{
			{"100", true},
			{"100.0", true},
			{"100.00", true},
			{"100.001", false},
			{"99.999", false},
			{"1e2", false},
			{"-100", false},
			{"0", false},
		}
		for _, tc := range cases {
			params := cloneStringMap(baseCallback)
			params["money"] = tc.money
			form := signCallback(params, platformPriv)
			ev, err := verifier.VerifyRecharge(rawCfg, form)
			if tc.wantOK {
				if err != nil {
					t.Fatalf("money %q should be accepted: %v", tc.money, err)
				}
				if ev.AmountRaw != tc.money {
					t.Fatalf("AmountRaw = %q, want %q", ev.AmountRaw, tc.money)
				}
			} else if err == nil {
				t.Fatalf("money %q must be rejected", tc.money)
			}
		}
	})

	t.Run("callback rejects tampered or incomplete evidence", func(t *testing.T) {
		thirdPriv, _ := generateAdapterRSAKeyPair(t)

		rejectCases := []struct {
			name string
			form func() map[string][]string
		}{
			{
				name: "bad signature",
				form: func() map[string][]string {
					return signCallback(baseCallback, thirdPriv)
				},
			},
			{
				name: "duplicate pid",
				form: func() map[string][]string {
					form := signCallback(baseCallback, platformPriv)
					form["pid"] = []string{"1001", "1002"}
					return form
				},
			},
			{
				name: "missing pid",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					delete(params, "pid")
					return signCallback(params, platformPriv)
				},
			},
			{
				name: "missing out_trade_no",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					delete(params, "out_trade_no")
					return signCallback(params, platformPriv)
				},
			},
			{
				name: "missing trade_no",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					delete(params, "trade_no")
					return signCallback(params, platformPriv)
				},
			},
			{
				name: "missing type",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					delete(params, "type")
					return signCallback(params, platformPriv)
				},
			},
			{
				name: "missing trade_status",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					delete(params, "trade_status")
					return signCallback(params, platformPriv)
				},
			},
			{
				name: "non alipay channel",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					params["type"] = "wxpay"
					return signCallback(params, platformPriv)
				},
			},
			{
				name: "waiting buyer pay",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					params["trade_status"] = "WAIT_BUYER_PAY"
					return signCallback(params, platformPriv)
				},
			},
			{
				name: "trade closed",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					params["trade_status"] = "TRADE_CLOSED"
					return signCallback(params, platformPriv)
				},
			},
			{
				name: "merchant pid mismatch",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					params["pid"] = "1002"
					return signCallback(params, platformPriv)
				},
			},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := verifier.VerifyRecharge(rawCfg, tc.form()); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}
	})

	t.Run("v1 callback rejected", func(t *testing.T) {
		v1Cfg := cloneRawCfg(rawCfg)
		v1Cfg["epay_version"] = "v1"
		v1Cfg["merchant_key"] = "k-1"
		form := signCallback(baseCallback, platformPriv)
		if _, err := verifier.VerifyRecharge(v1Cfg, form); !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
			t.Fatalf("v1 callback err = %v, want config invalid", err)
		}
	})

	t.Run("query success carries signed evidence", func(t *testing.T) {
		resp := map[string]interface{}{
			"code":         0,
			"trade_no":     "T1",
			"out_trade_no": "G1",
			"type":         "alipay",
			"status":       1,
			"pid":          1001,
			"money":        "100.00",
			"clientip":     "203.0.113.8",
			"timestamp":    1721206072,
		}
		server := newQueryServer(resp)
		defer server.Close()

		queryCfg := cloneRawCfg(rawCfg)
		queryCfg["gateway_url"] = server.URL

		qv := queryVerifier(server)
		ev, err := qv.QueryRecharge(context.Background(), queryCfg, "G1")
		if err != nil {
			t.Fatalf("QueryRecharge success case failed: %v", err)
		}
		if ev.MerchantID != "1001" || ev.GatewayOrderNo != "G1" || ev.TradeNo != "T1" {
			t.Fatalf("identity fields mismatch: %#v", ev)
		}
		if ev.PaymentType != constants.PaymentChannelTypeAlipay {
			t.Fatalf("PaymentType = %q", ev.PaymentType)
		}
		if ev.AmountRaw != "100.00" {
			t.Fatalf("AmountRaw = %q", ev.AmountRaw)
		}
		if ev.Currency != "CNY" || ev.Source != paymentcontract.EpayEvidenceSourceQuery {
			t.Fatalf("currency/source mismatch: %#v", ev)
		}
		if ev.Status != constants.EpayTradeStatusSuccess {
			t.Fatalf("Status = %q", ev.Status)
		}
	})

	t.Run("query rejects invalid evidence", func(t *testing.T) {
		t.Run("v1 config must not be used", func(t *testing.T) {
			v1Cfg := cloneRawCfg(rawCfg)
			v1Cfg["epay_version"] = "v1"
			v1Cfg["merchant_key"] = "k-1"
			if _, err := verifier.QueryRecharge(context.Background(), v1Cfg, "G1"); !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
				t.Fatalf("v1 fallback err = %v, want config invalid", err)
			}
		})

		t.Run("empty gateway no", func(t *testing.T) {
			if _, err := verifier.QueryRecharge(context.Background(), rawCfg, ""); !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
				t.Fatalf("empty gateway no err = %v, want config invalid", err)
			}
		})

		t.Run("plain http gateway url rejected", func(t *testing.T) {
			for _, u := range []string{"http://127.0.0.1:1234", "http://example.com"} {
				cfg := cloneRawCfg(rawCfg)
				cfg["gateway_url"] = u
				if _, err := verifier.QueryRecharge(context.Background(), cfg, "G1"); !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
					t.Fatalf("url %s err = %v, want config invalid", u, err)
				}
			}
		})

		queryRejectCases := []struct {
			name string
			resp map[string]interface{}
		}{
			{
				name: "unpaid status",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 0, "pid": 1001, "money": "100.00", "timestamp": 1721206072,
				},
			},
			{
				name: "non alipay type",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "T1", "out_trade_no": "G1", "type": "wxpay",
					"status": 1, "pid": 1001, "money": "100.00", "timestamp": 1721206072,
				},
			},
			{
				name: "missing trade no",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "100.00", "timestamp": 1721206072,
				},
			},
			{
				name: "pid mismatch",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1002, "money": "100.00", "timestamp": 1721206072,
				},
			},
			{
				name: "out trade no mismatch",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "T1", "out_trade_no": "G2", "type": "alipay",
					"status": 1, "pid": 1001, "money": "100.00", "timestamp": 1721206072,
				},
			},
			{
				name: "money negative",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "-100", "timestamp": 1721206072,
				},
			},
			{
				name: "money zero",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "0", "timestamp": 1721206072,
				},
			},
			{
				name: "money exponent",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "1e2", "timestamp": 1721206072,
				},
			},
			{
				name: "money over precision",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "99.999", "timestamp": 1721206072,
				},
			},
			{
				name: "bad money 100.001",
				resp: map[string]interface{}{
					"code": 0, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "100.001", "timestamp": 1721206072,
				},
			},
		}
		for _, tc := range queryRejectCases {
			t.Run(tc.name, func(t *testing.T) {
				srv := newQueryServer(tc.resp)
				defer srv.Close()
				cfg := cloneRawCfg(rawCfg)
				cfg["gateway_url"] = srv.URL
				if _, err := queryVerifier(srv).QueryRecharge(context.Background(), cfg, "G1"); err == nil {
					t.Fatalf("%s: expected error", tc.name)
				}
			})
		}
	})
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneRawCfg(in jsonmap.JSON) jsonmap.JSON {
	out := make(jsonmap.JSON, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

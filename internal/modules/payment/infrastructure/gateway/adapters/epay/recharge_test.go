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
	"strings"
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

	v1Cfg := jsonmap.JSON{
		"gateway_url":  "https://epay.example.com",
		"epay_version": "v1",
		"merchant_id":  "1001",
		"merchant_key": "k-1",
		"notify_url":   "https://api.example.com/notify",
		"return_url":   "https://shop.example.com/return",
		"sign_type":    "MD5",
	}
	v2Cfg := jsonmap.JSON{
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

	signV2Callback := func(params map[string]string, privPEM string) map[string][]string {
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

	// v1 查单响应：无 sign，只有 pid+key 鉴权；code=1 表示请求成功。
	v1QueryResp := map[string]interface{}{
		"code":         1,
		"msg":          "success",
		"trade_no":     "T1",
		"out_trade_no": "G1",
		"type":         "alipay",
		"pid":          1001,
		"money":        "100.00",
		"status":       1,
		"buyer":        "openid-1",
	}

	newV1QueryServer := func(resp map[string]interface{}) *httptest.Server {
		return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("v1 query method = %s, want GET", r.Method)
			}
			q := r.URL.Query()
			if q.Get("act") != "order" {
				t.Errorf("act = %q", q.Get("act"))
			}
			if q.Get("out_trade_no") != "G1" {
				t.Errorf("out_trade_no = %q", q.Get("out_trade_no"))
			}
			if _, hasTradeNo := q["trade_no"]; hasTradeNo {
				t.Errorf("recharge query must not rely on trade_no")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		}))
	}

	queryVerifier := func(srv *httptest.Server) paymentcontract.EpayRechargeVerifier {
		return &epayAdapter{httpClient: srv.Client()}
	}

	t.Run("v1 md5 callback success", func(t *testing.T) {
		form := signEpayV1AdapterCallbackForm(baseCallback, "k-1")
		ev, err := verifier.VerifyRecharge(v1Cfg, form)
		if err != nil {
			t.Fatalf("VerifyRecharge v1 success case failed: %v", err)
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
		if ev.ProofKind != paymentcontract.EpayProofCallbackMD5Signed {
			t.Fatalf("ProofKind = %q, want %q", ev.ProofKind, paymentcontract.EpayProofCallbackMD5Signed)
		}
		if ev.Status != constants.EpayTradeStatusSuccess {
			t.Fatalf("Status = %q", ev.Status)
		}
	})

	t.Run("callback missing trade_no accepted", func(t *testing.T) {
		params := cloneStringMap(baseCallback)
		delete(params, "trade_no")
		form := signEpayV1AdapterCallbackForm(params, "k-1")
		ev, err := verifier.VerifyRecharge(v1Cfg, form)
		if err != nil {
			t.Fatalf("missing trade_no must not be rejected at adapter layer: %v", err)
		}
		if ev.TradeNo != "" {
			t.Fatalf("TradeNo = %q, want empty", ev.TradeNo)
		}
		if ev.GatewayOrderNo != "G1" || ev.AmountRaw != "100.00" {
			t.Fatalf("identity/amount mismatch: %#v", ev)
		}
	})

	t.Run("v2 rsa callback reserved path", func(t *testing.T) {
		form := signV2Callback(baseCallback, platformPriv)
		ev, err := verifier.VerifyRecharge(v2Cfg, form)
		if err != nil {
			t.Fatalf("VerifyRecharge v2 reserved path failed: %v", err)
		}
		if ev.ProofKind != paymentcontract.EpayProofCallbackRSASigned {
			t.Fatalf("ProofKind = %q, want %q", ev.ProofKind, paymentcontract.EpayProofCallbackRSASigned)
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
			form := signEpayV1AdapterCallbackForm(params, "k-1")
			ev, err := verifier.VerifyRecharge(v1Cfg, form)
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
		rejectCases := []struct {
			name string
			form func() map[string][]string
		}{
			{
				name: "bad signature",
				form: func() map[string][]string {
					return signEpayV1AdapterCallbackForm(baseCallback, "wrong-key")
				},
			},
			{
				name: "duplicate pid",
				form: func() map[string][]string {
					form := signEpayV1AdapterCallbackForm(baseCallback, "k-1")
					form["pid"] = []string{"1001", "1002"}
					return form
				},
			},
			{
				name: "missing pid",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					delete(params, "pid")
					return signEpayV1AdapterCallbackForm(params, "k-1")
				},
			},
			{
				name: "missing out_trade_no",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					delete(params, "out_trade_no")
					return signEpayV1AdapterCallbackForm(params, "k-1")
				},
			},
			{
				name: "missing type",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					delete(params, "type")
					return signEpayV1AdapterCallbackForm(params, "k-1")
				},
			},
			{
				name: "missing trade_status",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					delete(params, "trade_status")
					return signEpayV1AdapterCallbackForm(params, "k-1")
				},
			},
			{
				name: "non alipay channel",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					params["type"] = "wxpay"
					return signEpayV1AdapterCallbackForm(params, "k-1")
				},
			},
			{
				name: "waiting buyer pay",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					params["trade_status"] = "WAIT_BUYER_PAY"
					return signEpayV1AdapterCallbackForm(params, "k-1")
				},
			},
			{
				name: "trade closed",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					params["trade_status"] = "TRADE_CLOSED"
					return signEpayV1AdapterCallbackForm(params, "k-1")
				},
			},
			{
				name: "merchant pid mismatch",
				form: func() map[string][]string {
					params := cloneStringMap(baseCallback)
					params["pid"] = "1002"
					return signEpayV1AdapterCallbackForm(params, "k-1")
				},
			},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := verifier.VerifyRecharge(v1Cfg, tc.form()); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}
	})

	t.Run("unknown callback version rejected", func(t *testing.T) {
		unknownCfg := cloneRawCfg(v1Cfg)
		unknownCfg["epay_version"] = "v3"
		form := signEpayV1AdapterCallbackForm(baseCallback, "k-1")
		if _, err := verifier.VerifyRecharge(unknownCfg, form); !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
			t.Fatalf("unknown version err = %v, want config invalid", err)
		}
	})

	t.Run("v1 key authenticated query success", func(t *testing.T) {
		server := newV1QueryServer(v1QueryResp)
		defer server.Close()

		queryCfg := cloneRawCfg(v1Cfg)
		queryCfg["gateway_url"] = server.URL

		ev, err := queryVerifier(server).QueryRecharge(context.Background(), queryCfg, "G1")
		if err != nil {
			t.Fatalf("QueryRecharge v1 success case failed: %v", err)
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
		if ev.ProofKind != paymentcontract.EpayProofQueryKeyAuthenticated {
			t.Fatalf("ProofKind = %q, want %q", ev.ProofKind, paymentcontract.EpayProofQueryKeyAuthenticated)
		}
		if ev.Status != constants.EpayTradeStatusSuccess {
			t.Fatalf("Status = %q", ev.Status)
		}
	})

	t.Run("v1 unpaid order without trade_no is explicit unpaid", func(t *testing.T) {
		server := newV1QueryServer(map[string]interface{}{
			"code": 1, "msg": "查询订单号成功！", "status": 0, "trade_no": "",
			"out_trade_no": "G1", "type": "alipay", "pid": 1001, "money": "100.00",
		})
		defer server.Close()
		cfg := cloneRawCfg(v1Cfg)
		cfg["gateway_url"] = server.URL
		_, err := queryVerifier(server).QueryRecharge(context.Background(), cfg, "G1")
		if !errors.Is(err, paymentcontract.ErrRechargeOrderUnpaid) {
			t.Fatalf("err = %v, want ErrRechargeOrderUnpaid", err)
		}
	})

	t.Run("unpaid classification still requires ownership match", func(t *testing.T) {
		for _, tc := range []map[string]interface{}{
			{"code": 1, "status": 0, "out_trade_no": "G2", "type": "alipay", "pid": 1001, "money": "100.00"},
			{"code": 1, "status": 0, "out_trade_no": "G1", "type": "alipay", "pid": 1002, "money": "100.00"},
			{"code": 1, "status": 0, "out_trade_no": "G1", "type": "wxpay", "pid": 1001, "money": "100.00"},
		} {
			server := newV1QueryServer(tc)
			cfg := cloneRawCfg(v1Cfg)
			cfg["gateway_url"] = server.URL
			_, err := queryVerifier(server).QueryRecharge(context.Background(), cfg, "G1")
			server.Close()
			if err == nil || errors.Is(err, paymentcontract.ErrRechargeOrderUnpaid) {
				t.Fatalf("mismatched unpaid response must stay inconclusive, err=%v", err)
			}
		}
	})

	t.Run("query rejects invalid evidence", func(t *testing.T) {
		t.Run("unknown version rejected", func(t *testing.T) {
			unknownCfg := cloneRawCfg(v1Cfg)
			unknownCfg["epay_version"] = "v3"
			if _, err := verifier.QueryRecharge(context.Background(), unknownCfg, "G1"); !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
				t.Fatalf("unknown version err = %v, want config invalid", err)
			}
		})

		t.Run("empty gateway no", func(t *testing.T) {
			if _, err := verifier.QueryRecharge(context.Background(), v1Cfg, ""); !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
				t.Fatalf("empty gateway no err = %v, want config invalid", err)
			}
		})

		t.Run("plain http gateway url rejected", func(t *testing.T) {
			for _, u := range []string{"http://127.0.0.1:1234", "http://example.com"} {
				cfg := cloneRawCfg(v1Cfg)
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
					"code": 1, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 0, "pid": 1001, "money": "100.00",
				},
			},
			{
				name: "non alipay type",
				resp: map[string]interface{}{
					"code": 1, "trade_no": "T1", "out_trade_no": "G1", "type": "wxpay",
					"status": 1, "pid": 1001, "money": "100.00",
				},
			},
			{
				name: "missing trade no",
				resp: map[string]interface{}{
					"code": 1, "trade_no": "", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "100.00",
				},
			},
			{
				name: "pid mismatch",
				resp: map[string]interface{}{
					"code": 1, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1002, "money": "100.00",
				},
			},
			{
				name: "out trade no mismatch",
				resp: map[string]interface{}{
					"code": 1, "trade_no": "T1", "out_trade_no": "G2", "type": "alipay",
					"status": 1, "pid": 1001, "money": "100.00",
				},
			},
			{
				name: "money negative",
				resp: map[string]interface{}{
					"code": 1, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "-100",
				},
			},
			{
				name: "money zero",
				resp: map[string]interface{}{
					"code": 1, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "0",
				},
			},
			{
				name: "money exponent",
				resp: map[string]interface{}{
					"code": 1, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "1e2",
				},
			},
			{
				name: "money over precision",
				resp: map[string]interface{}{
					"code": 1, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "99.999",
				},
			},
			{
				name: "bad money 100.001",
				resp: map[string]interface{}{
					"code": 1, "trade_no": "T1", "out_trade_no": "G1", "type": "alipay",
					"status": 1, "pid": 1001, "money": "100.001",
				},
			},
		}
		for _, tc := range queryRejectCases {
			t.Run(tc.name, func(t *testing.T) {
				srv := newV1QueryServer(tc.resp)
				defer srv.Close()
				cfg := cloneRawCfg(v1Cfg)
				cfg["gateway_url"] = srv.URL
				if _, err := queryVerifier(srv).QueryRecharge(context.Background(), cfg, "G1"); err == nil {
					t.Fatalf("%s: expected error", tc.name)
				}
			})
		}

		t.Run("query failure error does not leak url key or raw message", func(t *testing.T) {
			srv := newV1QueryServer(map[string]interface{}{"code": 0, "msg": "secret-detail"})
			defer srv.Close()
			cfg := cloneRawCfg(v1Cfg)
			cfg["gateway_url"] = srv.URL
			_, err := queryVerifier(srv).QueryRecharge(context.Background(), cfg, "G1")
			if err == nil {
				t.Fatalf("expected query failure error")
			}
			if strings.Contains(err.Error(), srv.URL) {
				t.Errorf("error leaks gateway url: %v", err)
			}
			if strings.Contains(err.Error(), "k-1") {
				t.Errorf("error leaks merchant key: %v", err)
			}
			if strings.Contains(err.Error(), "secret-detail") {
				t.Errorf("error leaks gateway raw message: %v", err)
			}
		})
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

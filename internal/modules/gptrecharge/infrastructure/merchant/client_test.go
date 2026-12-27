package merchant_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptmerchant "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/merchant"
)

// newTestMerchantClient 用 TLS 自签测试服务构造客户端；生产配置必须是真实 HTTPS。
// secretLookingValue 返回带非法字符的关联号候选，用来验证关联号白名单。
func secretLookingValue() string {
	return "tok/PLUS-SECRET-CARDKEY buyer@example.com"
}

func newTestMerchantClient(t *testing.T, base string) *gptmerchant.Client {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client, err := gptmerchant.NewClient(gptmerchant.Config{
		BaseURL:    base,
		APIKey:     "sk-test",
		HTTPClient: &http.Client{Transport: tr},
	})
	if err != nil {
		t.Fatalf("new client failed: %v", err)
	}
	return client
}

func TestMerchantEvidence(t *testing.T) {
	ctx := context.Background()

	t.Run("create_accepts_card_key_order_and_omits_country_plan_type_card", func(t *testing.T) {
		var captured map[string]any
		var authHeader string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader = r.Header.Get("X-API-Key")
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &captured)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"order_no":"8d24b518-a2be-4f14-bd86-3f9a5c18df01","card_key":"PLUS-EXAMPLE","order_type":"card_key","status":"pending"}}`))
		}))
		defer srv.Close()

		client := newTestMerchantClient(t, srv.URL)
		accepted, err := client.Create(ctx, gptcontract.CreateInput{
			MerchantID:     "merchant-001",
			IdempotencyKey: "idem-1",
			CardKey:        "PLUS-EXAMPLE",
			Email:          "buyer@example.com",
			AccountID:      "account-1",
		})
		if err != nil {
			t.Fatalf("create failed: %v", err)
		}
		if accepted.UpstreamUUID != "8d24b518-a2be-4f14-bd86-3f9a5c18df01" || accepted.CardKey != "PLUS-EXAMPLE" {
			t.Fatalf("unexpected accepted: %+v", accepted)
		}
		if authHeader != "sk-test" {
			t.Fatalf("X-API-Key header missing: %q", authHeader)
		}
		if captured["orderType"] != "card_key" {
			t.Fatalf("orderType must be card_key, got %v", captured["orderType"])
		}
		for _, forbidden := range []string{"country", "planType", "cardNumber", "expMonth", "expYear", "cvv"} {
			if _, ok := captured[forbidden]; ok {
				t.Fatalf("create body must not carry %s", forbidden)
			}
		}
		token, _ := captured["token"].(map[string]any)
		if token == nil {
			t.Fatal("token object missing")
		}
	})

	t.Run("create_rejects_http_2xx_with_nonzero_business_code", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":40020,"message":"ChatGPT Token 无效或已过期。","data":null}`))
		}))
		defer srv.Close()

		client := newTestMerchantClient(t, srv.URL)
		_, err := client.Create(ctx, gptcontract.CreateInput{CardKey: "PLUS-EXAMPLE", Email: "buyer@example.com"})
		if !errors.Is(err, gptcontract.ErrMerchantRejected) {
			t.Fatalf("nonzero code must be rejected as ErrMerchantRejected, got %v", err)
		}
	})

	t.Run("create_rejects_missing_or_null_code", func(t *testing.T) {
		cases := map[string]string{
			"missing_code": `{"message":"success","data":{"order_no":"u-1","card_key":"PLUS-X","order_type":"card_key","status":"pending"}}`,
			"null_code":    `{"code":null,"message":"success","data":{"order_no":"u-1","card_key":"PLUS-X","order_type":"card_key","status":"pending"}}`,
		}
		for name, body := range cases {
			t.Run(name, func(t *testing.T) {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(body))
				}))
				defer srv.Close()

				client := newTestMerchantClient(t, srv.URL)
				accepted, err := client.Create(ctx, gptcontract.CreateInput{CardKey: "PLUS-X", Email: "buyer@example.com"})
				if !errors.Is(err, gptcontract.ErrMerchantProtocol) {
					t.Fatalf("%s must be a protocol error, got %v (accepted=%+v)", name, err, accepted)
				}
				if accepted.UpstreamUUID != "" {
					t.Fatalf("%s must not yield an accepted result, got %+v", name, accepted)
				}
				if !strings.Contains(err.Error(), gptcontract.MerchantReasonMissingCode) {
					t.Fatalf("%s must report %s, got %v", name, gptcontract.MerchantReasonMissingCode, err)
				}
			})
		}
	})

	t.Run("create_rejects_success_code_with_null_or_missing_data", func(t *testing.T) {
		for _, body := range []string{`{"code":0,"message":"success","data":null}`, `{"code":0,"message":"success"}`} {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(body))
			}))
			client := newTestMerchantClient(t, srv.URL)
			if _, err := client.Create(ctx, gptcontract.CreateInput{CardKey: "PLUS-X", Email: "buyer@example.com"}); !errors.Is(err, gptcontract.ErrMerchantProtocol) {
				t.Fatalf("body %s must be a protocol error, got %v", body, err)
			} else if !strings.Contains(err.Error(), gptcontract.MerchantReasonEmptyData) {
				t.Fatalf("body %s must report %s, got %v", body, gptcontract.MerchantReasonEmptyData, err)
			}
			srv.Close()
		}
	})

	t.Run("rejected_error_never_echoes_upstream_message", func(t *testing.T) {
		const secret = "PLUS-SECRET-CARDKEY"
		const email = "buyer@example.com"
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "trace-abc123")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":40020,"message":"ChatGPT Token 无效或已过期：` + secret + ` / ` + email + `","data":null}`))
		}))
		defer srv.Close()

		client := newTestMerchantClient(t, srv.URL)
		_, err := client.Create(ctx, gptcontract.CreateInput{CardKey: secret, Email: email})
		if !errors.Is(err, gptcontract.ErrMerchantRejected) {
			t.Fatalf("nonzero code must be ErrMerchantRejected, got %v", err)
		}
		text := err.Error()
		for _, forbidden := range []string{secret, email, "ChatGPT", "无效或已过期"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("error text must not echo upstream content %q, got %q", forbidden, text)
			}
		}
		if !strings.Contains(text, "40020") {
			t.Fatalf("error text must keep the numeric code, got %q", text)
		}
		if !strings.Contains(text, "correlation=trace-abc123") {
			t.Fatalf("error text must keep the whitelisted correlation id, got %q", text)
		}
	})

	t.Run("correlation_rejects_unsafe_values", func(t *testing.T) {
		for _, unsafe := range []string{secretLookingValue(), strings.Repeat("a", 65)} {
			value := unsafe
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-Id", value)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"code":40020,"message":"rejected","data":null}`))
			}))
			client := newTestMerchantClient(t, srv.URL)
			_, err := client.Create(ctx, gptcontract.CreateInput{CardKey: "PLUS-X", Email: "buyer@example.com"})
			srv.Close()
			if err == nil {
				t.Fatalf("unsafe correlation %q must still be rejected", value)
			}
			if strings.Contains(err.Error(), "correlation=") {
				t.Fatalf("unsafe correlation %q must be dropped, got %q", value, err.Error())
			}
		}
	})

	t.Run("create_rejects_non_https_base_url", func(t *testing.T) {
		_, err := gptmerchant.NewClient(gptmerchant.Config{BaseURL: "http://admin-lm.example.shop/api/v1"})
		if !errors.Is(err, gptcontract.ErrMerchantNotConfigured) {
			t.Fatalf("non-https base url must be ErrMerchantNotConfigured, got %v", err)
		}
	})

	t.Run("create_sends_single_request_after_upstream_receives_then_disconnects", func(t *testing.T) {
		var mu sync.Mutex
		requests := 0
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("hijacker unavailable")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatalf("hijack failed: %v", err)
			}
			_ = conn.Close()
		}))
		defer srv.Close()

		client := newTestMerchantClient(t, srv.URL)
		_, err := client.Create(ctx, gptcontract.CreateInput{CardKey: "PLUS-EXAMPLE", Email: "buyer@example.com"})
		if err == nil {
			t.Fatal("disconnect must surface an error")
		}
		mu.Lock()
		defer mu.Unlock()
		if requests != 1 {
			t.Fatalf("received request must be exactly one, got %d", requests)
		}
	})

	t.Run("query_maps_results_by_uuid_and_skips_missing_no_cross_order", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				OrderNo []string `json:"order_no"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			w.Header().Set("Content-Type", "application/json")
			// 上游跳过未匹配项：只回 uuid-1 与 uuid-3，重复回 uuid-1。
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    0,
				"message": "success",
				"data": []map[string]any{
					{"order_no": req.OrderNo[0], "order_type": "card_key", "card_key": "PLUS-1", "email": "a@example.com", "status": "success", "payment_confirmed": true},
					{"order_no": req.OrderNo[2], "order_type": "card_key", "card_key": "PLUS-3", "email": "c@example.com", "status": "processing", "payment_confirmed": false},
					{"order_no": req.OrderNo[0], "order_type": "card_key", "card_key": "PLUS-1", "email": "a@example.com", "status": "success", "payment_confirmed": true},
				},
			})
		}))
		defer srv.Close()

		client := newTestMerchantClient(t, srv.URL)
		results, err := client.Query(ctx, []string{"uuid-1", "uuid-2", "uuid-3"})
		if err != nil {
			t.Fatalf("query failed: %v", err)
		}
		byUUID := map[string]gptcontract.Result{}
		for _, res := range results {
			byUUID[res.UpstreamUUID] = res
		}
		if len(results) != 3 {
			t.Fatalf("expected three entries preserving request order (uuid-1, uuid-3, uuid-1), got %d: %+v", len(results), results)
		}
		if results[0].UpstreamUUID != "uuid-1" || results[1].UpstreamUUID != "uuid-3" || results[2].UpstreamUUID != "uuid-1" {
			t.Fatalf("batch order must be preserved, got %+v", results)
		}
		if byUUID["uuid-1"].CardKey != "PLUS-1" || byUUID["uuid-3"].CardKey != "PLUS-3" {
			t.Fatalf("results must map by UUID, got %+v", byUUID)
		}
		if _, ok := byUUID["uuid-2"]; ok {
			t.Fatal("missing uuid-2 must be skipped, not filled by another order")
		}
	})

	t.Run("pending_verification_and_intermediate_states_are_never_deliverable", func(t *testing.T) {
		nonDeliverable := []string{
			gptcontract.MerchantStatusPending,
			gptcontract.MerchantStatusProcessing,
			gptcontract.MerchantStatusChecking,
			gptcontract.MerchantStatusPendingVerification,
			gptcontract.MerchantStatusFailed,
			"unknown_status",
		}
		for _, status := range nonDeliverable {
			res := gptcontract.Result{UpstreamUUID: "u-1", Status: status, PaymentConfirmed: true}
			if res.IsDeliverable() {
				t.Fatalf("status %s must not be deliverable", status)
			}
		}
		success := gptcontract.Result{UpstreamUUID: "u-1", Status: gptcontract.MerchantStatusSuccess, PaymentConfirmed: true}
		if !success.IsDeliverable() {
			t.Fatal("success must be deliverable")
		}
		pending := gptcontract.Result{UpstreamUUID: "u-1", Status: gptcontract.MerchantStatusPendingVerification, PaymentConfirmed: true, VerificationState: "needs_attention"}
		// pending_verification 的子状态由应用层判定；契约层只标记待核验，不直接转人工。
		if pending.NeedsManualReview() {
			t.Fatal("pending_verification must not auto-route to manual review at contract layer")
		}
		checking := gptcontract.Result{UpstreamUUID: "u-1", Status: gptcontract.MerchantStatusChecking}
		if !checking.IsInProgress() || checking.NeedsManualReview() {
			t.Fatal("checking must be in-progress (continue polling), not manual review")
		}
		failed := gptcontract.Result{UpstreamUUID: "u-1", Status: gptcontract.MerchantStatusFailed}
		if !failed.NeedsManualReview() {
			t.Fatal("failed must route to manual review")
		}
	})

	t.Run("create_rejects_empty_api_key", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		defer srv.Close()
		_, err := gptmerchant.NewClient(gptmerchant.Config{BaseURL: srv.URL, APIKey: ""})
		if !errors.Is(err, gptcontract.ErrMerchantNotConfigured) {
			t.Fatalf("empty api key must be ErrMerchantNotConfigured, got %v", err)
		}
	})

	t.Run("injected_client_cannot_bypass_redirect", func(t *testing.T) {
		var markerHit int
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/third-party/orders/direct" {
				w.Header().Set("Location", "/third-party/orders/marker")
				w.WriteHeader(http.StatusFound)
				return
			}
			markerHit++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"order_no":"u-9","card_key":"PLUS-X","order_type":"card_key","status":"pending"}}`))
		}))
		defer srv.Close()

		// 注入一个默认跟随重定向的客户端；构造时必须被加上禁跳转约束。
		injected := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		client, err := gptmerchant.NewClient(gptmerchant.Config{BaseURL: srv.URL, APIKey: "sk-test", HTTPClient: injected})
		if err != nil {
			t.Fatalf("new client failed: %v", err)
		}
		// 禁跳转下应停在 302，不跟随到 marker 端点。
		if _, err := client.Create(ctx, gptcontract.CreateInput{CardKey: "PLUS-X", Email: "buyer@example.com"}); !errors.Is(err, gptcontract.ErrMerchantProtocol) {
			t.Fatalf("non-2xx redirect must be protocol error, got %v", err)
		}
		if markerHit != 0 {
			t.Fatalf("redirect target must not be followed, marker hits=%d", markerHit)
		}
	})

	t.Run("query_rejects_batch_over_limit", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("over-limit query must not reach upstream")
		}))
		defer srv.Close()
		client := newTestMerchantClient(t, srv.URL)
		ids := make([]string, 101)
		for i := range ids {
			ids[i] = fmt.Sprintf("uuid-%d", i)
		}
		_, err := client.Query(ctx, ids)
		if !errors.Is(err, gptcontract.ErrMerchantRejected) {
			t.Fatalf("over-limit query must be rejected, got %v", err)
		}
	})

	t.Run("query_missing_first_uuid_does_not_cross_order", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				OrderNo []string `json:"order_no"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			w.Header().Set("Content-Type", "application/json")
			// 第一个 UUID 未匹配，上游跳过；只回第二、第三个。
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    0,
				"message": "success",
				"data": []map[string]any{
					{"order_no": req.OrderNo[1], "order_type": "card_key", "card_key": "PLUS-2", "email": "b@example.com", "status": "success", "payment_confirmed": true},
					{"order_no": req.OrderNo[2], "order_type": "card_key", "card_key": "PLUS-3", "email": "c@example.com", "status": "processing", "payment_confirmed": false},
				},
			})
		}))
		defer srv.Close()

		client := newTestMerchantClient(t, srv.URL)
		results, err := client.Query(ctx, []string{"uuid-missing", "uuid-2", "uuid-3"})
		if err != nil {
			t.Fatalf("query failed: %v", err)
		}
		if len(results) != 2 {
			t.Fatalf("expected two entries, got %d: %+v", len(results), results)
		}
		if results[0].UpstreamUUID != "uuid-2" || results[1].UpstreamUUID != "uuid-3" {
			t.Fatalf("first missing uuid must not be filled by another order, got %+v", results)
		}
		if results[0].CardKey != "PLUS-2" {
			t.Fatalf("uuid-2 must map to PLUS-2, got %+v", results[0])
		}
	})

}

// TestClientAuthorizationContractNotReady 守住缺陷 02：上游契约未提供受托授权接口时，
// 适配器必须不具备销售能力，不得出现"能卖但不能充值"。
func TestClientAuthorizationContractNotReady(t *testing.T) {
	client, err := gptmerchant.NewClient(gptmerchant.Config{
		BaseURL: "https://merchant.example.com",
		APIKey:  "merchant-api-key",
	})
	if err != nil {
		t.Fatalf("new client failed: %v", err)
	}

	var capability gptcontract.AuthCapability = client
	if capability.AuthorizationContractReady() {
		t.Fatal("hosted authorization contract is not delivered yet: capability must stay false")
	}
}

// TestCreateSendsAccessAndSessionToken 守住会话路径建单字段口径：上游请求体必须携带
// token.accessToken / token.sessionToken / token.user.email / token.account.id，
// orderType 与 cardKey 保持 card_key 模式；Idempotency-Key 走请求头。
func TestCreateSendsAccessAndSessionToken(t *testing.T) {
	ctx := context.Background()
	var captured map[string]any
	var idemHeader string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idemHeader = r.Header.Get("Idempotency-Key")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &captured)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"order_no":"UP-token-1","card_key":"PLUS-1","order_type":"card_key"}}`))
	}))
	defer srv.Close()

	client := newTestMerchantClient(t, srv.URL)
	accepted, err := client.Create(ctx, gptcontract.CreateInput{
		IdempotencyKey: "abc123",
		CardKey:        "PLUS-1",
		Email:          "buyer@example.com",
		AccountID:      "acct-9",
		AccessToken:    "tok-secret",
		SessionToken:   "sess-secret",
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if accepted.UpstreamUUID != "UP-token-1" {
		t.Fatalf("unexpected upstream uuid: %+v", accepted)
	}
	if idemHeader != "abc123" {
		t.Fatalf("Idempotency-Key header = %q, want %q", idemHeader, "abc123")
	}
	if captured["orderType"] != "card_key" {
		t.Fatalf("orderType = %v, want card_key", captured["orderType"])
	}
	if captured["cardKey"] != "PLUS-1" {
		t.Fatalf("cardKey = %v, want PLUS-1", captured["cardKey"])
	}
	token, _ := captured["token"].(map[string]any)
	if token == nil {
		t.Fatal("token object missing")
	}
	if token["accessToken"] != "tok-secret" {
		t.Fatalf("token.accessToken = %v, want tok-secret", token["accessToken"])
	}
	if token["sessionToken"] != "sess-secret" {
		t.Fatalf("token.sessionToken = %v, want sess-secret", token["sessionToken"])
	}
	user, _ := token["user"].(map[string]any)
	if user["email"] != "buyer@example.com" {
		t.Fatalf("token.user.email = %v, want buyer@example.com", user["email"])
	}
	account, _ := token["account"].(map[string]any)
	if account["id"] != "acct-9" {
		t.Fatalf("token.account.id = %v, want acct-9", account["id"])
	}
}

// TestMerchant5xxFailureCarriesHTTPStatusForBreaker：非 JSON 的 502/503
// （HTML、空体、截断 JSON）与带矛盾业务码的 5xx 都必须保留数字状态码并映射 5xx 信号；
// 未收到 HTTP 响应的传输故障不伪造状态码。
func TestMerchant5xxFailureCarriesHTTPStatusForBreaker(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		status  int
		body    string
		reason  string
		wantSig string
	}{
		{"html_502", http.StatusBadGateway, "<html><body>Bad Gateway</body></html>", gptcontract.MerchantReasonInvalidJSON, gptcontract.SignalUpstream5xx},
		{"empty_503", http.StatusServiceUnavailable, "", gptcontract.MerchantReasonInvalidJSON, gptcontract.SignalUpstream5xx},
		{"truncated_502", http.StatusBadGateway, `{"code":50001,"data"`, gptcontract.MerchantReasonInvalidJSON, gptcontract.SignalUpstream5xx},
		{"json_503_with_rejected_code", http.StatusServiceUnavailable, `{"code":40022,"message":"x"}`, gptcontract.MerchantReasonNon2xx, gptcontract.SignalUpstream5xx},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := newTestMerchantClient(t, srv.URL)
			_, err := client.Create(ctx, gptcontract.CreateInput{CardKey: "PLUS-X", Email: "buyer@example.com"})
			if err == nil {
				t.Fatal("expected upstream failure")
			}
			var failure *gptcontract.MerchantFailure
			if !errors.As(err, &failure) {
				t.Fatalf("not MerchantFailure: %v", err)
			}
			if failure.HTTPStatus != tc.status {
				t.Fatalf("HTTPStatus=%d, want %d (reason=%s)", failure.HTTPStatus, tc.status, failure.Reason)
			}
			if failure.Reason != tc.reason {
				t.Fatalf("Reason=%q, want %q", failure.Reason, tc.reason)
			}
			if sig := gptapplication.BreakerSignalFromFailure(failure); sig != tc.wantSig {
				t.Fatalf("signal=%q, want %q", sig, tc.wantSig)
			}
		})
	}

	// 2xx 带 40022 仍归 40022，不得被误判 5xx。
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":40022,"message":"x"}`))
	}))
	defer srv.Close()
	client := newTestMerchantClient(t, srv.URL)
	_, err := client.Create(ctx, gptcontract.CreateInput{CardKey: "PLUS-X", Email: "buyer@example.com"})
	var rejected *gptcontract.MerchantFailure
	if !errors.As(err, &rejected) {
		t.Fatalf("not MerchantFailure: %v", err)
	}
	if sig := gptapplication.BreakerSignalFromFailure(rejected); sig != gptcontract.Signal40022 {
		t.Fatalf("signal=%q, want %q", sig, gptcontract.Signal40022)
	}
}

// TestMerchantTransportErrorHasNoHTTPStatus：未收到 HTTP 响应（连接失败/超时）
// 记传输故障，HTTPStatus 保持 0，不伪造状态码，也不计 5xx。
func TestMerchantTransportErrorHasNoHTTPStatus(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close()

	client := newTestMerchantClient(t, srv.URL)
	_, err := client.Create(ctx, gptcontract.CreateInput{CardKey: "PLUS-X", Email: "buyer@example.com"})
	if err == nil {
		t.Fatal("expected transport failure")
	}
	var failure *gptcontract.MerchantFailure
	if !errors.As(err, &failure) {
		t.Fatalf("not MerchantFailure: %v", err)
	}
	if failure.HTTPStatus != 0 {
		t.Fatalf("transport error HTTPStatus=%d, want 0 (no fabricated status)", failure.HTTPStatus)
	}
	if sig := gptapplication.BreakerSignalFromFailure(failure); sig != "" {
		t.Fatalf("transport error signal=%q, want empty", sig)
	}
}

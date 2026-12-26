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
	"time"

	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	gptmerchant "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/merchant"
	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/dujiao-next/internal/shared/money"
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

const testMerchantSecret = "test-recharge-merchant-secret-with-32-bytes-0123456789"

func setupMerchantDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:gpt_merchant_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&gptdomain.Task{}, &gptdomain.Receipt{}, &gptdomain.Event{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}
	return db
}

// seedMerchantTask 落库一条已归属实收、待授权的充值任务。
// echoChallenge 让假上游把指定引用标记为"针对本次挑战签发"：预览必须绑定同一个
// 挑战，上游不回显即拒绝（缺陷 20）。
func echoChallenge(merch *fakeMerchant, challengeID string, refs ...string) {
	for _, ref := range refs {
		grant, ok := merch.grants[ref]
		if !ok {
			continue
		}
		grant.ChallengeID = challengeID
		merch.grants[ref] = grant
	}
}

// loadAuthorizeTask 从库里重读任务，供目标绑定断言。
func loadAuthorizeTask(t *testing.T, db *gorm.DB, id uint) *gptdomain.Task {
	t.Helper()
	var task gptdomain.Task
	if err := db.First(&task, id).Error; err != nil {
		t.Fatalf("reload task failed: %v", err)
	}
	return &task
}

func seedMerchantTask(t *testing.T, db *gorm.DB, spec struct {
	contact   string
	digest    string
	status    gptdomain.Status
	parentID  uint
	childID   uint
	accessVer uint64
}) *gptdomain.Task {
	t.Helper()
	task := &gptdomain.Task{
		TenantID:      "main.example.test",
		ParentOrderID: &spec.parentID,
		ChildOrderID:  spec.childID,
		RequestKey:    fmt.Sprintf("req-%d", spec.childID),
		Status:        spec.status,
		AttemptNo:     0,
		BrowserDigest: spec.digest,
		AccessVersion: spec.accessVer,
		Contact:       spec.contact,
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}
	store := gptgormstore.New(db, testMerchantSecret)
	if err := store.CreateTask(task); err != nil {
		t.Fatalf("seed task failed: %v", err)
	}
	receipt := &gptdomain.Receipt{
		Provider:           "epay",
		MerchantAccount:    "merchant-001",
		ChannelTradeNo:     fmt.Sprintf("trade-%d", spec.childID),
		FulfillmentOrderID: &spec.parentID,
		Amount:             money.FromDecimal(decimal.NewFromInt(100)),
		Currency:           "CNY",
		Disposition:        gptdomain.ReceiptDispositionAttributed,
		EvidenceSource:     "callback",
	}
	if err := store.CreateReceipt(receipt); err != nil {
		t.Fatalf("seed receipt failed: %v", err)
	}
	return task
}

type fakeSnapshotReader struct{}

func (f *fakeSnapshotReader) GetRechargeOrderSnapshot(orderID uint) (gptcontract.OrderSnapshot, error) {
	return gptcontract.OrderSnapshot{OrderNo: fmt.Sprintf("RG-%d", orderID), SKUCode: "PLUS", Amount: "100.00", Currency: "CNY", Status: "paid", BizType: "gpt_recharge"}, nil
}

type fakeMerchant struct {
	mu      sync.Mutex
	grants  map[string]gptcontract.Grant
	create  gptcontract.Accepted
	createN int
	query   map[string]gptcontract.Result
}

func (f *fakeMerchant) VerifyGrant(_ context.Context, ref string) (gptcontract.Grant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	grant, ok := f.grants[ref]
	if !ok {
		return gptcontract.Grant{}, gptcontract.ErrMerchantRejected
	}
	return grant, nil
}

func (f *fakeMerchant) Create(_ context.Context, _ gptcontract.CreateInput) (gptcontract.Accepted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createN++
	return f.create, nil
}

func (f *fakeMerchant) Query(_ context.Context, ids []string) ([]gptcontract.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]gptcontract.Result, 0, len(ids))
	for _, id := range ids {
		if res, ok := f.query[id]; ok {
			out = append(out, res)
		}
	}
	return out, nil
}

func newAuthorizeService(db *gorm.DB, m gptcontract.Merchant, now func() time.Time) *gptapplication.AuthorizeService {
	return newAuthorizeServiceWithStore(gptgormstore.New(db, testMerchantSecret), m, now)
}

func newAuthorizeServiceWithStore(store gptcontract.Store, m gptcontract.Merchant, now func() time.Time) *gptapplication.AuthorizeService {
	return gptapplication.NewAuthorizeService(gptapplication.AuthorizeOptions{
		Store:    store,
		Merchant: m,
		Reader:   &fakeSnapshotReader{},
		Secret:   testMerchantSecret,
		Now:      now,
	})
}

// flakyStore 前 N 次 ConsumeChallengeAndQueue 注入失败，模拟领取/事件写库失败；
// 之后委托真实仓储，用于验证事务回滚后挑战保留、可重试成功。
type flakyStore struct {
	*gptgormstore.Store
	failFirst int
	calls     int
}

func (f *flakyStore) ConsumeChallengeAndQueue(id uint, expectedVersion uint64, challengeDigest, targetDigest string, now time.Time) (bool, error) {
	f.calls++
	if f.calls <= f.failFirst {
		return false, errors.New("injected queue failure")
	}
	return f.Store.ConsumeChallengeAndQueue(id, expectedVersion, challengeDigest, targetDigest, now)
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

	t.Run("verify_grant_returns_not_configured_in_production", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("production client must not call a hosted grant endpoint: %s", r.URL.Path)
		}))
		defer srv.Close()

		client := newTestMerchantClient(t, srv.URL)
		_, err := client.VerifyGrant(ctx, "grant-ref-1")
		if !errors.Is(err, gptcontract.ErrMerchantGrantNotConfigured) {
			t.Fatalf("missing hosted grant endpoint must be ErrMerchantGrantNotConfigured, got %v", err)
		}
	})

	t.Run("authorize_preview_rejects_target_mismatch", func(t *testing.T) {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3001, childID: 4001})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-ok": {
				Ref:       "ref-ok",
				Target:    gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: "account-A"},
				ExpiresAt: time.Now().Add(time.Hour),
			},
			// 同账号换邮箱：授权目标摘要与已绑定目标不符，必须拒绝（缺陷 19）。
			"ref-wrong": {
				Ref:       "ref-wrong",
				Target:    gptcontract.MaskedTarget{Email: "buyer@b.com", AccountID: "account-A"},
				ExpiresAt: time.Now().Add(time.Hour),
			},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		echoChallenge(merch, challenge.ID, "ref-ok", "ref-wrong")
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-ok"); err != nil {
			t.Fatalf("first preview failed: %v", err)
		}
		bound := loadAuthorizeTask(t, db, task.ID)

		_, err = svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-wrong")
		if !errors.Is(err, gptcontract.ErrGrantTargetMismatch) {
			t.Fatalf("target mismatch must be rejected, got %v", err)
		}
		reloaded := loadAuthorizeTask(t, db, task.ID)
		if reloaded.TargetAccountID == nil || *reloaded.TargetAccountID != "account-A" {
			t.Fatalf("rejected preview must not replace bound target, got %+v", reloaded.TargetAccountID)
		}
		if reloaded.TargetDigest == nil || bound.TargetDigest == nil || *reloaded.TargetDigest != *bound.TargetDigest {
			t.Fatal("rejected preview must not replace bound target digest")
		}
	})

	t.Run("authorize_preview_rejects_expired_grant", func(t *testing.T) {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3006, childID: 4006})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-expired": {Ref: "ref-expired", Target: gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: "account-A", Digest: "digest-A"}, ExpiresAt: time.Now().Add(-time.Hour)},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		echoChallenge(merch, challenge.ID, "ref-expired")
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-expired"); !errors.Is(err, gptcontract.ErrGrantExpired) {
			t.Fatalf("expired grant must be rejected, got %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.GrantRefCiphertext != "" || reloaded.TargetDigest != nil {
			t.Fatal("rejected expired grant must not be bound")
		}
	})

	t.Run("authorize_confirm_rejects_old_challenge_after_recovery", func(t *testing.T) {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3002, childID: 4002})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-ok": {Ref: "ref-ok", Target: gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: "account-A", Digest: "digest-A"}, ExpiresAt: time.Now().Add(time.Hour)},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actorA := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actorA)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		echoChallenge(merch, challenge.ID, "ref-ok")
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actorA, challenge.ID, "ref-ok"); err != nil {
			t.Fatalf("preview grant failed: %v", err)
		}

		// 找回转移到设备 B：旧挑战必须一并撤销。
		accessSvc := gptapplication.NewService(gptapplication.Options{
			Store:  gptgormstore.New(db, testMerchantSecret),
			Reader: &fakeSnapshotReader{},
			Secret: testMerchantSecret,
		})
		code, err := accessSvc.IssueRecoveryCode(*task.ParentOrderID, actorA)
		if err != nil {
			t.Fatalf("issue recovery code failed: %v", err)
		}
		if _, err := accessSvc.Recover("buyer@a.com", code, gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-B"}); err != nil {
			t.Fatalf("recover failed: %v", err)
		}

		// 新设备 B 持旧挑战 ID 尝试确认：挑战已撤销，拒绝且不排队。
		actorB := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-B"}
		if err := svc.ConfirmGrant(ctx, *task.ParentOrderID, actorB, challenge.ID); !errors.Is(err, gptapplication.ErrChallengeInvalid) {
			t.Fatalf("old challenge after recovery must be ErrChallengeInvalid, got %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.Status != gptdomain.StatusAwaitingAuth {
			t.Fatalf("rejected confirm must not queue, status=%s", reloaded.Status)
		}
	})

	t.Run("authorize_confirm_rejects_expired_challenge", func(t *testing.T) {
		db := setupMerchantDB(t)
		clock := time.Now().UTC()
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3003, childID: 4003})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-ok": {Ref: "ref-ok", Target: gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: "account-A", Digest: "digest-A"}, ExpiresAt: clock.Add(time.Hour)},
		}}
		svc := newAuthorizeService(db, merch, func() time.Time { return clock })
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		echoChallenge(merch, challenge.ID, "ref-ok")
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-ok"); err != nil {
			t.Fatalf("preview grant failed: %v", err)
		}
		clock = clock.Add(11 * time.Minute)

		if err := svc.ConfirmGrant(ctx, *task.ParentOrderID, actor, challenge.ID); !errors.Is(err, gptapplication.ErrChallengeInvalid) {
			t.Fatalf("expired challenge must be ErrChallengeInvalid, got %v", err)
		}
	})

	t.Run("authorize_confirm_rejects_replayed_challenge", func(t *testing.T) {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3004, childID: 4004})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-ok": {Ref: "ref-ok", Target: gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: "account-A", Digest: "digest-A"}, ExpiresAt: time.Now().Add(time.Hour)},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		echoChallenge(merch, challenge.ID, "ref-ok")
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-ok"); err != nil {
			t.Fatalf("preview grant failed: %v", err)
		}
		if err := svc.ConfirmGrant(ctx, *task.ParentOrderID, actor, challenge.ID); err != nil {
			t.Fatalf("first confirm must succeed: %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.Status != gptdomain.StatusQueued {
			t.Fatalf("happy path must queue, status=%s", reloaded.Status)
		}
		// 挑战一次性：重放拒绝。
		if err := svc.ConfirmGrant(ctx, *task.ParentOrderID, actor, challenge.ID); !errors.Is(err, gptapplication.ErrChallengeInvalid) {
			t.Fatalf("replayed challenge must be ErrChallengeInvalid, got %v", err)
		}
	})

	t.Run("authorize_preview_then_confirm_happy_path", func(t *testing.T) {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3005, childID: 4005})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-ok": {Ref: "ref-ok", Target: gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: "account-A", Digest: "digest-A"}, ExpiresAt: time.Now().Add(time.Hour)},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		if challenge.OrderID != *task.ParentOrderID || challenge.AccessVersion != 0 || challenge.AttemptNo != 0 {
			t.Fatalf("challenge must bind order/version/attempt: %+v", challenge)
		}
		echoChallenge(merch, challenge.ID, "ref-ok")
		masked, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-ok")
		if err != nil {
			t.Fatalf("preview grant failed: %v", err)
		}
		// 预览必须真正脱敏：原文与本地摘要都不得外泄（缺陷 19）。
		if masked.Email != "b***@a.com" || masked.AccountID != "a***" {
			t.Fatalf("unexpected masked target: %+v", masked)
		}
		if masked.Digest != "" {
			t.Fatalf("target digest must never leave the server: %q", masked.Digest)
		}
		if strings.Contains(masked.Email, "buyer") || strings.Contains(masked.AccountID, "account") {
			t.Fatalf("masked target leaks raw values: %+v", masked)
		}
		if err := svc.ConfirmGrant(ctx, *task.ParentOrderID, actor, challenge.ID); err != nil {
			t.Fatalf("confirm grant failed: %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.Status != gptdomain.StatusQueued {
			t.Fatalf("happy path must queue, status=%s", reloaded.Status)
		}
		if reloaded.GrantRefCiphertext == "" || reloaded.TargetDigest == nil || reloaded.GrantExpiresAt == nil {
			t.Fatal("confirmed task must persist grant reference, target digest and expiry")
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

	t.Run("authorize_preview_rejects_missing_account_id_as_uncomparable", func(t *testing.T) {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3007, childID: 4007})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-no-account": {Ref: "ref-no-account", Target: gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: ""}, ExpiresAt: time.Now().Add(time.Hour)},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		echoChallenge(merch, challenge.ID, "ref-no-account")
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-no-account"); !errors.Is(err, gptcontract.ErrGrantUncomparable) {
			t.Fatalf("missing account id must be ErrGrantUncomparable, got %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.GrantRefCiphertext != "" || reloaded.TargetAccountID != nil {
			t.Fatal("uncomparable target must not be bound")
		}
	})

	t.Run("authorize_preview_rejects_same_email_different_account", func(t *testing.T) {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3008, childID: 4008})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-A": {Ref: "ref-A", Target: gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: "account-A"}, ExpiresAt: time.Now().Add(time.Hour)},
			"ref-B": {Ref: "ref-B", Target: gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: "account-B"}, ExpiresAt: time.Now().Add(time.Hour)},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		echoChallenge(merch, challenge.ID, "ref-A", "ref-B")
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-A"); err != nil {
			t.Fatalf("preview A failed: %v", err)
		}
		// 同邮箱不同账号：第二次预览必须拒绝，且不得替换已绑定账号。
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-B"); !errors.Is(err, gptcontract.ErrGrantTargetMismatch) {
			t.Fatalf("different account must be rejected, got %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.TargetAccountID == nil || *reloaded.TargetAccountID != "account-A" {
			t.Fatalf("stored account must remain account-A, got %+v", reloaded.TargetAccountID)
		}
	})

	t.Run("authorize_confirm_rolls_back_when_queue_fails_and_can_retry", func(t *testing.T) {
		db := setupMerchantDB(t)
		task := seedMerchantTask(t, db, struct {
			contact   string
			digest    string
			status    gptdomain.Status
			parentID  uint
			childID   uint
			accessVer uint64
		}{contact: "buyer@a.com", digest: "digest-A", status: gptdomain.StatusAwaitingAuth, parentID: 3009, childID: 4009})

		merch := &fakeMerchant{grants: map[string]gptcontract.Grant{
			"ref-ok": {Ref: "ref-ok", Target: gptcontract.MaskedTarget{Email: "buyer@a.com", AccountID: "account-A"}, ExpiresAt: time.Now().Add(time.Hour)},
		}}
		flaky := &flakyStore{Store: gptgormstore.New(db, testMerchantSecret), failFirst: 1}
		svc := newAuthorizeServiceWithStore(flaky, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A"}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		echoChallenge(merch, challenge.ID, "ref-ok")
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, challenge.ID, "ref-ok"); err != nil {
			t.Fatalf("preview grant failed: %v", err)
		}

		// 第一次确认：领取/事件写库注入失败；挑战必须保留，任务仍 awaiting_auth。
		if err := svc.ConfirmGrant(ctx, *task.ParentOrderID, actor, challenge.ID); !errors.Is(err, gptapplication.ErrChallengeInvalid) {
			t.Fatalf("injected failure must surface invalid challenge, got %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.Status != gptdomain.StatusAwaitingAuth {
			t.Fatalf("rolled-back confirm must stay awaiting_auth, status=%s", reloaded.Status)
		}
		if reloaded.ChallengeDigest == nil || reloaded.ChallengeExpiresAt == nil {
			t.Fatal("challenge must survive rollback, digest/expiry missing")
		}
		// 重试：真实仓储成功入队。
		if err := svc.ConfirmGrant(ctx, *task.ParentOrderID, actor, challenge.ID); err != nil {
			t.Fatalf("retry confirm failed: %v", err)
		}
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.Status != gptdomain.StatusQueued {
			t.Fatalf("retry must queue, status=%s", reloaded.Status)
		}
	})
}

// TestClientAuthorizationContractNotReady 守住缺陷 02：上游契约未提供受托授权接口时，
// 适配器必须同时表现为"拒绝核验授权"和"不具备销售能力"，不得出现"能卖但不能充值"。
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
	if _, err := client.VerifyGrant(context.Background(), "grant-ref"); !errors.Is(err, gptcontract.ErrMerchantGrantNotConfigured) {
		t.Fatalf("err=%v, want ErrMerchantGrantNotConfigured（拒绝伪授权桩必须保留）", err)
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

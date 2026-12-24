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
	return gptapplication.NewAuthorizeService(gptapplication.AuthorizeOptions{
		Store:  gptgormstore.New(db, testMerchantSecret),
		Merchant: m,
		Reader: &fakeSnapshotReader{},
		Secret: testMerchantSecret,
		Now:    now,
	})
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
		if !pending.NeedsManualReview() {
			t.Fatal("pending_verification needs_attention must route to manual review")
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
			"ref-wrong": {
				Ref:      "ref-wrong",
				Target:   gptcontract.MaskedTarget{Email: "buyer@b.com", AccountID: "account-B", Digest: "digest-B"},
				ExpiresAt: time.Now().Add(time.Hour),
			},
		}}
		svc := newAuthorizeService(db, merch, time.Now().UTC)
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}

		_, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, "ref-wrong")
		if !errors.Is(err, gptapplication.ErrGrantTargetMismatch) {
			t.Fatalf("target mismatch must be rejected, got %v", err)
		}
		var reloaded gptdomain.Task
		if err := db.First(&reloaded, task.ID).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if reloaded.GrantRefCiphertext != "" || reloaded.TargetDigest != nil {
			t.Fatal("rejected preview must not bind grant reference or target digest")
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
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}

		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, "ref-expired"); !errors.Is(err, gptapplication.ErrGrantTargetMismatch) {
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
		actorA := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actorA)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actorA, "ref-ok"); err != nil {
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
		actorB := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-B", AccessVersion: 1}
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
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, "ref-ok"); err != nil {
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
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		if _, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, "ref-ok"); err != nil {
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
		actor := gptcontract.Actor{TenantID: task.TenantID, BrowserDigest: "digest-A", AccessVersion: 0}

		challenge, err := svc.StartAuthorization(ctx, *task.ParentOrderID, actor)
		if err != nil {
			t.Fatalf("start authorization failed: %v", err)
		}
		if challenge.OrderID != *task.ParentOrderID || challenge.AccessVersion != 0 || challenge.AttemptNo != 0 {
			t.Fatalf("challenge must bind order/version/attempt: %+v", challenge)
		}
		masked, err := svc.PreviewGrant(ctx, *task.ParentOrderID, actor, "ref-ok")
		if err != nil {
			t.Fatalf("preview grant failed: %v", err)
		}
		if masked.Email != "buyer@a.com" || masked.AccountID != "account-A" {
			t.Fatalf("unexpected masked target: %+v", masked)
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
}

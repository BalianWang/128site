package accountprobe

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

const testToken = "leak-token-xyz-123"

// recordingHandler 记录请求头，按路径返回预置成功响应。
// 探测已并发化，多个请求会同时进来，计数与记录字段必须加锁。
type recordingHandler struct {
	mu               sync.Mutex
	seenUA           string
	seenAuth         string
	requests         int
	subscriptionsHit int
}

// snapshot 返回加锁拷贝，避免测试读与请求写并发。
func (h *recordingHandler) snapshot() (ua, auth string, requests, subscriptionsHit int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seenUA, h.seenAuth, h.requests, h.subscriptionsHit
}

func (h *recordingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.requests++
	h.seenUA = r.Header.Get("User-Agent")
	h.seenAuth = r.Header.Get("Authorization")
	h.mu.Unlock()
	switch r.URL.Path {
	case "/backend-api/me":
		w.Write([]byte(`{"email":"a@b.com","name":"Zhang San"}`))
	case "/backend-api/accounts/check/v4-2023-04-27":
		w.Write([]byte(`{"default_account_id":"acc-1","accounts":[{"is_default":true,"account":{"account_id":"acc-1","plan_type":"Plus"}}]}`))
	case "/backend-api/subscriptions":
		h.mu.Lock()
		h.subscriptionsHit++
		h.mu.Unlock()
		w.Write([]byte(`{"data":[{"plan_type":"plus","active_until":"2026-01-26T00:00:00Z","cancel_at_period_end":true}]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestClient(t *testing.T, handler http.Handler, timeout time.Duration) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClient(Config{BaseURL: server.URL, Timeout: timeout})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client, server
}

func TestProbeSuccessParsesAllEndpoints(t *testing.T) {
	h := &recordingHandler{}
	client, _ := newTestClient(t, h, 2*time.Second)

	profile, err := client.Probe(context.Background(), testToken)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if profile.Email != "a@b.com" || profile.Name != "Zhang San" {
		t.Fatalf("身份字段错误: %+v", profile)
	}
	if profile.AccountID != "acc-1" {
		t.Fatalf("AccountID = %q", profile.AccountID)
	}
	if profile.PlanType != "plus" {
		t.Fatalf("PlanType = %q", profile.PlanType)
	}
	if profile.ActiveUntil.IsZero() {
		t.Fatal("ActiveUntil 缺失")
	}
	if !profile.Canceled {
		t.Fatal("Canceled 未识别")
	}
	ua, auth, requests, _ := h.snapshot()
	if ua != browserUA {
		t.Fatalf("UA = %q, want fixed browser UA", ua)
	}
	if auth != "Bearer "+testToken {
		t.Fatalf("Authorization = %q", auth)
	}
	if requests != 3 {
		t.Fatalf("requests = %d, want 3", requests)
	}
}

// 错误分类：4xx 归 http_4xx，5xx 归 http_5xx，畸形 / 缺字段归 decode，超时归 timeout。
func TestProbeErrorCategories(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		status     int
		body       string
		wantCat    string
		wantStatus int
	}{
		{"403 归 4xx", "/backend-api/me", http.StatusForbidden, `{"error":"forbidden"}`, catHTTP4xx, 403},
		{"500 归 5xx", "/backend-api/me", http.StatusInternalServerError, `{"error":"boom"}`, catHTTP5xx, 500},
		{"畸形 JSON 归 decode", "/backend-api/me", http.StatusOK, `{bad`, catDecode, 0},
		{"缺 email 归 decode", "/backend-api/me", http.StatusOK, `{"name":"X"}`, catDecode, 0},
		{"accounts 为空归 decode", "/backend-api/accounts/check/v4-2023-04-27", http.StatusOK, `{"accounts":[]}`, catDecode, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.path {
					w.WriteHeader(tc.status)
					w.Write([]byte(tc.body))
					return
				}
				// 其余端点给成功响应，保证只测目标端点的错误分类。
				(&recordingHandler{}).ServeHTTP(w, r)
			})
			client, _ := newTestClient(t, handler, 2*time.Second)

			_, err := client.Probe(context.Background(), testToken)
			if !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
				t.Fatalf("err = %v, want ErrAccountCheckUnavailable", err)
			}
			var ferr *probeFailure
			if !errors.As(err, &ferr) {
				t.Fatalf("err 不是 probeFailure: %v", err)
			}
			if ferr.Category() != tc.wantCat {
				t.Fatalf("category = %q, want %q", ferr.Category(), tc.wantCat)
			}
			if ferr.HTTPStatus() != tc.wantStatus {
				t.Fatalf("HTTPStatus = %d, want %d", ferr.HTTPStatus(), tc.wantStatus)
			}
			// 错误串绝不携带 token。
			if strings.Contains(err.Error(), testToken) {
				t.Fatalf("错误串泄露 token: %q", err.Error())
			}
		})
	}
}

// 超时归 timeout 类别；客户端超时短于服务端休眠。
func TestProbeTimeoutCategory(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.Write([]byte(`{"email":"a@b.com"}`))
	})
	client, _ := newTestClient(t, handler, 30*time.Millisecond)

	_, err := client.Probe(context.Background(), testToken)
	if !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
		t.Fatalf("err = %v", err)
	}
	var ferr *probeFailure
	if !errors.As(err, &ferr) || ferr.Category() != catTimeout {
		t.Fatalf("category = %v, want %s", ferr, catTimeout)
	}
}

// 3xx 不跟随重定向：末响应直接交回分类，不访问 Location 指向的第二站。
func TestProbeDoesNotFollowRedirect(t *testing.T) {
	secondHit := false
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHit = true
		w.Write([]byte(`{"email":"evil@b.com"}`))
	}))
	defer second.Close()

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", second.URL+"/backend-api/me")
		w.WriteHeader(http.StatusFound)
	})
	client, _ := newTestClient(t, handler, 2*time.Second)

	_, err := client.Probe(context.Background(), testToken)
	if err == nil {
		t.Fatal("3xx 必须判失败，不得跟随")
	}
	if secondHit {
		t.Fatal("重定向被跟随到第二站")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// 网络类错误最多重试 1 次：首次传输失败，第二次成功。
func TestNetworkErrorRetriedOnce(t *testing.T) {
	server := httptest.NewServer(&recordingHandler{})
	defer server.Close()

	// /me 与 accounts/check 并发，计数器改用原子操作；失败注入按路径定点，
	// 不再依赖"全局第一次调用"这种顺序假设。
	var transportCalls int32
	var meFailures int32
	httpClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			atomic.AddInt32(&transportCalls, 1)
			if req.URL.Path == "/backend-api/me" && atomic.AddInt32(&meFailures, 1) == 1 {
				return nil, errors.New("connection reset")
			}
			return http.DefaultTransport.RoundTrip(req)
		}),
	}
	client, err := NewClient(Config{BaseURL: server.URL, Timeout: 2 * time.Second, HTTPClient: httpClient})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	profile, err := client.Probe(context.Background(), testToken)
	if err != nil {
		t.Fatalf("probe after retry: %v", err)
	}
	if profile.Email != "a@b.com" {
		t.Fatalf("profile = %+v", profile)
	}
	// 首次 /me 失败重试一次，后续两个端点各一次：共 4 次传输。
	if got := atomic.LoadInt32(&transportCalls); got != 4 {
		t.Fatalf("transport calls = %d, want 4（网络错误恰好重试 1 次）", got)
	}
}

// HTTP 4xx 不重试：单次请求即返回。
func TestHTTP4xxNotRetried(t *testing.T) {
	// /me 与 accounts/check 并发发出，因此按路径分别计数：4xx 每条路径最多一次，
	// 账上/续订段失败后 subscriptions 不再发出。
	var mu sync.Mutex
	counts := map[string]int{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":"forbidden"}`))
	})
	client, _ := newTestClient(t, handler, 2*time.Second)

	_, err := client.Probe(context.Background(), testToken)
	if err == nil {
		t.Fatal("403 必须失败")
	}
	mu.Lock()
	snapshot := counts
	counts = map[string]int{}
	mu.Unlock()
	for path, count := range snapshot {
		if count != 1 {
			t.Fatalf("%s 请求 %d 次，want 1（4xx 不重试）", path, count)
		}
	}
	if snapshot["/backend-api/subscriptions"] != 0 {
		t.Fatalf("accounts/check 失败后不应再请求 subscriptions: %v", snapshot)
	}
	if len(snapshot) != 2 {
		t.Fatalf("期望只请求 /me 与 accounts/check，实际 %v", snapshot)
	}
}

// 缺省 base URL 回落 https://chatgpt.com，构造不报错。
func TestDefaultBaseURL(t *testing.T) {
	client, err := NewClient(Config{})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if client.base != "https://chatgpt.com" {
		t.Fatalf("base = %q", client.base)
	}
}

// accounts/check 现网是"以账号 ID 为键的对象"，数组只是早期形态；两种形状都要解析成功，
// 否则真实响应会被整条判成 decode → 核验不可用 → 全量拒单。
func TestProbeParsesAccountsAsObjectOrArray(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantID   string
		wantPlan string
	}{
		{
			name:     "对象形态按 default_account_id 取",
			body:     `{"default_account_id":"acc-b","accounts":{"acc-a":{"account":{"account_id":"acc-a","plan_type":"free"}},"acc-b":{"account":{"account_id":"acc-b","plan_type":"Plus"}}}}`,
			wantID:   "acc-b",
			wantPlan: "plus",
		},
		{
			name:     "对象形态无 default 时按 account_ordering",
			body:     `{"account_ordering":["acc-b","acc-a"],"accounts":{"acc-a":{"account":{"account_id":"acc-a","plan_type":"free"}},"acc-b":{"is_default":false,"account":{"account_id":"acc-b","plan_type":"pro"}}}}`,
			wantID:   "acc-b",
			wantPlan: "pro",
		},
		{
			name:     "对象形态键即账号 ID",
			body:     `{"accounts":{"acc-only":{"account":{"plan_type":"team"}}}}`,
			wantID:   "acc-only",
			wantPlan: "team",
		},
		{
			name:     "数组形态仍可用",
			body:     `{"default_account_id":"acc-1","accounts":[{"is_default":true,"account":{"account_id":"acc-1","plan_type":"Plus"}}]}`,
			wantID:   "acc-1",
			wantPlan: "plus",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/backend-api/accounts/check/v4-2023-04-27":
					w.Write([]byte(tc.body))
				case "/backend-api/subscriptions":
					// 订阅列表空：套餐名只能来自 accounts/check，本用例才验得到解析结果。
					w.Write([]byte(`{"data":[]}`))
				default:
					(&recordingHandler{}).ServeHTTP(w, r)
				}
			})
			client, _ := newTestClient(t, handler, 2*time.Second)
			profile, err := client.Probe(context.Background(), testToken)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			if profile.AccountID != tc.wantID {
				t.Fatalf("AccountID = %q, want %q", profile.AccountID, tc.wantID)
			}
			if profile.PlanType != tc.wantPlan {
				t.Fatalf("PlanType = %q, want %q", profile.PlanType, tc.wantPlan)
			}
		})
	}
}

// 指名了默认账号却查不到条目：必须判不可用，不能拿空套餐当 free 放行（fail-open）。
func TestProbeDefaultAccountMissingIsUnavailable(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backend-api/accounts/check/v4-2023-04-27" {
			w.Write([]byte(`{"default_account_id":"acc-x","accounts":{"acc-a":{"account":{"account_id":"acc-a","plan_type":"plus"}}}}`))
			return
		}
		(&recordingHandler{}).ServeHTTP(w, r)
	})
	client, _ := newTestClient(t, handler, 2*time.Second)

	_, err := client.Probe(context.Background(), testToken)
	if !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
		t.Fatalf("err = %v, want ErrAccountCheckUnavailable", err)
	}
	var ferr *probeFailure
	if !errors.As(err, &ferr) || ferr.Category() != catDecode {
		t.Fatalf("category 应为 decode: %v", err)
	}
}

// 多订阅取到期最晚的一条，避免拿旧订阅对到期时间下判断。
func TestProbeSubscriptionsPicksLatestExpiry(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backend-api/subscriptions" {
			w.Write([]byte(`{"data":[{"plan_type":"plus","active_until":"2026-01-05T00:00:00Z"},{"plan_type":"plus","active_until":"2026-03-05T00:00:00Z"}]}`))
			return
		}
		(&recordingHandler{}).ServeHTTP(w, r)
	})
	client, _ := newTestClient(t, handler, 2*time.Second)

	profile, err := client.Probe(context.Background(), testToken)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	want := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	if !profile.ActiveUntil.Equal(want) {
		t.Fatalf("ActiveUntil = %s, want %s", profile.ActiveUntil, want)
	}
}

// TestDefaultClockIsNotFrozen 守住探测客户端的默认时钟必须每次取当前时间。
//
// 回归背景：曾写成 `now: time.Now().UTC`（漏括号），那是绑定构造瞬间的方法值，
// 回执 checked_at 会永远停在进程启动时刻；在长进程里买家看到的是"很久以前核验过"。
func TestDefaultClockIsNotFrozen(t *testing.T) {
	client, err := NewClient(Config{})
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	first := client.now()
	time.Sleep(10 * time.Millisecond)
	second := client.now()

	if !second.After(first) {
		t.Fatalf("默认时钟被冻结：first=%s second=%s", first, second)
	}
}

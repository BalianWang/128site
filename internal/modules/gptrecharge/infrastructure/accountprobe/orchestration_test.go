package accountprobe

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/dujiao-next/internal/logger"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// ---------------------------------------------------------------- 并行编排

// parallelProbeHandler 用屏障证明 /me 与 accounts/check 是并发而非排队：
// 两个请求都到齐才放行，串行实现会因等不到第二个请求而超时。
type parallelProbeHandler struct {
	mu     sync.Mutex
	seen   map[string]bool
	both   chan struct{}
	once   sync.Once
	arrive chan struct{}
}

func newParallelProbeHandler() *parallelProbeHandler {
	return &parallelProbeHandler{seen: map[string]bool{}, both: make(chan struct{}), arrive: make(chan struct{}, 2)}
}

func (h *parallelProbeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch path {
	case "/backend-api/me", "/backend-api/accounts/check/v4-2023-04-27":
		h.mu.Lock()
		h.seen[path] = true
		ready := h.seen["/backend-api/me"] && h.seen["/backend-api/accounts/check/v4-2023-04-27"]
		h.mu.Unlock()
		h.arrive <- struct{}{}
		if ready {
			h.once.Do(func() { close(h.both) })
		}
		select {
		case <-h.both:
		case <-time.After(2 * time.Second):
			// 串行实现才会走到这里：让该请求失败，测试据此报错。
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		if path == "/backend-api/me" {
			w.Write([]byte(`{"email":"a@b.com","name":"N"}`))
			return
		}
		w.Write([]byte(`{"default_account_id":"acc-1","accounts":[{"is_default":true,"account":{"account_id":"acc-1","plan_type":"plus"}}]}`))
	case "/backend-api/subscriptions":
		w.Write([]byte(`{"data":[{"plan_type":"plus","active_until":"2099-01-01T00:00:00Z"}]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestProbeIssuesMeAndAccountsCheckConcurrently(t *testing.T) {
	client, _ := newTestClient(t, newParallelProbeHandler(), 5*time.Second)
	profile, err := client.Probe(context.Background(), testToken)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if profile.PlanType != "plus" || profile.AccountID != "acc-1" {
		t.Fatalf("profile = %+v", profile)
	}
}

// TestProbeSubscriptionsNeedsOnlyAccountsCheck 证明 subscriptions 只依赖 accounts/check：
// /me 故意慢，subscriptions 仍必须在 accounts/check 返回后立刻发出，不等 /me 结束。
func TestProbeSubscriptionsNeedsOnlyAccountsCheck(t *testing.T) {
	var (
		mu              sync.Mutex
		subscriptionsAt time.Time
		meDoneAt        time.Time
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/me":
			time.Sleep(300 * time.Millisecond)
			mu.Lock()
			meDoneAt = time.Now()
			mu.Unlock()
			w.Write([]byte(`{"email":"a@b.com","name":"N"}`))
		case "/backend-api/accounts/check/v4-2023-04-27":
			w.Write([]byte(`{"default_account_id":"acc-1","accounts":[{"is_default":true,"account":{"account_id":"acc-1","plan_type":"plus"}}]}`))
		case "/backend-api/subscriptions":
			mu.Lock()
			subscriptionsAt = time.Now()
			mu.Unlock()
			w.Write([]byte(`{"data":[{"plan_type":"plus","active_until":"2099-01-01T00:00:00Z"}]}`))
		}
	})
	client, _ := newTestClient(t, handler, 5*time.Second)
	if _, err := client.Probe(context.Background(), testToken); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if subscriptionsAt.IsZero() || meDoneAt.IsZero() {
		t.Fatal("三端未都被调用")
	}
	if !subscriptionsAt.Before(meDoneAt) {
		t.Fatalf("subscriptions 等到 /me 之后才发出（subs=%v me=%v），未做到依赖即发", subscriptionsAt, meDoneAt)
	}
}

// ---------------------------------------------------------------- 形状兼容

func TestParseSubscriptionsShapes(t *testing.T) {
	const (
		until = "2099-01-01T00:00:00Z"
		past  = "2020-01-01T00:00:00Z"
	)
	entry := func(fields string) string {
		return `{"plan_type":"plus","active_until":` + strconv.Quote(until) + fields + "}"
	}
	cases := []struct {
		name       string
		body       string
		wantPlan   string
		wantActive bool
		wantCancel bool
		wantLookup gptcontract.SubscriptionLookup
		wantErr    bool
	}{
		{name: "顶层数组", body: "[" + entry("") + "]", wantPlan: "plus", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "data 数组", body: `{"data":[` + entry("") + "]}", wantPlan: "plus", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "subscriptions 数组", body: `{"subscriptions":[` + entry("") + "]}", wantPlan: "plus", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "单对象 subscription", body: `{"subscription":` + entry("") + "}", wantPlan: "plus", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "嵌套 data.subscriptions", body: `{"data":{"subscriptions":[` + entry("") + "]}}", wantPlan: "plus", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "data 单对象", body: `{"data":` + entry("") + "}", wantPlan: "plus", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "以 id 为键", body: `{"sub_a":` + entry("") + "}", wantPlan: "plus", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "对象本身即条目", body: entry(""), wantPlan: "plus", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "字段别名 current_period_end", body: `{"data":[{"plan":"pro","current_period_end":` + strconv.Quote(until) + "}]}", wantPlan: "pro", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "已取消仍有效", body: `{"data":[` + entry(`,"will_renew":false`) + "]}", wantPlan: "plus", wantActive: true, wantCancel: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		{name: "多订阅取最晚", body: `{"data":[{"plan_type":"plus","active_until":` + strconv.Quote(past) + "}," + entry("") + "]}", wantPlan: "plus", wantActive: true, wantLookup: gptcontract.SubscriptionLookupRecords},
		// 空容器一律是"明确没有订阅记录"（absent），不是"读不到"，也不是错误。
		{name: "空数组", body: `[]`, wantPlan: "free", wantLookup: gptcontract.SubscriptionLookupAbsent},
		{name: "data 空数组沿用套餐", body: `{"data":[]}`, wantPlan: "free", wantLookup: gptcontract.SubscriptionLookupAbsent},
		{name: "subscriptions 空数组", body: `{"subscriptions":[]}`, wantPlan: "free", wantLookup: gptcontract.SubscriptionLookupAbsent},
		{name: "null 容器沿用套餐", body: `{"data":null}`, wantPlan: "free", wantLookup: gptcontract.SubscriptionLookupAbsent},
		{name: "顶层 null", body: `null`, wantPlan: "free", wantLookup: gptcontract.SubscriptionLookupAbsent},
		{name: "空对象沿用套餐", body: `{}`, wantPlan: "free", wantLookup: gptcontract.SubscriptionLookupAbsent},
		{name: "不认识的形状判错", body: `{"unexpected":{"foo":"bar"}}`, wantErr: true},
		// 泛化信封（只有 status）不得被当成"已识别且没有订阅"，否则就是窄条件 fail-open。
		{name: "泛化 status 信封判错", body: `{"status":"success","message":"ok"}`, wantErr: true},
		{name: "仅 status 的单对象判错", body: `{"status":"active"}`, wantErr: true},
		{name: "非 JSON 判错", body: "<html>oops</html>", wantErr: true},
		{name: "空响应判错", body: "  ", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, activeUntil, canceled, lookup, err := parseSubscriptions([]byte(tc.body), "free")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("形状不认识时必须报错，实际 plan=%q until=%v lookup=%q", plan, activeUntil, lookup)
				}
				var failure *probeFailure
				if !errors.As(err, &failure) || failure.Category() != catDecode {
					t.Fatalf("期望 catDecode，实际 %v", err)
				}
				if !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
					t.Fatalf("必须包成 ErrAccountCheckUnavailable，实际 %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if plan != tc.wantPlan {
				t.Fatalf("plan = %q, want %q", plan, tc.wantPlan)
			}
			if gotActive := !activeUntil.IsZero(); gotActive != tc.wantActive {
				t.Fatalf("active = %v (%v), want %v", gotActive, activeUntil, tc.wantActive)
			}
			if canceled != tc.wantCancel {
				t.Fatalf("canceled = %v, want %v", canceled, tc.wantCancel)
			}
			if lookup != tc.wantLookup {
				t.Fatalf("lookup = %q, want %q", lookup, tc.wantLookup)
			}
		})
	}
}

// ---------------------------------------------------------------- 诊断脱敏

func TestSummarizeBodyNeverLeaksValues(t *testing.T) {
	const token = "secret-access-token-value"
	const email = "buyer@example.com"
	bodies := [][]byte{
		[]byte(`{"email":"` + email + `","access_token":"` + token + `","authorization":"Bearer ` + token + `","data":[{"plan_type":"plus"}]}`),
		[]byte("not json at all " + token),
		nil,
		[]byte(`[]`),
	}
	for _, body := range bodies {
		keys, shape, _ := summarizeBody(body)
		got := strings.Join(keys, ",") + "|" + shape
		for _, banned := range []string{token, email, "Bearer", "plus", "@"} {
			if strings.Contains(got, banned) {
				t.Fatalf("诊断摘要泄漏 %q: %q", banned, got)
			}
		}
	}
}

func TestSummarizeBodyReportsKeysAndSizes(t *testing.T) {
	keys, shape, _ := summarizeBody([]byte(`{"email":"x","data":[1,2,3],"accounts":{"a":1,"b":2},"default_account_id":"acc-1"}`))
	joined := strings.Join(keys, ",")
	if joined != "accounts,data,default_account_id,email" {
		t.Fatalf("顶层键名未按字母序完整输出: %q", joined)
	}
	for _, want := range []string{"accounts:object:2", "data:array:3", "default_account_id:scalar"} {
		if !strings.Contains(shape, want) {
			t.Fatalf("形状缺少 %q: %q", want, shape)
		}
	}
	if strings.Contains(shape, "acc-1") || strings.Contains(joined, "acc-1") {
		t.Fatalf("摘要泄漏了取值: keys=%q shape=%q", joined, shape)
	}
	if _, topShape, count := summarizeBody([]byte(`[1,2]`)); topShape != "top_array" || count != 2 {
		t.Fatalf("顶层数组形状/长度错误: shape=%q count=%d", topShape, count)
	}
	if _, badShape, _ := summarizeBody([]byte(`<html>`)); badShape != "unparsed" {
		t.Fatalf("不可解析响应应记 unparsed，实际 %q", badShape)
	}
}

// TestLogStageEmitsControlledFields 校验诊断事件只含受控字段，且不含响应原文或密钥。
func TestLogStageEmitsControlledFields(t *testing.T) {
	buf := &lockedBuffer{}
	restore := swapLogger(buf)
	defer restore()

	logStage(stageDiag{
		stage:   stageSubscriptions,
		err:     newProbeFailure(catHTTP4xx, 404),
		elapsed: 12 * time.Millisecond,
		body:    []byte(`{"subscribe_hint":"upgrade","email":"leak@example.com"}`),
		status:  404,
	})

	line := buf.String()
	for _, want := range []string{
		`"message":"` + eventProbeDiag + `"`,
		`"stage":"subscriptions"`,
		`"ok":false`,
		`"http_status":404`,
		`"error":"` + catHTTP4xx + `"`,
		`"top_keys":"email,subscribe_hint"`,
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("缺少字段 %q: %q", want, line)
		}
	}
	for _, banned := range []string{"leak@example.com", "upgrade", testToken, "leak-token"} {
		if strings.Contains(line, banned) {
			t.Fatalf("日志泄漏 %q: %q", banned, line)
		}
	}
}

// lockedBuffer 是并发安全的日志缓冲：探测已并发，多个 goroutine 会同时写日志。
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Sync() error { return nil }

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// swapLogger 让全局 logger 输出重定向到 buf；返回恢复函数。
func swapLogger(buf *lockedBuffer) func() {
	previous := logger.L
	// 与生产 encoder 对齐（message 键），否则测试会通过而线上 grep 不到。
	encoderConfig := zap.NewProductionEncoderConfig()
	encoderConfig.TimeKey = "time"
	encoderConfig.MessageKey = "message"
	encoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	encoderConfig.EncodeLevel = zapcore.LowercaseLevelEncoder
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(encoderConfig),
		zapcore.AddSync(buf),
		zapcore.DebugLevel,
	)
	logger.L = zap.New(core)
	return func() { logger.L = previous }
}

// ---------------------------------------------------------------- 失败路径不回退

// probeStub 用固定响应模拟上游三端点，让"真实响应样本 → 探测结论"可直接断言。
// /me 恒 200；accounts/check 与 subscriptions 按用例给状态码与响应体（线上原样片段）。
type probeStub struct {
	accountsStatus int
	accountsPlan   string
	subsStatus     int
	subsBody       string
	subsDelay      time.Duration
}

func (s probeStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/backend-api/me":
		w.Write([]byte(`{"email":"buyer@example.com","name":"Balian"}`))
	case "/backend-api/accounts/check/v4-2023-04-27":
		if s.accountsStatus != 0 && s.accountsStatus != http.StatusOK {
			w.WriteHeader(s.accountsStatus)
			w.Write([]byte(`{"detail":"Not Found"}`))
			return
		}
		plan := s.accountsPlan
		if plan == "" {
			plan = "free"
		}
		w.Write([]byte(`{"default_account_id":"acc-1","accounts":[{"is_default":true,"account":{"account_id":"acc-1","plan_type":"` + plan + `"}}]}`))
	case "/backend-api/subscriptions":
		if s.subsDelay > 0 {
			select {
			case <-time.After(s.subsDelay):
			case <-r.Context().Done():
				return
			}
		}
		if s.subsStatus != 0 && s.subsStatus != http.StatusOK {
			w.WriteHeader(s.subsStatus)
			w.Write([]byte(s.subsBody))
			return
		}
		w.Write([]byte(s.subsBody))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestProbeSubscriptionPresenceFromRealSamples 钉住"订阅段结论"的传输层口径：
// 404 与空容器是**明确的没有记录**（absent，探测成功），只有网络 / 超时 / 5xx /
// 认不出的形状才是 read 不到（失败）。线上 Free 账号的 404 {"detail":"Not Found"}
// 曾经被当成整体失败，直接导致 free 账号永远判不可用。
func TestProbeSubscriptionPresenceFromRealSamples(t *testing.T) {
	cases := []struct {
		name        string
		stub        probeStub
		wantLookup  gptcontract.SubscriptionLookup
		wantPlan    string
		wantErrCat  string
		wantErrCode int
	}{
		{
			name:       "free + 404 detail（线上 Free 账号原样）",
			stub:       probeStub{subsStatus: http.StatusNotFound, subsBody: `{"detail":"Not Found"}`},
			wantLookup: gptcontract.SubscriptionLookupAbsent,
			wantPlan:   "free",
		},
		{
			name:       "free + subscriptions 空数组",
			stub:       probeStub{subsBody: `{"subscriptions":[]}`},
			wantLookup: gptcontract.SubscriptionLookupAbsent,
			wantPlan:   "free",
		},
		{
			name:       "free + 空对象",
			stub:       probeStub{subsBody: `{}`},
			wantLookup: gptcontract.SubscriptionLookupAbsent,
			wantPlan:   "free",
		},
		{
			name:       "free + null",
			stub:       probeStub{subsBody: `null`},
			wantLookup: gptcontract.SubscriptionLookupAbsent,
			wantPlan:   "free",
		},
		{
			name:       "free + data:null",
			stub:       probeStub{subsBody: `{"data":null}`},
			wantLookup: gptcontract.SubscriptionLookupAbsent,
			wantPlan:   "free",
		},
		{
			name: "plus + 404（有记录的套餐却说没有记录）",
			stub: probeStub{accountsPlan: "plus", subsStatus: http.StatusNotFound,
				subsBody: `{"detail":"Not Found"}`},
			wantLookup: gptcontract.SubscriptionLookupAbsent,
			wantPlan:   "plus",
		},
		{
			name:       "plus + 顶层裸订阅对象（线上 Plus 账号原样）",
			stub:       probeStub{accountsPlan: "plus", subsBody: `{"id":"sub_1","plan_type":"plus","active_until":"2099-01-18T00:00:00Z","is_active":true}`},
			wantLookup: gptcontract.SubscriptionLookupRecords,
			wantPlan:   "plus",
		},
		{
			name:       "free + 500",
			stub:       probeStub{subsStatus: http.StatusInternalServerError, subsBody: `{"error":"boom"}`},
			wantErrCat: catHTTP5xx,
		},
		{
			name:       "free + 泛化信封（认不出的形状）",
			stub:       probeStub{subsBody: `{"status":"success"}`},
			wantErrCat: catDecode,
		},
		{
			name:       "free + 非 JSON",
			stub:       probeStub{subsBody: `<html>oops</html>`},
			wantErrCat: catDecode,
		},
		{
			name:        "accounts/check 404 仍是硬失败（不因订阅段规则放宽）",
			stub:        probeStub{accountsStatus: http.StatusNotFound, subsStatus: http.StatusNotFound, subsBody: `{"detail":"Not Found"}`},
			wantErrCat:  catHTTP4xx,
			wantErrCode: http.StatusNotFound,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newTestClient(t, tc.stub, 2*time.Second)
			profile, err := client.Probe(context.Background(), testToken)
			if tc.wantErrCat == "" {
				if err != nil {
					t.Fatalf("这类响应必须能判定，不该报错: %v", err)
				}
				if profile.SubscriptionLookup != tc.wantLookup {
					t.Fatalf("lookup = %q, want %q", profile.SubscriptionLookup, tc.wantLookup)
				}
				if profile.PlanType != tc.wantPlan {
					t.Fatalf("plan = %q, want %q", profile.PlanType, tc.wantPlan)
				}
				if tc.wantLookup == gptcontract.SubscriptionLookupAbsent && !profile.ActiveUntil.IsZero() {
					t.Fatalf("无记录时不该有到期时间: %v", profile.ActiveUntil)
				}
				return
			}
			if err == nil {
				t.Fatalf("必须报错，实际 profile=%+v", profile)
			}
			var failure *probeFailure
			if !errors.As(err, &failure) || failure.Category() != tc.wantErrCat {
				t.Fatalf("期望类别 %q，实际 %v", tc.wantErrCat, err)
			}
			if tc.wantErrCode != 0 && failure.HTTPStatus() != tc.wantErrCode {
				t.Fatalf("期望状态码 %d，实际 %d", tc.wantErrCode, failure.HTTPStatus())
			}
			if !errors.Is(err, gptcontract.ErrAccountCheckUnavailable) {
				t.Fatalf("失败必须包成 ErrAccountCheckUnavailable，实际 %v", err)
			}
			// 已读到的套餐仍随部分 profile 回传（卡片展示用），但调用方必须按 err 判不可用。
			if tc.stub.accountsStatus == 0 && profile.PlanType == "" {
				t.Fatalf("部分 profile 丢了已解析套餐: %+v", profile)
			}
		})
	}
}

// TestProbeSubscriptionTimeoutStaysUnavailable 钉住"超时仍是读不到"：
// 订阅段超时不得降级成 absent，否则上游抖动时会静默放行全量买家。
func TestProbeSubscriptionTimeoutStaysUnavailable(t *testing.T) {
	stub := probeStub{subsBody: `{"subscriptions":[]}`, subsDelay: 400 * time.Millisecond}
	client, _ := newTestClient(t, stub, 100*time.Millisecond)
	profile, err := client.Probe(context.Background(), testToken)
	if err == nil {
		t.Fatalf("订阅段超时必须报错，实际 profile=%+v", profile)
	}
	var failure *probeFailure
	if !errors.As(err, &failure) || failure.Category() != catTimeout {
		t.Fatalf("期望 catTimeout，实际 %v", err)
	}
	if profile.SubscriptionLookup != gptcontract.SubscriptionLookupUnset {
		t.Fatalf("超时不得产出结论类别: %q", profile.SubscriptionLookup)
	}
}

// TestProbeMeFailureReportsMe 校验两段并发后失败原因按 /me 优先，便于日志定位。
func TestProbeMeFailureReportsMe(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/me":
			w.WriteHeader(http.StatusUnauthorized)
		case "/backend-api/accounts/check/v4-2023-04-27":
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	client, _ := newTestClient(t, handler, 2*time.Second)
	if _, err := client.Probe(context.Background(), testToken); err == nil {
		t.Fatal("必须报错")
	} else {
		var failure *probeFailure
		if !errors.As(err, &failure) || failure.HTTPStatus() != 401 {
			t.Fatalf("应优先报 /me 的 401，实际 %v", err)
		}
	}
}

// TestProbeRejectsEmptyToken 保证空 token 不发请求。
func TestProbeRejectsEmptyToken(t *testing.T) {
	hits := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ })
	client, _ := newTestClient(t, handler, time.Second)
	if _, err := client.Probe(context.Background(), "   "); err == nil {
		t.Fatal("空 token 必须报错")
	}
	if hits != 0 {
		t.Fatalf("空 token 不应发请求，实际 %d 次", hits)
	}
}

// TestDiagnosticsSubscriptionAbsenceIsLogged 守住"404 也留下完整形状证据"：
// 这是线上定因的唯一依据（http_status=404 + top_keys=detail + absent=true），
// 且日志不得出现响应原文。
func TestDiagnosticsSubscriptionAbsenceIsLogged(t *testing.T) {
	buf := &lockedBuffer{}
	restore := swapLogger(buf)
	defer restore()

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/me":
			w.Write([]byte(`{"email":"a@b.com"}`))
		case "/backend-api/accounts/check/v4-2023-04-27":
			w.Write([]byte(`{"default_account_id":"acc-1","accounts":[{"is_default":true,"account":{"account_id":"acc-1","plan_type":"free"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"detail":"Not Found","hint":"x"}`))
		}
	})
	client, _ := newTestClient(t, handler, 2*time.Second)
	if _, err := client.Probe(context.Background(), testToken); err != nil {
		t.Fatalf("free 账号的 404 必须能判定，不该报错: %v", err)
	}
	line := buf.String()
	if !strings.Contains(line, `"stage":"subscriptions"`) {
		t.Fatalf("缺少 subscriptions 诊断: %q", line)
	}
	if !strings.Contains(line, `"top_keys":"detail,hint"`) {
		t.Fatalf("404 时应记录响应顶层键名: %q", line)
	}
	// ok=true（这是业务结论不是故障）+ http_status=404 + absent=true 三者必须同时在，
	// 运维据此一眼区分"没有订阅记录"与"读不到订阅"。
	for _, want := range []string{`"ok":true`, `"http_status":404`, `"absent":true`} {
		if !strings.Contains(line, want) {
			t.Fatalf("缺少字段 %q: %q", want, line)
		}
	}
	if strings.Contains(line, "Not Found") {
		t.Fatalf("诊断泄漏响应原文: %q", line)
	}
}

// TestProbeTotalLatencyBoundedByBudget 守住总耗时上界：上游整段不响应时，
// Probe 必须在 4×Timeout 内返回超时，而不是挂到调用方放弃。
func TestProbeTotalLatencyBoundedByBudget(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)

	timeout := 100 * time.Millisecond
	client, err := NewClient(Config{BaseURL: server.URL, Timeout: timeout})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	started := time.Now()
	if _, err := client.Probe(context.Background(), testToken); err == nil {
		t.Fatal("整段不响应必须报错")
	}
	if elapsed := time.Since(started); elapsed > 4*timeout+500*time.Millisecond {
		t.Fatalf("总耗时 %v 超出上界 4×Timeout=%v", elapsed, 4*timeout)
	}
}

// TestProbeRespectsShorterCallerDeadline 校验调用方更紧的 ctx 优先。
func TestProbeRespectsShorterCallerDeadline(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)

	client, err := NewClient(Config{BaseURL: server.URL, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := client.Probe(ctx, testToken); err == nil {
		t.Fatal("调用方 deadline 到点必须报错")
	}
}

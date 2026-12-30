package merchant

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// TestMockContract 对本地 Merchant Mock Worker 跑真实 HTTP 契约集成测试。
//
// 运行前提（CI 的 mock-contract job 会自动准备）：
//
//	MOCK_MERCHANT_URL=http://127.0.0.1:8787
//	MOCK_MERCHANT_API_KEY=test-mock-key
//
// 未设置环境变量时默认 skip；设置 MOCK_CONTRACT_REQUIRED=1 时缺变量直接失败，
// 避免 CI 在 Mock 未启动时静默跳过契约闸门。
// withMerchantAPIPrefix 把仅含 origin 的本地地址规范化为商户 API 根
// （/api/v1）；已带路径（如 /api/v1）时原样返回，解析失败也原样返回，
// 由后续 newLoopbackClient 给出明确错误。
func withMerchantAPIPrefix(raw string) string {
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return strings.TrimRight(raw, "/")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/api/v1"
		return u.String()
	}
	return strings.TrimRight(raw, "/")
}

func TestMockContract(t *testing.T) {
	baseURL := strings.TrimSpace(os.Getenv("MOCK_MERCHANT_URL"))
	apiKey := strings.TrimSpace(os.Getenv("MOCK_MERCHANT_API_KEY"))
	required := os.Getenv("MOCK_CONTRACT_REQUIRED") == "1"

	// Worker 的商户接口挂在固定前缀 /api/v1 下（Go 客户端只拼 /third-party/...）。
	// CI/本地通常只给 origin（http://127.0.0.1:8787），这里在根路径时补齐该前缀；
	// 已显式带 /api/v1 时保持不变。
	baseURL = withMerchantAPIPrefix(baseURL)

	if baseURL == "" || apiKey == "" {
		msg := "跳过 Mock 契约测试：需要 MOCK_MERCHANT_URL 与 MOCK_MERCHANT_API_KEY"
		if required {
			t.Fatalf("MOCK_CONTRACT_REQUIRED=1 但缺少 Mock 连接配置；%s", msg)
		}
		t.Skip(msg)
	}

	client, err := newLoopbackClient(Config{
		BaseURL:         baseURL,
		APIKey:          apiKey,
		ContractVersion: "mock-contract-test-v1",
		Timeout:         15 * time.Second,
	})
	if err != nil {
		if required {
			t.Fatalf("Mock 契约客户端构造失败（仅允许本地回环 HTTP）：%v", err)
		}
		t.Skipf("Mock 契约客户端构造失败：%v", err)
	}

	ctx := context.Background()
	const testEmail = "contract-test@example.invalid"
	const testAccount = "contract-account-001"

	// 持久化的本地 Mock DO 会保留 CDK 占用与幂等记录；固定的卡号/幂等键在重复运行时
	// 会命中“已消费”或“幂等回放”，使首次 201 等断言不稳定。这里为每次测试进程生成运行级
	// 唯一种子：
	//   - 幂等键追加十六进制后缀（保持 [A-Za-z0-9_-] 字符集）；
	//   - CDK 仅替换末尾数字序号，因为 Worker 的场景识别正则要求
	//     `PREFIX-MOCK-<SCENARIO>-<digits>` 且以数字结尾，不能在尾部追加字母。
	// 同一原始值在本进程内映射到同一结果，以保留“同键同卡回放/冲突/补交”等用例的复用关系。
	runSeedHex := fmt.Sprintf("%x", time.Now().UnixNano())
	runSeedMod := time.Now().UnixNano() % 1_000_000_000
	idemOnce := make(map[string]string)
	cdkOnce := make(map[string]string)
	var cdkCounter int64
	uniqueIdempotencyKey := func(base string) string {
		if base == "" {
			return base
		}
		if v, ok := idemOnce[base]; ok {
			return v
		}
		v := base + "-r" + runSeedHex
		idemOnce[base] = v
		return v
	}
	uniqueCardKey := func(base string) string {
		if base == "" {
			return base
		}
		if v, ok := cdkOnce[base]; ok {
			return v
		}
		// 末尾数字段替换为“运行种子(9 位)*100 + 进程内自增序号”，既唯一又保持纯数字结尾。
		lastDash := strings.LastIndex(base, "-")
		prefix := base
		if lastDash >= 0 {
			prefix = base[:lastDash]
		}
		cdkCounter++
		serial := runSeedMod*100 + cdkCounter
		v := fmt.Sprintf("%s-%d", prefix, serial)
		cdkOnce[base] = v
		return v
	}

	// validAccessToken 构造仅含合法 exp/iat 的三段式 JWT；Mock 不校验签名，
	// 这里只满足其结构与时间戳校验，不使用任何真实凭据。
	validAccessToken := func() string {
		now := time.Now().Unix()
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
		payload := base64.RawURLEncoding.EncodeToString(
			[]byte(fmt.Sprintf(`{"sub":"contract-test","exp":%d,"iat":%d}`, now+3600, now-60)),
		)
		return header + "." + payload + ".signature"
	}
	expiredAccessToken := func() string {
		now := time.Now().Unix()
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
		payload := base64.RawURLEncoding.EncodeToString(
			[]byte(fmt.Sprintf(`{"sub":"contract-test","exp":%d,"iat":%d}`, now-60, now-7200)),
		)
		return header + "." + payload + ".signature"
	}

	type createOptions struct {
		idempotencyKey string
		cardKey        string
		accessToken    string
		sessionToken   string
		email          string
		accountID      string
	}

	createBody := func(o createOptions) map[string]any {
		email := o.email
		if email == "" {
			email = testEmail
		}
		accountID := o.accountID
		if accountID == "" {
			accountID = testAccount
		}
		token := map[string]any{
			"user":    map[string]string{"email": email},
			"account": map[string]string{"id": accountID},
		}
		if o.accessToken != "" {
			token["accessToken"] = o.accessToken
		}
		if o.sessionToken != "" {
			token["sessionToken"] = o.sessionToken
		}
		return map[string]any{
			"orderType": "card_key",
			"cardKey":   o.cardKey,
			"token":     token,
		}
	}

	// rawCreate 走真实 HTTP，返回精确状态码与业务码；不打印请求体/密钥。
	rawCreate := func(t *testing.T, o createOptions) (int, int, map[string]any) {
		t.Helper()
		// 每次测试进程使用唯一 CDK/幂等键；同一逻辑值在本进程内保持不变，以支持回放。
		o.idempotencyKey = uniqueIdempotencyKey(o.idempotencyKey)
		o.cardKey = uniqueCardKey(o.cardKey)
		body, err := json.Marshal(createBody(o))
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			client.baseURL+"/third-party/orders/direct", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-API-Key", client.apiKey)
		if o.idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", o.idempotencyKey)
		}

		resp, err := client.http.Do(req)
		if err != nil {
			t.Fatalf("http request failed: %v", err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		var envelope map[string]any
		_ = json.Unmarshal(raw, &envelope)
		code := 0
		if v, ok := envelope["code"].(float64); ok {
			code = int(v)
		}
		return resp.StatusCode, code, envelope
	}

	t.Run("create_returns_201", func(t *testing.T) {
		status, code, env := rawCreate(t, createOptions{
			idempotencyKey: "contract-create-201",
			cardKey:        "MOCK001-MOCK-SUCCESS-0001",
			accessToken:    validAccessToken(),
			sessionToken:   "contract-session-0001",
		})
		if status != http.StatusCreated || code != 0 {
			t.Fatalf("want 201/code=0, got status=%d code=%d", status, code)
		}
		data, _ := env["data"].(map[string]any)
		if data == nil || data["order_no"] == "" {
			t.Fatal("success envelope missing order_no")
		}
	})

	t.Run("idempotent_replay_returns_200_same_order", func(t *testing.T) {
		opts := createOptions{
			idempotencyKey: "contract-idem-replay",
			cardKey:        "MOCK001-MOCK-SUCCESS-0002",
			accessToken:    validAccessToken(),
			sessionToken:   "contract-session-0002",
		}
		s1, c1, e1 := rawCreate(t, opts)
		if s1 != http.StatusCreated || c1 != 0 {
			t.Fatalf("first create: status=%d code=%d", s1, c1)
		}
		first, _ := e1["data"].(map[string]any)
		firstNo, _ := first["order_no"].(string)

		s2, c2, e2 := rawCreate(t, opts)
		if s2 != http.StatusOK || c2 != 0 {
			t.Fatalf("replay want 200/code=0, got status=%d code=%d", s2, c2)
		}
		second, _ := e2["data"].(map[string]any)
		if secondNo, _ := second["order_no"].(string); secondNo != firstNo || firstNo == "" {
			t.Fatalf("idempotent replay order mismatch: first=%q second=%q", firstNo, secondNo)
		}
	})

	t.Run("same_key_different_hash_returns_40904", func(t *testing.T) {
		key := "contract-conflict-40904"
		s1, c1, _ := rawCreate(t, createOptions{
			idempotencyKey: key,
			cardKey:        "MOCK001-MOCK-SUCCESS-0003",
			accessToken:    validAccessToken(),
			sessionToken:   "contract-session-0003a",
		})
		if s1 != http.StatusCreated || c1 != 0 {
			t.Fatalf("seed create: status=%d code=%d", s1, c1)
		}

		s2, c2, _ := rawCreate(t, createOptions{
			idempotencyKey: key,
			cardKey:        "MOCK001-MOCK-SUCCESS-0004", // 不同请求体哈希
			accessToken:    validAccessToken(),
			sessionToken:   "contract-session-0003b",
		})
		if s2 != http.StatusConflict || c2 != 40904 {
			t.Fatalf("want 409/40904, got status=%d code=%d", s2, c2)
		}
	})

	t.Run("rejected_create_does_not_consume_idempotency_and_token_supplement_succeeds", func(t *testing.T) {
		key := "contract-supplement-key"
		card := "MOCK001-SUPPLEMENT-0001"

		// 首次：过期 access token，业务/结构拒绝；拒绝不得写幂等记录或占用卡密。
		s1, c1, _ := rawCreate(t, createOptions{
			idempotencyKey: key,
			cardKey:        card,
			accessToken:    expiredAccessToken(),
			sessionToken:   "contract-session-expired",
		})
		if s1 < 400 || s1 >= 500 {
			t.Fatalf("want 4xx rejection, got status=%d code=%d", s1, c1)
		}

		// 同幂等键、同卡密、补交有效 token：因首次未占用幂等/卡密，应正常 201。
		s2, c2, e2 := rawCreate(t, createOptions{
			idempotencyKey: key,
			cardKey:        card,
			accessToken:    validAccessToken(),
			sessionToken:   "contract-session-supplemented",
		})
		if s2 != http.StatusCreated || c2 != 0 {
			t.Fatalf("supplement create want 201/0, got status=%d code=%d", s2, c2)
		}
		data, _ := e2["data"].(map[string]any)
		if data["order_no"] == "" {
			t.Fatal("supplement success missing order_no")
		}
	})

	t.Run("merchant_disabled_returns_40301", func(t *testing.T) {
		_, err := client.Create(ctx, gptcontract.CreateInput{
			MerchantID:     "mock-contract-test",
			IdempotencyKey: uniqueIdempotencyKey("contract-40301-typed"),
			CardKey:        uniqueCardKey("MOCK001-MOCK-CREATE_MERCHANT_DISABLED-0002"),
			Email:          testEmail,
			AccountID:      testAccount,
			AccessToken:    validAccessToken(),
			SessionToken:   "contract-session-40301b",
		})
		var mf *gptcontract.MerchantFailure
		if !errors.As(err, &mf) {
			t.Fatalf("want MerchantFailure, got %T: %v", err, err)
		}
		if mf.HTTPStatus != http.StatusForbidden || mf.Code != 40301 {
			t.Fatalf("want 403/40301, got http=%d code=%d", mf.HTTPStatus, mf.Code)
		}
	})

	t.Run("rate_limited_returns_42902_with_retry_after", func(t *testing.T) {
		_, err := client.Create(ctx, gptcontract.CreateInput{
			MerchantID:     "mock-contract-test",
			IdempotencyKey: uniqueIdempotencyKey("contract-42902"),
			CardKey:        uniqueCardKey("MOCK001-MOCK-CREATE_RATE_LIMITED-0001"),
			Email:          testEmail,
			AccountID:      testAccount,
			AccessToken:    validAccessToken(),
			SessionToken:   "contract-session-42902",
		})
		var mf *gptcontract.MerchantFailure
		if !errors.As(err, &mf) {
			t.Fatalf("want MerchantFailure, got %T: %v", err, err)
		}
		if mf.HTTPStatus != http.StatusTooManyRequests || mf.Code != 42902 {
			t.Fatalf("want 429/42902, got http=%d code=%d", mf.HTTPStatus, mf.Code)
		}
		var retry *gptcontract.RetryAfterError
		if !errors.As(err, &retry) || retry.Delay <= 0 {
			t.Fatalf("want positive Retry-After delay, got %v", err)
		}
	})

	t.Run("query_batch_keeps_duplicates_and_skips_missing", func(t *testing.T) {
		status, code, env := rawCreate(t, createOptions{
			idempotencyKey: "contract-batch-create",
			cardKey:        "MOCK001-MOCK-SUCCESS-0005",
			accessToken:    validAccessToken(),
			sessionToken:   "contract-session-batch",
		})
		if status != http.StatusCreated || code != 0 {
			t.Fatalf("seed create: status=%d code=%d", status, code)
		}
		data, _ := env["data"].(map[string]any)
		orderNo, _ := data["order_no"].(string)
		if orderNo == "" {
			t.Fatal("missing order_no")
		}
		missing := "00000000-0000-4000-8000-000000000000"

		results, err := client.Query(ctx, []string{orderNo, orderNo, missing})
		if err != nil {
			t.Fatalf("batch query failed: %v", err)
		}
		if len(results) != 2 {
			t.Fatalf("want 2 records (duplicate positions retained, missing skipped), got %d", len(results))
		}
		for i, r := range results {
			if r.UpstreamUUID != orderNo {
				t.Fatalf("result[%d] order mismatch: %q", i, r.UpstreamUUID)
			}
		}
	})

	t.Run("pending_verification_state_is_returned", func(t *testing.T) {
		status, code, env := rawCreate(t, createOptions{
			idempotencyKey: "contract-pending-verification",
			cardKey:        "MOCK001-MOCK-PENDING_VERIFICATION_THEN_SUCCESS-0001",
			accessToken:    validAccessToken(),
			sessionToken:   "contract-session-pv",
		})
		if status != http.StatusCreated || code != 0 {
			t.Fatalf("create: status=%d code=%d", status, code)
		}
		data, _ := env["data"].(map[string]any)
		orderNo, _ := data["order_no"].(string)

		results, err := client.Query(ctx, []string{orderNo})
		if err != nil {
			t.Fatalf("query failed: %v", err)
		}
		if len(results) != 1 {
			t.Fatalf("want 1 result, got %d", len(results))
		}
		r := results[0]
		if r.Status != "pending_verification" {
			t.Fatalf("first poll status = %q, want pending_verification", r.Status)
		}
		if r.VerificationState != "checking" {
			t.Fatalf("verification state = %q, want checking", r.VerificationState)
		}
	})
}

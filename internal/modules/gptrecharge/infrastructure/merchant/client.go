package merchant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// defaultMerchantTimeout 是上游商户请求默认超时；禁止依赖 SDK / 代理 / 队列层隐式重发。
const defaultMerchantTimeout = 15 * time.Second

// Config 是上游商户 HTTP 客户端构造参数。
type Config struct {
	BaseURL string
	APIKey  string
	// ContractVersion 上游受托授权契约版本；空值表示供应商尚未给出可核验契约，
	// 授权能力判定为未就绪（开售闸门据此停售）。
	ContractVersion string
	Timeout         time.Duration
	HTTPClient      *http.Client
}

// Client 是 merchant-api.md 契约的 HTTP 适配器。固定 HTTPS、超时、禁重定向，
// 请求体非空且不可重放（GetBody 为空），关闭传输层对建单的隐式重试。
type Client struct {
	baseURL         string
	apiKey          string
	contractVersion string
	http            *http.Client
}

// maxQueryBatch 是商户契约允许的批量查询 UUID 上限。
const maxQueryBatch = 100

// NewClient 校验配置并构造客户端；BaseURL 必须是 HTTPS、APIKey 不得为空，
// 缺配置返回 ErrMerchantNotConfigured。注入的客户端也会被强制加上超时与禁跳转约束。
//
// 生产路径不允许明文 HTTP：即使是本机回环也必须走 newLoopbackClient 的显式测试构造。
func NewClient(cfg Config) (*Client, error) {
	return newClient(cfg, false)
}

// newClient 是 NewClient 的内部构造实现。allowLoopbackHTTP=true 时，额外放行
// http://127.0.0.1:<port> 与 http://localhost:<port> 形式的本机明文地址，
// 仅供集成测试连接本地 Mock Worker；生产调用方始终传 false。
// 超时、禁重定向、鉴权头、响应信封与错误分类在两条路径上完全一致。
func newClient(cfg Config, allowLoopbackHTTP bool) (*Client, error) {
	parsed, err := parseClientBaseURL(cfg)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme != "https" &&
		!(allowLoopbackHTTP && isAllowedLoopbackHTTP(parsed)) {
		return nil, gptcontract.ErrMerchantNotConfigured
	}
	return buildClient(parsed, cfg), nil
}

// parseClientBaseURL 校验并规范化 BaseURL，同时要求 APIKey 非空。
func parseClientBaseURL(cfg Config) (*url.URL, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || strings.TrimSpace(cfg.APIKey) == "" {
		return nil, gptcontract.ErrMerchantNotConfigured
	}
	return parsed, nil
}

// isAllowedLoopbackHTTP 精确判定测试用本机明文来源：
// 仅 http 协议、主机名恰为 127.0.0.1 或 localhost、带显式端口、
// 无 userinfo/query/fragment；路径只允许根或商户契约固定前缀 /api/v1
// （客户端在该前缀后拼接 /third-party/orders/*）。其他路径前缀一律拒绝，
// 避免测试构造器被当作任意路径的明文代理。
func isAllowedLoopbackHTTP(u *url.URL) bool {
	if u == nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "localhost" {
		return false
	}
	if u.Port() == "" {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	switch u.Path {
	case "", "/", "/api/v1", "/api/v1/":
		return true
	default:
		return false
	}
}

// buildClient 应用超时、禁跳转并构造 Client；不做协议方案判断。
func buildClient(parsed *url.URL, cfg Config) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultMerchantTimeout
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else {
		// 注入的客户端也不能绕过超时与禁重定向约束。
		cloned := *httpClient
		cloned.Timeout = timeout
		cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		httpClient = &cloned
	}
	return &Client{
		baseURL:         strings.TrimRight(parsed.String(), "/"),
		apiKey:          strings.TrimSpace(cfg.APIKey),
		contractVersion: strings.TrimSpace(cfg.ContractVersion),
		http:            httpClient,
	}
}

// AuthorizationContractReady 上游是否已提供可核验的受托授权契约（缺陷 02）。
// 判定只认显式配置的契约版本：未声明（空值）即视为"契约未提供"，开售必然出现
// "已收款但无法充值"，因此一律停售；不得用收集登录会话的方式绕过。
// 该能力与开售开关相互独立：契约版本是供应商侧事实，开关是运营侧决策，两者都需成立。
func (c *Client) AuthorizationContractReady() bool {
	return c != nil && c.contractVersion != ""
}

// Create 以 card_key 模式创建上游充值订单；仅 HTTP 2xx 且业务 code=0 视为受理。
func (c *Client) Create(ctx context.Context, input gptcontract.CreateInput) (gptcontract.Accepted, error) {
	token := map[string]any{
		"user":    map[string]string{"email": strings.TrimSpace(input.Email)},
		"account": map[string]string{"id": strings.TrimSpace(input.AccountID)},
	}
	// 会话凭据只在本调用栈内组装；空值不写进请求体（legacy 授权路径不带会话字段）。
	if accessToken := strings.TrimSpace(input.AccessToken); accessToken != "" {
		token["accessToken"] = accessToken
	}
	if sessionToken := strings.TrimSpace(input.SessionToken); sessionToken != "" {
		token["sessionToken"] = sessionToken
	}
	// 首发仅 card_key：不提交地区、planType、银行卡等直充字段。
	payload := map[string]any{
		"orderType": "card_key",
		"cardKey":   strings.TrimSpace(input.CardKey),
		"token":     token,
	}
	headers := map[string]string{}
	if idem := strings.TrimSpace(input.IdempotencyKey); idem != "" {
		headers["Idempotency-Key"] = idem
	}

	data, err := c.post(ctx, "/third-party/orders/direct", payload, headers)
	if err != nil {
		return gptcontract.Accepted{}, err
	}
	var body struct {
		OrderNo   string `json:"order_no"`
		CardKey   string `json:"card_key"`
		OrderType string `json:"order_type"`
		PlanType  string `json:"plan_type"`
		Email     string `json:"email"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return gptcontract.Accepted{}, fmt.Errorf("%w: %v", gptcontract.ErrMerchantProtocol, err)
	}
	if body.OrderNo == "" {
		return gptcontract.Accepted{}, gptcontract.ErrMerchantProtocol
	}
	return gptcontract.Accepted{
		UpstreamUUID: body.OrderNo,
		CardKey:      body.CardKey,
		OrderType:    body.OrderType,
		PlanType:     body.PlanType,
		Email:        body.Email,
	}, nil
}

// Query 按上游 UUID 批量查询；未匹配项跳过，按 UUID 映射，缺项 / 重复 / 未知项独立处理，不串单。
// 批量上限按契约校验，超限本端拒绝，不发出请求。
func (c *Client) Query(ctx context.Context, ids []string) ([]gptcontract.Result, error) {
	ordered := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			ordered = append(ordered, id)
		}
	}
	if len(ordered) > maxQueryBatch {
		return nil, gptcontract.ErrMerchantRejected
	}
	if len(ordered) == 0 {
		return nil, nil
	}

	data, err := c.post(ctx, "/third-party/orders/query", map[string]any{"order_no": ordered}, nil)
	if err != nil {
		return nil, err
	}

	var records []struct {
		OrderNo           string `json:"order_no"`
		OrderType         string `json:"order_type"`
		CardKey           string `json:"card_key"`
		Email             string `json:"email"`
		PlanType          string `json:"plan_type"`
		Status            string `json:"status"`
		PaymentConfirmed  bool   `json:"payment_confirmed"`
		VerificationState string `json:"subscription_verification_state"`
		FailureReason     string `json:"failure_reason"`
		RetryBatchNo      string `json:"retry_batch_no"`
		RetryAttempt      int    `json:"retry_attempt"`
	}
	if err := json.Unmarshal(data, &records); err != nil {
		// 单笔响应为对象；批量为数组。兼容对象形态，整体包一层。
		var single struct {
			OrderNo           string `json:"order_no"`
			OrderType         string `json:"order_type"`
			CardKey           string `json:"card_key"`
			Email             string `json:"email"`
			PlanType          string `json:"plan_type"`
			Status            string `json:"status"`
			PaymentConfirmed  bool   `json:"payment_confirmed"`
			VerificationState string `json:"subscription_verification_state"`
			FailureReason     string `json:"failure_reason"`
			RetryBatchNo      string `json:"retry_batch_no"`
			RetryAttempt      int    `json:"retry_attempt"`
		}
		if err2 := json.Unmarshal(data, &single); err2 != nil {
			return nil, fmt.Errorf("%w: %v", gptcontract.ErrMerchantProtocol, err)
		}
		records = append(records, single)
	}

	// 按上游返回顺序回填；每条结果自带 order_no，按 UUID 映射，
	// 未匹配项由上游跳过，本端绝不把别单结果填入缺项。
	out := make([]gptcontract.Result, 0, len(records))
	for _, rec := range records {
		if rec.OrderNo == "" {
			continue
		}
		out = append(out, gptcontract.Result{
			UpstreamUUID:      rec.OrderNo,
			OrderType:         rec.OrderType,
			CardKey:           rec.CardKey,
			Email:             rec.Email,
			PlanType:          rec.PlanType,
			Status:            rec.Status,
			PaymentConfirmed:  rec.PaymentConfirmed,
			VerificationState: rec.VerificationState,
			FailureReason:     rec.FailureReason,
			RetryBatchNo:      rec.RetryBatchNo,
			RetryAttempt:      rec.RetryAttempt,
		})
	}
	return out, nil
}

// post 发起 JSON POST；2xx 且业务 code=0 才返回 data。请求体非空且 GetBody 置空，
// 禁止 SDK / 代理 / 传输层对建单做隐式重发。
func (c *Client) post(ctx context.Context, path string, payload any, headers map[string]string) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", gptcontract.ErrMerchantProtocol, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", gptcontract.ErrMerchantProtocol, err)
	}
	req.GetBody = nil // 非空不可重放：连接中断后不得重新读取请求体重发。
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// 未收到 HTTP 响应：记传输故障，HTTPStatus 保持 0，不伪造状态码。
		return nil, &gptcontract.MerchantFailure{
			Kind:   gptcontract.ErrMerchantProtocol,
			Reason: gptcontract.MerchantReasonTransport,
		}
	}
	defer resp.Body.Close()
	// 先保留数字状态码：读体 / 解码失败也要把状态码带出去，供 5xx 熔断判定。
	statusCode := resp.StatusCode
	correlation := merchantCorrelation(resp.Header)

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, &gptcontract.MerchantFailure{
			Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonInvalidJSON,
			HTTPStatus: statusCode, Correlation: correlation,
		}
	}

	// code 用指针：缺字段与 null 都不能解码成"成功"。message 故意不解析——上游原文
	// 可能回显卡密或目标邮箱，任何外发描述只允许类别、数值码与关联号（缺陷 28）。
	var envelope struct {
		Code *int            `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, &gptcontract.MerchantFailure{
			Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonInvalidJSON,
			HTTPStatus: statusCode, Correlation: correlation,
		}
	}
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := 0
		if envelope.Code != nil {
			code = *envelope.Code
		}
		return nil, withRetryAfter(retryAfter, &gptcontract.MerchantFailure{
			Kind:        gptcontract.ErrMerchantProtocol,
			Reason:      gptcontract.MerchantReasonNon2xx,
			HTTPStatus:  resp.StatusCode,
			Code:        code,
			Correlation: correlation,
		})
	}
	if envelope.Code == nil {
		return nil, withRetryAfter(retryAfter, &gptcontract.MerchantFailure{
			Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonMissingCode,
			Correlation: correlation,
		})
	}
	if *envelope.Code != 0 {
		return nil, withRetryAfter(retryAfter, &gptcontract.MerchantFailure{
			Kind:        gptcontract.ErrMerchantRejected,
			Reason:      gptcontract.MerchantReasonRejected,
			HTTPStatus:  resp.StatusCode,
			Code:        *envelope.Code,
			Correlation: correlation,
		})
	}
	if len(bytes.TrimSpace(envelope.Data)) == 0 || string(bytes.TrimSpace(envelope.Data)) == "null" {
		return nil, withRetryAfter(retryAfter, &gptcontract.MerchantFailure{
			Kind: gptcontract.ErrMerchantProtocol, Reason: gptcontract.MerchantReasonEmptyData,
			Correlation: correlation,
		})
	}
	return envelope.Data, nil
}

// merchantCorrelation 从上游响应头提取关联号：只接受白名单头部，且值必须落在
// [A-Za-z0-9._:-] 与 1..64 长度内，否则丢弃，避免把任意回显内容带进日志。
func merchantCorrelation(header http.Header) string {
	for _, name := range []string{"X-Request-Id", "X-Trace-Id", "X-Correlation-Id", "Request-Id"} {
		value := strings.TrimSpace(header.Get(name))
		if value == "" || len(value) > 64 {
			continue
		}
		safe := true
		for _, r := range value {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			case r == '.', r == '_', r == '-', r == ':':
			default:
				safe = false
			}
			if !safe {
				break
			}
		}
		if safe {
			return value
		}
	}
	return ""
}

// parseRetryAfter 解析 Retry-After 头：支持秒数整数与 HTTP 日期；无法解析返回 0。
func parseRetryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(header); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if t, err := http.ParseTime(header); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// withRetryAfter 携带上游 Retry-After 间隔；为 0 时原样返回错误。
func withRetryAfter(retryAfter time.Duration, cause error) error {
	if retryAfter <= 0 {
		return cause
	}
	return &gptcontract.RetryAfterError{Delay: retryAfter, Cause: cause}
}

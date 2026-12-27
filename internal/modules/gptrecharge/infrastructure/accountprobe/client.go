// Package accountprobe 是 ChatGPT 账号订阅状态的独立 HTTP 探测客户端。
// 与充值商户客户端分域：不同上游、不同凭据语义，不复用同一连接池 / 同一客户端。
// accessToken 只在请求头与本调用栈内存在，绝不进日志、错误串、事件或指标标签。
package accountprobe

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// defaultBaseURL 是上游账号信息接口默认域名；可由配置覆盖。
const defaultBaseURL = "https://chatgpt.com"

// defaultTimeout 单次请求默认超时（含首次尝试；重试按新超时计）。
const defaultTimeout = 2 * time.Second

// browserUA 固定浏览器标识：上游按 UA 区分站点访问，不随客户端环境变化。
const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// 受控错误类别 token：错误串只允许出现这些类别，不携带上游状态码之外的任何自由文本。
const (
	catNetwork = "account_probe_network"
	catHTTP4xx = "account_probe_http_4xx"
	catHTTP5xx = "account_probe_http_5xx"
	catDecode  = "account_probe_decode"
	catTimeout = "account_probe_timeout"
)

// maxBodyBytes 限制单次响应读取上限，防止上游异常大响应拖垮内存。
const maxBodyBytes = 1 << 20

// Config 是探测客户端构造参数。
type Config struct {
	BaseURL    string
	Timeout    time.Duration
	HTTPClient *http.Client
}

// Client 按规格 §1 依次探测 /me、accounts/check、subscriptions 三个端点。
type Client struct {
	base string
	http *http.Client
	now  func() time.Time
}

// NewClient 校验配置并构造客户端；base URL 缺省回落默认域名。注入的客户端也被强制
// 加上超时与禁跟随重定向约束，不能绕过。
func NewClient(cfg Config) (*Client, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = defaultBaseURL
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, gptcontract.ErrAccountCheckUnavailable
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout:       timeout,
			CheckRedirect: lastResponseOnly,
		}
	} else {
		cloned := *httpClient
		cloned.Timeout = timeout
		cloned.CheckRedirect = lastResponseOnly
		httpClient = &cloned
	}
	return &Client{
		base: strings.TrimRight(parsed.String(), "/"),
		http: httpClient,
		// 必须是函数字面量：写 `time.Now().UTC` 会绑定构造那一刻的 Time 值，
		// 回执的 checked_at 会永远停在进程启动瞬间。
		now: func() time.Time { return time.Now().UTC() },
	}, nil
}

// lastResponseOnly 不跟随跨域重定向：3xx 一律作为末响应交回上层分类。
func lastResponseOnly(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// Probe 发起三端点核验；任一端点失败即整体返回 ErrAccountCheckUnavailable 包裹的
// 分类错误。已成功端点拿到的 email/name 随部分 profile 带回，供回执尽力展示。
func (c *Client) Probe(ctx context.Context, accessToken string) (gptcontract.AccountProfile, error) {
	accessToken = strings.TrimSpace(accessToken)
	profile := gptcontract.AccountProfile{Source: "chatgpt", CheckedAt: c.now()}
	if accessToken == "" {
		return profile, newProbeFailure(catDecode, 0)
	}

	// 1) /me：身份识别。email 缺失视为无法确认账号，归 unavailable。
	meBody, err := c.doGet(ctx, "/backend-api/me", accessToken, "")
	if err != nil {
		return profile, err
	}
	var me struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal(meBody, &me); err != nil {
		return profile, newProbeFailure(catDecode, 0)
	}
	profile.Email = strings.TrimSpace(me.Email)
	profile.Name = strings.TrimSpace(me.Name)
	if profile.Email == "" {
		return profile, newProbeFailure(catDecode, 0)
	}

	// 2) accounts/check：确定当前账号 ID 与套餐。
	accBody, err := c.doGet(ctx, "/backend-api/accounts/check/v4-2023-04-27", accessToken, "")
	if err != nil {
		return profile, err
	}
	accountID, planType, err := parseAccountsCheck(accBody)
	if err != nil {
		return profile, err
	}
	profile.AccountID = accountID
	profile.PlanType = normalizePlanType(planType)

	// 3) subscriptions：到期时刻与续订状态。
	subBody, err := c.doGet(ctx, "/backend-api/subscriptions", accessToken, accountID)
	if err != nil {
		return profile, err
	}
	planType, activeUntil, canceled, err := parseSubscriptions(subBody, planType)
	if err != nil {
		return profile, err
	}
	profile.PlanType = normalizePlanType(planType)
	profile.ActiveUntil = activeUntil
	profile.Canceled = canceled
	return profile, nil
}

// doGet 发起一次 GET；网络类错误（含超时）最多重试 1 次，HTTP 4xx/5xx 与解析错误不重试。
func (c *Client) doGet(ctx context.Context, path, accessToken, accountID string) ([]byte, error) {
	const maxAttempts = 2
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		body, retryable, err := c.doOnce(ctx, path, accessToken, accountID)
		if err == nil {
			return body, nil
		}
		lastErr = err
		if !retryable || attempt == maxAttempts {
			break
		}
	}
	return nil, lastErr
}

// doOnce 执行单次请求并按状态码 / 传输错误分类；retryable 仅对网络 / 超时为 true。
func (c *Client) doOnce(ctx context.Context, path, accessToken, accountID string) ([]byte, bool, error) {
	target := c.base + path
	if accountID != "" {
		target += "?account_id=" + url.QueryEscape(accountID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, false, newProbeFailure(catDecode, 0)
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "application/json")
	// Bearer token 只进请求头；不写入 URL、不进错误串。
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := c.http.Do(req)
	if err != nil {
		if isTimeout(err) {
			return nil, true, newProbeFailure(catTimeout, 0)
		}
		return nil, true, newProbeFailure(catNetwork, 0)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return body, false, nil
	case resp.StatusCode >= 500:
		return nil, false, newProbeFailure(catHTTP5xx, resp.StatusCode)
	case resp.StatusCode >= 400:
		return nil, false, newProbeFailure(catHTTP4xx, resp.StatusCode)
	default:
		// 3xx：重定向已被禁跟随，出现在这里说明上游要求跳转，按传输异常保守归类。
		return nil, false, newProbeFailure(catNetwork, resp.StatusCode)
	}
}

// isTimeout 判断错误是否为超时（客户端超时或上下文截止）。
func isTimeout(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// accountsEntry 是 accounts/check 列表条目；account 内层形状按规格 §1。
type accountsEntry struct {
	IsDefault bool `json:"is_default"`
	Account   struct {
		AccountID string `json:"account_id"`
		PlanType  string `json:"plan_type"`
	} `json:"account"`
}

// parseAccountsCheck 解析默认账号：优先顶层 default_account_id，其次 is_default 条目，
// 再次 account_ordering 首项，最后单账号兜底；多账号且无默认一律归 decode（保守，不猜）。
//
// accounts 有两种线上形状——以账号 ID 为键的对象（chatgpt 现网形态）与数组，两者都要认：
// 只认其中一种会让另一端形状直接变成"核验不可用"，把整条充值链路全量拒掉。
func parseAccountsCheck(body []byte) (accountID, planType string, err error) {
	var doc struct {
		DefaultAccountID string          `json:"default_account_id"`
		AccountOrdering  []string        `json:"account_ordering"`
		Accounts         json.RawMessage `json:"accounts"`
	}
	if jerr := json.Unmarshal(body, &doc); jerr != nil {
		return "", "", newProbeFailure(catDecode, 0)
	}
	entries, jerr := parseAccountEntries(doc.Accounts)
	if jerr != nil {
		return "", "", jerr
	}
	pick := func(id string) (string, string, bool) {
		for _, entry := range entries {
			if entry.id == id {
				return entry.id, entry.planType, true
			}
		}
		return "", "", false
	}
	if doc.DefaultAccountID != "" {
		// 指名了默认账号却查不到：宁可判不可用，也不拿空套餐当 free 放行。
		if id, plan, ok := pick(doc.DefaultAccountID); ok {
			return id, plan, nil
		}
		return "", "", newProbeFailure(catDecode, 0)
	}
	for _, entry := range entries {
		if entry.isDefault {
			return entry.id, entry.planType, nil
		}
	}
	for _, id := range doc.AccountOrdering {
		if picked, plan, ok := pick(id); ok {
			return picked, plan, nil
		}
	}
	if len(entries) == 1 {
		return entries[0].id, entries[0].planType, nil
	}
	return "", "", newProbeFailure(catDecode, 0)
}

// accountSelection 统一对象 / 数组两种形状后的账号条目。
type accountSelection struct {
	id        string
	planType  string
	isDefault bool
}

// parseAccountEntries 把 accounts 字段按对象或数组解析；两种都不像时归 decode。
// 对象形态的键本身就是账号 ID，条目内 account_id 缺失时用键兜底。
func parseAccountEntries(raw json.RawMessage) ([]accountSelection, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, newProbeFailure(catDecode, 0)
	}
	var byID map[string]accountsEntry
	if jerr := json.Unmarshal(raw, &byID); jerr == nil {
		out := make([]accountSelection, 0, len(byID))
		for id, entry := range byID {
			accountID := strings.TrimSpace(entry.Account.AccountID)
			if accountID == "" {
				accountID = id
			}
			out = append(out, accountSelection{
				id:        accountID,
				planType:  entry.Account.PlanType,
				isDefault: entry.IsDefault,
			})
		}
		return out, nil
	}
	var list []accountsEntry
	if jerr := json.Unmarshal(raw, &list); jerr != nil {
		return nil, newProbeFailure(catDecode, 0)
	}
	out := make([]accountSelection, 0, len(list))
	for _, entry := range list {
		out = append(out, accountSelection{
			id:        strings.TrimSpace(entry.Account.AccountID),
			planType:  entry.Account.PlanType,
			isDefault: entry.IsDefault,
		})
	}
	return out, nil
}

// subscriptionEntry 兼容上游多套字段名：plan_type/plan、active_until/current_period_end/
// expires_at、cancel_at_period_end/will_renew/status。
type subscriptionEntry struct {
	PlanType          string `json:"plan_type"`
	Plan              string `json:"plan"`
	ActiveUntil       string `json:"active_until"`
	CurrentPeriodEnd  string `json:"current_period_end"`
	ExpiresAt         string `json:"expires_at"`
	CancelAtPeriodEnd bool   `json:"cancel_at_period_end"`
	WillRenew         *bool  `json:"will_renew"`
	Status            string `json:"status"`
}

// planType 取套餐字段，两候选名任一非空即可。
func (e subscriptionEntry) planType() string {
	if strings.TrimSpace(e.PlanType) != "" {
		return e.PlanType
	}
	return e.Plan
}

// activeUntil 解析到期时刻；所有候选名都缺失或不可解析时返回零值（判定层按 unknown 处理）。
func (e subscriptionEntry) activeUntil() time.Time {
	for _, raw := range []string{e.ActiveUntil, e.CurrentPeriodEnd, e.ExpiresAt} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// canceled 汇总续订取消标记；仅展示用，不改变 active 判定。
func (e subscriptionEntry) canceled() bool {
	if e.CancelAtPeriodEnd {
		return true
	}
	if e.WillRenew != nil && !*e.WillRenew {
		return true
	}
	status := strings.ToLower(strings.TrimSpace(e.Status))
	return status == "cancelled" || status == "canceled"
}

// parseSubscriptions 兼容 {"data":[...]} / {"subscriptions":[...]} / 顶层数组三种形状；
// 列表为空时沿用 accounts/check 给出的套餐，到期时间缺失。
func parseSubscriptions(body []byte, fallbackPlan string) (string, time.Time, bool, error) {
	var list []subscriptionEntry
	var wrapper struct {
		Data          []subscriptionEntry `json:"data"`
		Subscriptions []subscriptionEntry `json:"subscriptions"`
	}
	if jerr := json.Unmarshal(body, &wrapper); jerr != nil {
		var arr []subscriptionEntry
		if jerr2 := json.Unmarshal(body, &arr); jerr2 != nil {
			return "", time.Time{}, false, newProbeFailure(catDecode, 0)
		}
		list = arr
	} else {
		list = wrapper.Data
		if len(list) == 0 {
			list = wrapper.Subscriptions
		}
	}
	if len(list) == 0 {
		return fallbackPlan, time.Time{}, false, nil
	}
	// 多条订阅时取到期最晚的一条：判定只关心"还有没有效"，取最新既不会把已到期误判成
	// 有效，也不会把仍有有效订阅的账号放过去。
	chosen := list[0]
	for _, entry := range list[1:] {
		if entry.activeUntil().After(chosen.activeUntil()) {
			chosen = entry
		}
	}
	plan := chosen.planType()
	if strings.TrimSpace(plan) == "" {
		plan = fallbackPlan
	}
	return plan, chosen.activeUntil(), chosen.canceled(), nil
}

// normalizePlanType 套餐名归一化：去空白、转小写；空串由判定层视为 free。
func normalizePlanType(plan string) string {
	return strings.ToLower(strings.TrimSpace(plan))
}

// probeFailure 是受控分类错误：Error() 只给类别 token，不携带 token、邮箱、上游文案。
type probeFailure struct {
	category string
	status   int
}

func newProbeFailure(category string, status int) error {
	return &probeFailure{category: category, status: status}
}

// Error 实现 error 接口。
func (e *probeFailure) Error() string { return "account probe: " + e.category }

// Unwrap 指向核验不可用哨兵，便于上层 errors.Is 归类。
func (e *probeFailure) Unwrap() error { return gptcontract.ErrAccountCheckUnavailable }

// Category 暴露受控类别，供日志只记录类别 token。
func (e *probeFailure) Category() string { return e.category }

// HTTPStatus 返回上游状态码；0 表示未收到响应。
func (e *probeFailure) HTTPStatus() int { return e.status }

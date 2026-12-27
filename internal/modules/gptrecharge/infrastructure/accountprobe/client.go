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

// Client 探测 /me、accounts/check、subscriptions 三个端点：前两者并发，后者依赖
// accounts/check 的 account_id 立即发出。
type Client struct {
	base    string
	http    *http.Client
	now     func() time.Time
	timeout time.Duration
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
		base:    strings.TrimRight(parsed.String(), "/"),
		http:    httpClient,
		timeout: timeout,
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
//
// 端点编排按"最快一条路径"设计：/me 与 accounts/check 互不依赖，并发发出；
// subscriptions 依赖 accounts/check 给出的 account_id，拿到即发。三段不再排队，
// 总耗时 ≈ max(me, accounts/check) + subscriptions，而不是三者相加。
func (c *Client) Probe(ctx context.Context, accessToken string) (gptcontract.AccountProfile, error) {
	// 总耗时上界：/me 与 accounts/check 并发各最多 2 次尝试（≤2×Timeout），
	// subscriptions 再最多 2 次尝试（≤2×Timeout），故整体不超过 4×Timeout。
	// 调用方给更短的 ctx 时以更短者为准；超出预算按超时分类，仍然 fail-closed。
	ctx, cancel := context.WithTimeout(ctx, 4*c.timeout)
	defer cancel()

	accessToken = strings.TrimSpace(accessToken)
	profile := gptcontract.AccountProfile{Source: "chatgpt", CheckedAt: c.now()}
	if accessToken == "" {
		return profile, newProbeFailure(catDecode, 0)
	}

	// 1) /me 与 accounts/check 并发：两段都只读、互不依赖。
	// /me 放到 goroutine 里跑，主协程只等 accounts/check —— subscriptions 依赖的是
	// accounts/check 的 account_id，不必等同批的 /me 结束，总耗时按 max 路径收敛。
	meCh := make(chan fetchResult, 1)
	go func() {
		meCh <- c.fetch(ctx, stageMe, "/backend-api/me", accessToken, "")
	}()

	acc := c.fetch(ctx, stageAccounts, "/backend-api/accounts/check/v4-2023-04-27", accessToken, "")
	accErr := acc.err
	accountID, planType := "", ""
	if accErr == nil {
		accountID, planType, accErr = parseAccountsCheck(acc.body)
	}
	// 已读到的账号与套餐先落进 profile：即使后面 subscriptions 失败，回执也能展示
	// "认得这个账号、但确认不了订阅状态"，而不是一张空白卡片。
	profile.AccountID = accountID
	profile.PlanType = normalizePlanType(planType)

	// 2) subscriptions：拿到 account_id 立刻发。
	var sub fetchResult
	if accErr == nil {
		sub = c.fetchAbsentOn404(ctx, stageSubscriptions, "/backend-api/subscriptions", accessToken, accountID)
	}

	// 3) 收 /me：身份都确认不了时优先按它报错，日志里最便于定位（多为 token 失效）。
	me := <-meCh
	if me.err != nil {
		return profile, me.err
	}
	var mePayload struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal(me.body, &mePayload); err != nil {
		return profile, newProbeFailure(catDecode, 0)
	}
	profile.Email = strings.TrimSpace(mePayload.Email)
	profile.Name = strings.TrimSpace(mePayload.Name)
	if profile.Email == "" {
		return profile, newProbeFailure(catDecode, 0)
	}
	if accErr != nil {
		return profile, accErr
	}
	if sub.err != nil {
		return profile, sub.err
	}
	if sub.absent {
		// upstream 用 404 表达"该账号没有订阅记录"（free 账号的现网形态）。
		// 这是业务结论而不是故障：套餐与到期时间以 accounts/check 为准，这里只交代结论类别。
		// 判定层据此对 free 判可充值、对非 free 判不可用（SPEC §0 判定表），不再走到这里就整体失败。
		profile.SubscriptionLookup = gptcontract.SubscriptionLookupAbsent
		return profile, nil
	}
	planType, activeUntil, canceled, lookup, subParseErr := parseSubscriptions(sub.body, planType)
	if subParseErr != nil {
		return profile, subParseErr
	}
	profile.PlanType = normalizePlanType(planType)
	profile.ActiveUntil = activeUntil
	profile.Canceled = canceled
	profile.SubscriptionLookup = lookup
	return profile, nil
}

// fetchResult 汇总一次端点调用的结果。absent 专指上游明确"没有该资源"（404），
// 此时 err 为 nil —— 语义结论与传输故障必须分开，否则"没有订阅记录"会被当成本链路失败。
type fetchResult struct {
	body   []byte
	absent bool
	err    error
}

// fetch 执行单次端点调用并落一条形状诊断；4xx / 5xx / 网络错误一律作为失败返回。
func (c *Client) fetch(ctx context.Context, stage, path, accessToken, accountID string) fetchResult {
	return c.exchange(ctx, stage, path, accessToken, accountID, false)
}

// fetchAbsentOn404 供 subscriptions 使用：把 404 判成"没有记录"而不是失败。
// /me 与 accounts/check 不走这条——它们 404 仍然是硬失败，不在此放宽。
func (c *Client) fetchAbsentOn404(ctx context.Context, stage, path, accessToken, accountID string) fetchResult {
	return c.exchange(ctx, stage, path, accessToken, accountID, true)
}

// exchange 发起请求、分类结果并落一条形状诊断。
func (c *Client) exchange(ctx context.Context, stage, path, accessToken, accountID string, absentOn404 bool) fetchResult {
	started := time.Now()
	body, err := c.doGet(ctx, path, accessToken, accountID)
	result := fetchResult{body: body, err: err}
	diag := stageDiag{stage: stage, elapsed: time.Since(started), body: body}
	if failure := asProbeFailure(err); failure != nil {
		diag.status = failure.status
		if absentOn404 && failure.category == catHTTP4xx && failure.status == http.StatusNotFound {
			result.absent, result.err = true, nil
			diag.absent = true
		}
	}
	diag.err = result.err
	logStage(diag)
	return result
}

// doGet 发起一次 GET；网络类错误（含超时）最多重试 1 次，HTTP 4xx/5xx 与解析错误不重试。
// 失败时仍把最后一次响应体带回（仅供形状诊断读取键名，调用方不得使用其内容）。
func (c *Client) doGet(ctx context.Context, path, accessToken, accountID string) ([]byte, error) {
	const maxAttempts = 2
	var lastErr error
	var lastBody []byte
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		body, retryable, err := c.doOnce(ctx, path, accessToken, accountID)
		if err == nil {
			return body, nil
		}
		lastErr, lastBody = err, body
		if !retryable || attempt == maxAttempts {
			break
		}
	}
	return lastBody, lastErr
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
		return body, false, newProbeFailure(catHTTP5xx, resp.StatusCode)
	case resp.StatusCode >= 400:
		return body, false, newProbeFailure(catHTTP4xx, resp.StatusCode)
	default:
		// 3xx：重定向已被禁跟随，出现在这里说明上游要求跳转，按传输异常保守归类。
		return body, false, newProbeFailure(catNetwork, resp.StatusCode)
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

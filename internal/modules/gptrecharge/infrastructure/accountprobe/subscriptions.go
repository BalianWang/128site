package accountprobe

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// 订阅集合容器键：上游不同版本的包裹层用这些键，逐个尝试，形状不同不影响语义。
var subscriptionContainers = []string{"data", "subscriptions", "subscription", "items", "results"}

// maxContainers 是容器键的个数上限，写死以免升级时忘同步（`subscriptionContainers` 变长要一起改）。
const maxContainers = 5

// maxContainerDepth 递归找容器的层数上限：只允许 "data.subscriptions" 这种一层套一层，
// 不追任意深度，避免把深层不相关对象误当订阅集合。
const maxContainerDepth = 2

// parseSubscriptions 从 /backend-api/subscriptions 的响应里取出订阅条目。
//
// 兼容形状（真实线上可能混用，缺一种就把整条充值链路判成"核验不可用"）：
//   - 顶层数组 `[...]`
//   - 包裹在 data / subscriptions / subscription / items / results 下（数组或单对象）
//   - 再套一层：`{"data":{"subscriptions":[...]}}`
//   - 以订阅 ID 为键的对象 `{"<id>":{...}}`
//
// 关键取舍：**只认"看得懂的容器"**。响应里没有任何已知容器键时判 decode 失败（→ 不可用），
// 绝不把"形状不认识"当成"没有订阅"，否则上游一改结构就会静默放行全量买家。
// 容器存在但为空（`[]` / `null` / `{}`）算"没有订阅记录"，此时返回
// SubscriptionLookupAbsent，到期时间缺失属正常，不再用"零时间"隐式表达这件事。
func parseSubscriptions(body []byte, fallbackPlan string) (plan string, activeUntil time.Time, canceled bool, lookup gptcontract.SubscriptionLookup, err error) {
	entries, recognized, cerr := collectSubscriptionEntries(bytes.TrimSpace(body), maxContainerDepth)
	if cerr != nil || !recognized {
		return "", time.Time{}, false, gptcontract.SubscriptionLookupUnset, newProbeFailure(catDecode, 0)
	}
	if len(entries) == 0 {
		return fallbackPlan, time.Time{}, false, gptcontract.SubscriptionLookupAbsent, nil
	}
	// 多条订阅时取到期最晚的一条：判定只关心"还有没有效"，取最新既不会把已到期误判成
	// 有效，也不会把仍有有效订阅的账号放过去。
	chosen := entries[0]
	for _, entry := range entries[1:] {
		if entry.activeUntil().After(chosen.activeUntil()) {
			chosen = entry
		}
	}
	plan = chosen.planType()
	if strings.TrimSpace(plan) == "" {
		plan = fallbackPlan
	}
	return plan, chosen.activeUntil(), chosen.canceled(), gptcontract.SubscriptionLookupRecords, nil
}

// collectSubscriptionEntries 在给定层数内找出订阅条目；recognized 表示"响应形状看得懂"，
// 与"条目为空"是两件事：前者决定能不能据此判断，后者只是没有订阅。
func collectSubscriptionEntries(raw []byte, depth int) (entries []subscriptionEntry, recognized bool, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	// 形状一：顶层数组。
	var list []subscriptionEntry
	if jerr := json.Unmarshal(trimmed, &list); jerr == nil {
		return list, true, nil
	}
	// 形状二：对象。先看是否包裹在已知容器键下。
	var object map[string]json.RawMessage
	if jerr := json.Unmarshal(trimmed, &object); jerr != nil {
		return nil, false, nil
	}
	if len(object) == 0 {
		// 空对象：明确表示没有订阅。
		return nil, true, nil
	}
	found := false
	for _, key := range subscriptionContainers {
		nested, ok := object[key]
		if !ok {
			continue
		}
		found = true
		if isNullish(nested) {
			continue
		}
		if depth <= 0 {
			// 预算用尽仍只有容器：不再往下猜，按看不懂处理。
			return nil, false, nil
		}
		inner, innerOK, err := collectSubscriptionEntries(nested, depth-1)
		if err != nil {
			return nil, false, err
		}
		if !innerOK {
			return nil, false, nil
		}
		entries = append(entries, inner...)
	}
	if found {
		return entries, true, nil
	}
	// 形状三：以订阅 ID 为键的对象，值是条目本身。
	if mapped, ok := objectEntries(object); ok {
		return mapped, true, nil
	}
	// 形状四：对象本身就是一条订阅（含可识别的订阅字段）。
	if looksLikeSubscription(object) {
		var single subscriptionEntry
		if jerr := json.Unmarshal(trimmed, &single); jerr == nil {
			return []subscriptionEntry{single}, true, nil
		}
	}
	return nil, false, nil
}

// objectEntries 把「ID -> 条目」形状的对象展开成条目列表；任一值不像订阅条目就返回 false。
func objectEntries(object map[string]json.RawMessage) ([]subscriptionEntry, bool) {
	out := make([]subscriptionEntry, 0, len(object))
	for _, raw := range object {
		var fields map[string]json.RawMessage
		if jerr := json.Unmarshal(raw, &fields); jerr != nil {
			return nil, false
		}
		if !looksLikeSubscription(fields) {
			return nil, false
		}
		var entry subscriptionEntry
		if jerr := json.Unmarshal(raw, &entry); jerr != nil {
			return nil, false
		}
		out = append(out, entry)
	}
	return out, len(out) > 0
}

// subscriptionFeatureKeys 是"这是订阅条目"的证据字段。
//
// 刻意**不含** `status`：它太泛化，`{"status":"success"}` 这类泛化信封会因此被当成
// 已识别条目、进而落进"没有订阅"的兜底，等于把认不出的形状放行。宁可判 decode 失败
// （→ 核验不可用 → 拒售），也不收一个含糊证据。
var subscriptionFeatureKeys = []string{
	"active_until", "current_period_end", "expires_at",
	"plan_type", "plan", "cancel_at_period_end", "will_renew",
}

// looksLikeSubscription 判断一个对象是否带订阅条目特征字段；用于区分"单条目"与"不认识的包装"。
func looksLikeSubscription(fields map[string]json.RawMessage) bool {
	for _, key := range subscriptionFeatureKeys {
		if _, ok := fields[key]; ok {
			return true
		}
	}
	return false
}

// isNullish 判断容器值是否明确表示"空"（null 或空数组/空对象）。
func isNullish(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "null" || trimmed == "[]" || trimmed == "{}"
}

// 编译期断言：本文件的解析错误一律走受控分类，不透出上游原文。
var _ = gptcontract.ErrAccountCheckUnavailable

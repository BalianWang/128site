package accountprobe

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/logger"
)

// 探测阶段标识：日志里只出现这三个固定 token，不带上游 URL 的其它部分。
const (
	stageMe            = "me"
	stageAccounts      = "accounts_check"
	stageSubscriptions = "subscriptions"
)

// maxDiagKeys 单条诊断最多记录的顶层键名个数，避免异常响应把日志撑大。
const maxDiagKeys = 12

// eventProbeDiag 是核验链路唯一的诊断事件名，便于 grep 与告警。
const eventProbeDiag = "gpt_recharge_account_probe"

// stageDiag 是一次端点调用的可公开事实：阶段、结果类别、上游状态码、耗时、
// 响应体量与**形状**（顶层键名 / 集合类型与长度）。形状里没有任何取值，
// 因此不含 token、邮箱、账号 ID 或上游自由文本。
type stageDiag struct {
	stage   string
	err     error
	status  int
	elapsed time.Duration
	body    []byte
	// absent 表示上游明确"没有该资源"（subscriptions 的 404）：这是一条正常业务结论，
	// 不是失败。日志里显式标出来，才能把"没有订阅记录"与"读不到订阅"分开取证。
	absent bool
}

// logStage 把一次端点调用的结果落成一条 info 日志。
//
// 为什么要在这里记录：核验是"三段串联、任一段失败即整体不可用"的链路，失败时
// 买家只看到"读不到账号信息"，运维侧此前**没有任何线索**区分到底是 4xx、超时、
// 还是响应形状变了。这里只记形状与状态码，既能定位又不泄露凭据。
func logStage(d stageDiag) {
	keys, shape, count := summarizeBody(d.body)
	fields := []interface{}{
		"stage", d.stage,
		"ok", d.err == nil,
		"elapsed_ms", d.elapsed.Milliseconds(),
		"bytes", len(d.body),
	}
	if d.status != 0 {
		fields = append(fields, "http_status", d.status)
	}
	if d.absent {
		// ok=true 且 absent=true：上游回了 404，语义是"这个账号没有订阅记录"。
		fields = append(fields, "absent", true)
	}
	if keys != nil {
		fields = append(fields, "top_keys", strings.Join(keys, ","))
	}
	if shape != "" {
		fields = append(fields, "shape", shape)
	}
	if count > 0 {
		fields = append(fields, "count", count)
	}
	if d.err != nil {
		if e := asProbeFailure(d.err); e != nil {
			fields = append(fields, "error", e.category)
			if e.status != 0 {
				fields = append(fields, "error_status", e.status)
			}
		} else {
			fields = append(fields, "error", "unknown")
		}
	}
	logger.Infow(eventProbeDiag, fields...)
}

// summarizeBody 抽取响应形状：顶层键名（限长、字典序、最多 maxDiagKeys 个）与
// 常见集合键的类型/长度。解析失败只回 "unparsed"，不回任何片段。
func summarizeBody(body []byte) (keys []string, shape string, count int) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, "", 0
	}
	var generic any
	if err := json.Unmarshal(trimmed, &generic); err != nil {
		return nil, "unparsed", 0
	}
	switch typed := generic.(type) {
	case []any:
		return nil, "top_array", len(typed)
	case map[string]any:
		names := make([]string, 0, len(typed))
		for name := range typed {
			if isSafeKeyName(name) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		if len(names) > maxDiagKeys {
			names = names[:maxDiagKeys]
		}
		parts := make([]string, 0, 4)
		for _, name := range []string{"accounts", "data", "subscriptions", "subscription", "account_ordering", "default_account_id"} {
			value, ok := typed[name]
			if !ok {
				continue
			}
			switch container := value.(type) {
			case []any:
				parts = append(parts, name+":array:"+strconv.Itoa(len(container)))
			case map[string]any:
				parts = append(parts, name+":object:"+strconv.Itoa(len(container)))
			case nil:
				parts = append(parts, name+":null")
			default:
				parts = append(parts, name+":scalar")
			}
		}
		return names, strings.Join(parts, ","), 0
	}
	return nil, "scalar", 0
}

// isSafeKeyName 只允许短小的标识符风格键名进日志，避免把上游把明文塞进键名的
// 极端情况原样记下来。
func isSafeKeyName(name string) bool {
	if name == "" || len(name) > 24 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '_' || r == '-':
		default:
			return false
		}
	}
	return true
}

// asProbeFailure 取出分类错误本体；非分类错误返回 nil。
func asProbeFailure(err error) *probeFailure {
	var failure *probeFailure
	if errors.As(err, &failure) {
		return failure
	}
	return nil
}

package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/shared/jsonmap"
)

// 熔断状态持久在 settings 的一条原子行内；键不进通用设置注册表，不能被通用后台
// 设置 API 直写放行。状态只记类别与计数，不含 token / session 原文、邮箱、卡密或
// 上游自由文本；upstream_5xx 只记类别与计数，不记响应体。
const (
	breakerSettingsKey = constants.SettingKeyGptRechargeSubmitBreaker
	// breakerStreakThreshold 三类信号（40022 / 40012 / upstream_5xx）点亮熔断的连续次数。
	breakerStreakThreshold = 5
	// breakerThrottleStreakThreshold 42902 限流独立计数点亮熔断的连续次数。
	breakerThrottleStreakThreshold = 3

	eventBreakerTripped = "breaker_tripped"

	alertBreakerTripped     = "breaker_tripped"
	alertBreakerUnavailable = "breaker_unavailable"
	alertThrottle42902      = "submit_throttle_42902"
)

// breakerSignals 是持久化计数覆盖的全部类别；恢复清零时按此集合归零。
var breakerSignals = []string{
	gptcontract.Signal40022,
	gptcontract.Signal40012,
	gptcontract.SignalUpstream5xx,
	gptcontract.SignalThrottle42902,
}

// breakerState 熔断行的内存形态；序列化走 jsonmap.JSON，时间戳为 RFC3339 字符串。
type breakerState struct {
	Open          bool
	Streak        map[string]int
	OpenedAt      string
	RecoveredAt   string
	RecoveredBy   string
	RecoverReason string
}

// Breaker 熔断：原子计数 + fail-closed + 受权人工恢复。计数与状态全部经 settings
// Mutate 事务行锁读写，进程内存不持有跨请求事实；重启后新实例从 settings 重建。
type Breaker struct {
	store  gptcontract.BreakerSettingsStore
	alerts gptcontract.AlertSink
	now    func() time.Time
}

// NewBreaker 构造熔断；缺省时钟取 UTC 当前时间。
func NewBreaker(store gptcontract.BreakerSettingsStore, alerts gptcontract.AlertSink, now func() time.Time) *Breaker {
	if now == nil {
		now = utcNow
	}
	return &Breaker{store: store, alerts: alerts, now: now}
}

// Open 实现 gptcontract.BreakerGate：熔断打开返回 ErrSaleBreakerOpen；缺行、读取 /
// 解析失败返回 ErrSaleBreakerUnavailable（fail-closed，绝不把损坏态当未熔断放行）。
// Open 只读：熔断行由部署迁移一次性种下，运行时不得在缺行时回写默认态。
func (b *Breaker) Open(_ context.Context) error {
	state, _, err := b.readState()
	if err != nil {
		b.alert(alertBreakerUnavailable, "breaker state unavailable")
		return ErrSaleBreakerUnavailable
	}
	if state.Open {
		return ErrSaleBreakerOpen
	}
	return nil
}

// Trip 记录一次建单失败信号并按阈值点亮熔断。同一 Mutate 内读改写，计数并发不丢。
// 写失败（含坏行导致 fn 报错）返回 ErrSaleBreakerUnavailable 并告警：写结果不确定
// 必须向调用方传播，不得把旧行可读当作未熔断放行。
func (b *Breaker) Trip(signal string) error {
	if b.store == nil || !isKnownSignal(signal) {
		return nil
	}
	var tripped bool
	var streak int
	_, err := b.store.Mutate(breakerSettingsKey, func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
		state, err := breakerStateFromCurrent(current, found)
		if err != nil {
			return nil, err
		}
		state.Streak[signal]++
		streak = state.Streak[signal]
		threshold := breakerStreakThreshold
		if signal == gptcontract.SignalThrottle42902 {
			threshold = breakerThrottleStreakThreshold
		}
		if !state.Open && streak >= threshold {
			state.Open = true
			state.OpenedAt = b.now().Format(time.RFC3339)
			tripped = true
		}
		return state.toJSON(), nil
	})
	if err != nil {
		b.alert(alertBreakerUnavailable, "breaker trip state write failed")
		return ErrSaleBreakerUnavailable
	}
	if signal == gptcontract.SignalThrottle42902 {
		// 单次 42902 只告警，不计三类阈值；第三次连续 42902 才点亮熔断。
		b.alert(alertThrottle42902, fmt.Sprintf("signal=%s streak=%d", signal, streak))
	}
	if tripped {
		logger.Warnw(eventBreakerTripped, "signal", signal, "streak", streak)
		b.alert(alertBreakerTripped, fmt.Sprintf("signal=%s streak=%d", signal, streak))
	}
	return nil
}

// ClearStreak 清零单个信号的连续计数；不触碰 open 与恢复留痕。写失败返回错误并告警。
func (b *Breaker) ClearStreak(signal string) error {
	if b.store == nil || !isKnownSignal(signal) {
		return nil
	}
	_, err := b.store.Mutate(breakerSettingsKey, func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
		state, err := breakerStateFromCurrent(current, found)
		if err != nil {
			return nil, err
		}
		state.Streak[signal] = 0
		return state.toJSON(), nil
	})
	if err != nil {
		b.alert(alertBreakerUnavailable, "breaker clear streak write failed")
		return ErrSaleBreakerUnavailable
	}
	return nil
}

// ClearAllStreaks 一次受理成功后清零全部信号计数；不解闸、不改恢复留痕。
// 历史成功 / 迟到成功都不会关闭已点亮的熔断。写失败返回错误并告警。
func (b *Breaker) ClearAllStreaks() error {
	if b.store == nil {
		return nil
	}
	_, err := b.store.Mutate(breakerSettingsKey, func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
		state, err := breakerStateFromCurrent(current, found)
		if err != nil {
			return nil, err
		}
		for _, signal := range breakerSignals {
			state.Streak[signal] = 0
		}
		return state.toJSON(), nil
	})
	if err != nil {
		b.alert(alertBreakerUnavailable, "breaker clear all streaks write failed")
		return ErrSaleBreakerUnavailable
	}
	return nil
}

// Recover 受权人工恢复：同一 Mutate 内关闭熔断、清零全部计数并写恢复留痕，返回恢复后
// 只读视图。不自动放行任何在途事实；恢复动作本身由后台端点加 RBAC 与审计保护。
func (b *Breaker) Recover(adminID uint, reason string) (gptcontract.BreakerView, error) {
	if b.store == nil {
		return gptcontract.BreakerView{}, ErrSaleBreakerUnavailable
	}
	var view gptcontract.BreakerView
	_, err := b.store.Mutate(breakerSettingsKey, func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
		state, err := breakerStateFromCurrent(current, found)
		if err != nil {
			return nil, err
		}
		state.Open = false
		for _, signal := range breakerSignals {
			state.Streak[signal] = 0
		}
		state.RecoveredAt = b.now().Format(time.RFC3339)
		state.RecoveredBy = fmt.Sprintf("admin:%d", adminID)
		state.RecoverReason = reason
		view = state.view()
		return state.toJSON(), nil
	})
	if err != nil {
		return gptcontract.BreakerView{}, err
	}
	return view, nil
}

// Status 读取只读状态快照；缺行 / 损坏 / 读取失败一律返回不可用错误（fail-closed）。
func (b *Breaker) Status() (gptcontract.BreakerView, error) {
	state, _, err := b.readState()
	if err != nil {
		return gptcontract.BreakerView{}, ErrSaleBreakerUnavailable
	}
	return state.view(), nil
}

// BreakerSignalFromFailure 把建单失败映射为熔断信号类别；不归属三类 / 限流的失败
// 返回空串，不写熔断状态。5xx 信号优先于正文业务码：网关 5xx 携带的业务码不能把
// 故障降级为单笔拒绝；每笔失败只在此处归一类，由调用方计一次。
func BreakerSignalFromFailure(failure *gptcontract.MerchantFailure) string {
	if failure == nil {
		return ""
	}
	if failure.HTTPStatus >= 500 && failure.HTTPStatus < 600 {
		return gptcontract.SignalUpstream5xx
	}
	switch failure.Code {
	case 40022:
		return gptcontract.Signal40022
	case 40012:
		return gptcontract.Signal40012
	case 42902:
		return gptcontract.SignalThrottle42902
	}
	return ""
}

func (b *Breaker) readState() (breakerState, bool, error) {
	if b.store == nil {
		return breakerState{}, false, errors.New("breaker store missing")
	}
	value, err := b.store.GetByKey(breakerSettingsKey)
	if err != nil {
		return breakerState{}, false, err
	}
	if value == nil {
		// 缺行不可用：迁移未种下 / 行被删都按 fail-closed 停售，运行时不补默认态。
		return breakerState{}, false, ErrSaleBreakerUnavailable
	}
	state, err := breakerStateFromJSON(value)
	if err != nil {
		return breakerState{}, true, err
	}
	return state, true, nil
}

func (b *Breaker) alert(kind, detail string) {
	if b.alerts == nil {
		return
	}
	b.alerts.AlertRecharge(kind, 0, 0, detail)
}

func defaultBreakerState() breakerState {
	streak := make(map[string]int, len(breakerSignals))
	for _, signal := range breakerSignals {
		streak[signal] = 0
	}
	return breakerState{Open: false, Streak: streak}
}

func breakerStateFromCurrent(current jsonmap.JSON, found bool) (breakerState, error) {
	if !found || current == nil {
		return breakerState{}, errors.New("breaker state row missing")
	}
	return breakerStateFromJSON(current)
}

func breakerStateFromJSON(value jsonmap.JSON) (breakerState, error) {
	state := defaultBreakerState()
	openRaw, present := value["open"]
	if !present {
		return breakerState{}, errors.New("breaker open field missing")
	}
	open, ok := openRaw.(bool)
	if !ok {
		return breakerState{}, errors.New("breaker open field malformed")
	}
	state.Open = open
	streakRaw, ok := asAnyMap(value["streak"])
	if !ok {
		return breakerState{}, errors.New("breaker streak malformed")
	}
	for _, signal := range breakerSignals {
		raw, present := streakRaw[signal]
		if !present {
			state.Streak[signal] = 0
			continue
		}
		n, err := asCount(raw)
		if err != nil {
			return breakerState{}, err
		}
		state.Streak[signal] = n
	}
	if v, ok := value["opened_at"].(string); ok {
		state.OpenedAt = v
	}
	if v, ok := value["recovered_at"].(string); ok {
		state.RecoveredAt = v
	}
	if v, ok := value["recovered_by"].(string); ok {
		state.RecoveredBy = v
	}
	if v, ok := value["recover_reason"].(string); ok {
		state.RecoverReason = v
	}
	return state, nil
}

func asAnyMap(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case map[string]any:
		return m, true
	case jsonmap.JSON:
		return map[string]any(m), true
	default:
		return nil, false
	}
}

func asCount(raw any) (int, error) {
	switch n := raw.(type) {
	case float64:
		if n < 0 || n != float64(int(n)) {
			return 0, errors.New("breaker streak count malformed")
		}
		return int(n), nil
	case int:
		if n < 0 {
			return 0, errors.New("breaker streak count malformed")
		}
		return n, nil
	case int64:
		if n < 0 {
			return 0, errors.New("breaker streak count malformed")
		}
		return int(n), nil
	default:
		return 0, errors.New("breaker streak count malformed")
	}
}

func (s breakerState) toJSON() jsonmap.JSON {
	streak := make(jsonmap.JSON, len(s.Streak))
	for k, v := range s.Streak {
		streak[k] = v
	}
	out := jsonmap.JSON{"open": s.Open, "streak": streak}
	if s.OpenedAt != "" {
		out["opened_at"] = s.OpenedAt
	}
	if s.RecoveredAt != "" {
		out["recovered_at"] = s.RecoveredAt
	}
	if s.RecoveredBy != "" {
		out["recovered_by"] = s.RecoveredBy
	}
	if s.RecoverReason != "" {
		out["recover_reason"] = s.RecoverReason
	}
	return out
}

func (s breakerState) view() gptcontract.BreakerView {
	streak := make(map[string]int, len(s.Streak))
	for k, v := range s.Streak {
		streak[k] = v
	}
	return gptcontract.BreakerView{
		Open:          s.Open,
		Streak:        streak,
		OpenedAt:      s.OpenedAt,
		RecoveredAt:   s.RecoveredAt,
		RecoveredBy:   s.RecoveredBy,
		RecoverReason: s.RecoverReason,
	}
}

func isKnownSignal(signal string) bool {
	for _, candidate := range breakerSignals {
		if candidate == signal {
			return true
		}
	}
	return false
}

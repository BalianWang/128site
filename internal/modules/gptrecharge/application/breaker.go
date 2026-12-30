package application

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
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
	breakerSettingsKey     = constants.SettingKeyGptRechargeSubmitBreaker
	breakerMockSettingsKey = constants.SettingKeyGptRechargeSubmitBreakerMock
	// breakerStreakThreshold 三类信号（40022 / 40012 / upstream_5xx）点亮熔断的连续次数。
	breakerStreakThreshold = 5
	// breakerThrottleStreakThreshold 42902 限流独立计数点亮熔断的连续次数。
	breakerThrottleStreakThreshold = 3

	eventBreakerTripped = "breaker_tripped"

	alertBreakerTripped          = "breaker_tripped"
	alertBreakerUnavailable      = "breaker_unavailable"
	alertBreakerUncertainCleared = "breaker_write_uncertain_resolved"
	alertThrottle42902           = "submit_throttle_42902"
)

// breakerKeyFor 返回通道对应的持久化设置行键。Mock 使用独立键；真实通道、空通道
// 与未知通道沿用历史真实键（未知通道在提交链路会因快照失败提前返回，不会写熔断）。
// 这样既保证存量调用与旧数据兼容，也让 mock 的连续失败 / 成功清零物理上不碰真实行。
func breakerKeyFor(channel gptcontract.Channel) string {
	if channel == gptcontract.ChannelMock {
		return breakerMockSettingsKey
	}
	return breakerSettingsKey
}

// breakerChannelState 是一条熔断设置行对应的进程内写不确定状态。键与持久化行一一
// 对应（real / mock）；不同通道的 uncertain 标记与最近不确定事实完全隔离，mock 写
// 失败不会让真实 Open/Status 进入不可用。重启即失的语义与历史实现一致（durable 依据
// 是写失败当时的告警 / 日志与持久行留痕字段）。
type breakerChannelState struct {
	key           string
	uncertain     atomic.Bool
	uncertainMeta atomic.Value // uncertainFact
}

// uncertainFact 是进程内记录的「最近一次熔断写入结果不确定」事实；重启即失，
// durable 依据是写失败当时的 breaker_unavailable 告警 / 日志与持久行上的留痕字段。
type uncertainFact struct {
	Reason string
	At     time.Time
}

// 写不确定原因类别（只记类别，不记仓储错误原文 / 凭据）。
const (
	uncertainReasonTrip        = "trip_write"
	uncertainReasonClearStreak = "clear_streak_write"
	uncertainReasonClearAll    = "clear_all_streaks_write"
	uncertainReasonRecover     = "recover_write"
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
	// UncertainAt / UncertainReason / UncertainClearedAt 审计留痕：最近一次熔断写入
	// 不确定事件的类别、发生时间与解除时间；不参与当前停售判读。
	UncertainAt        string
	UncertainReason    string
	UncertainClearedAt string
}

// Breaker 熔断：原子计数 + fail-closed + 受权人工恢复。计数与状态全部经 settings
// Mutate 事务行锁读写；除下面的写不确定标记外，进程内存不持有跨请求事实。
type Breaker struct {
	store  gptcontract.BreakerSettingsStore
	alerts gptcontract.AlertSink
	now    func() time.Time

	// channels 按持久化设置键持有各通道（real/mock）的写不确定进程内状态。
	// sync.Map 保证并发建单下懒初始化无锁竞争；不确定标记不跨通道共享。
	channels sync.Map // map[string]*breakerChannelState
}

// NewBreaker 构造熔断；缺省时钟取 UTC 当前时间。
func NewBreaker(store gptcontract.BreakerSettingsStore, alerts gptcontract.AlertSink, now func() time.Time) *Breaker {
	if now == nil {
		now = utcNow
	}
	return &Breaker{store: store, alerts: alerts, now: now}
}

// stateFor 返回通道对应的进程内状态；首次访问时按设置键懒创建。
func (b *Breaker) stateFor(channel gptcontract.Channel) *breakerChannelState {
	key := breakerKeyFor(channel)
	if v, ok := b.channels.Load(key); ok {
		return v.(*breakerChannelState)
	}
	st := &breakerChannelState{key: key}
	actual, _ := b.channels.LoadOrStore(key, st)
	return actual.(*breakerChannelState)
}

// markUncertain 记录一次写入结果不确定：置该通道进程内标记并保存类别 / 时间。
// 持久行的本次写已失败，事实先落内存与告警，不回写旧行。
func (b *Breaker) markUncertain(st *breakerChannelState, reason string) {
	st.uncertainMeta.Store(uncertainFact{Reason: reason, At: b.now().UTC()})
	st.uncertain.Store(true)
}

// resolveUncertain 在一次成功写入之后解除该通道的进程内不确定标记。只有成功写入
// 才能解除；再读旧行不构成解除依据。调用方必须已在同一 Mutate 内把不确定事实并入
// 持久行留痕。
func (b *Breaker) resolveUncertain(st *breakerChannelState) {
	if st.uncertain.CompareAndSwap(true, false) {
		b.alert(alertBreakerUncertainCleared, fmt.Sprintf("channel=%s breaker write uncertainty cleared", channelLabel(st.key)))
	}
}

// applyUncertainTrace 把最近一次不确定事件的类别 / 时间与本次解除时间写进新行状态；
// 仅审计留痕，不参与当前停售判读。
func (b *Breaker) applyUncertainTrace(st *breakerChannelState, state *breakerState) {
	fact, _ := st.uncertainMeta.Load().(uncertainFact)
	state.UncertainAt = fact.At.Format(time.RFC3339)
	state.UncertainReason = fact.Reason
	state.UncertainClearedAt = b.now().UTC().Format(time.RFC3339)
}

// channelLabel 把设置键还原为日志 / 告警使用的固定通道令牌；未知键归为 unknown，
// 不输出任何仓储错误原文。
func channelLabel(key string) gptcontract.Channel {
	if key == breakerMockSettingsKey {
		return gptcontract.ChannelMock
	}
	if key == breakerSettingsKey {
		return gptcontract.ChannelReal
	}
	return gptcontract.ChannelUnknown
}

// Open 实现 gptcontract.BreakerGate：熔断打开返回 ErrSaleBreakerOpen；写不确定、
// 缺行、读取 / 解析失败返回 ErrSaleBreakerUnavailable（fail-closed，绝不把损坏态
// 或旧行可读当作未熔断放行）。Open 只读：熔断行由部署迁移一次性种下，运行时不得
// 在缺行时回写默认态。
func (b *Breaker) Open(_ context.Context) error {
	// 开售闸门只读真实通道：mock 行的计数 / 不确定状态绝不影响真实销售判定。
	st := b.stateFor(gptcontract.ChannelReal)
	if st.uncertain.Load() {
		b.alert(alertBreakerUnavailable, "channel=real breaker write state uncertain")
		return ErrSaleBreakerUnavailable
	}
	state, _, err := b.readState(st.key)
	if err != nil {
		b.alert(alertBreakerUnavailable, "channel=real breaker state unavailable")
		return ErrSaleBreakerUnavailable
	}
	if state.Open {
		return ErrSaleBreakerOpen
	}
	return nil
}

// Trip 记录真实通道一次建单失败信号；历史调用方等价于 TripFor(ChannelReal, signal)。
func (b *Breaker) Trip(signal string) error {
	return b.TripFor(gptcontract.ChannelReal, signal)
}

// TripFor 记录指定通道一次建单失败信号并按阈值点亮该通道熔断。同一 Mutate 内
// 读改写，计数并发不丢。写失败（含坏行导致 fn 报错）只置该通道的进程内不确定标记
// 并返回 ErrSaleBreakerUnavailable：写结果不确定期间该通道 Open / Status 按不可用
// 处理（真实开售闸门只看 real 行），不得把旧行可读当作未熔断放行；mock 写失败不影响
// 真实通道。
func (b *Breaker) TripFor(channel gptcontract.Channel, signal string) error {
	if b.store == nil || !isKnownSignal(signal) {
		return nil
	}
	st := b.stateFor(channel)
	key := st.key
	var tripped bool
	var streak int
	wasUncertain := st.uncertain.Load()
	_, err := b.store.Mutate(key, func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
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
		if wasUncertain {
			b.applyUncertainTrace(st, &state)
		}
		return state.toJSON(), nil
	})
	if err != nil {
		b.markUncertain(st, uncertainReasonTrip)
		b.alert(alertBreakerUnavailable, fmt.Sprintf("channel=%s breaker trip state write failed", channelLabel(key)))
		return ErrSaleBreakerUnavailable
	}
	if wasUncertain {
		b.resolveUncertain(st)
	}
	if signal == gptcontract.SignalThrottle42902 {
		// 单次 42902 只告警，不计三类阈值；第三次连续 42902 才点亮熔断。
		b.alert(alertThrottle42902, fmt.Sprintf("channel=%s signal=%s streak=%d", channel, signal, streak))
	}
	if tripped {
		logger.Warnw(eventBreakerTripped,
			"channel", string(channel),
			"signal", signal,
			"streak", streak)
		b.alert(alertBreakerTripped, fmt.Sprintf("channel=%s signal=%s streak=%d", channel, signal, streak))
	}
	return nil
}

// ClearStreak 清零真实通道单个信号的连续计数；历史调用方等价于
// ClearStreakFor(ChannelReal, signal)。不触碰 open 与恢复留痕。写失败置该通道不确定
// 标记并返回错误和告警，期间该通道停售。
func (b *Breaker) ClearStreak(signal string) error {
	return b.ClearStreakFor(gptcontract.ChannelReal, signal)
}

// ClearStreakFor 清零指定通道单个信号的连续计数；mock 成功清零不会影响真实计数。
//
// 当前生产链路在订单受理成功后统一调用 ClearAllStreaksFor 清零该通道全部信号
// （见 Submit 的成功分支与 Task 10 裁决），因此本方法暂无生产调用点，仅被单测覆盖。
// 保留它作为已按通道分区的最小公共原语：未来若引入“仅某一错误信号在成功后恢复、
// 其它信号继续累计”的细粒度熔断策略，应直接在对应成功/恢复路径接入本方法，而不必
// 再新增存储写入或通道键逻辑。删除它会破坏已冻结的通道分区 API，故不删除。
func (b *Breaker) ClearStreakFor(channel gptcontract.Channel, signal string) error {
	if b.store == nil || !isKnownSignal(signal) {
		return nil
	}
	st := b.stateFor(channel)
	key := st.key
	wasUncertain := st.uncertain.Load()
	_, err := b.store.Mutate(key, func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
		state, err := breakerStateFromCurrent(current, found)
		if err != nil {
			return nil, err
		}
		state.Streak[signal] = 0
		if wasUncertain {
			b.applyUncertainTrace(st, &state)
		}
		return state.toJSON(), nil
	})
	if err != nil {
		b.markUncertain(st, uncertainReasonClearStreak)
		b.alert(alertBreakerUnavailable, fmt.Sprintf("channel=%s breaker clear streak write failed", channelLabel(key)))
		return ErrSaleBreakerUnavailable
	}
	if wasUncertain {
		b.resolveUncertain(st)
	}
	return nil
}

// ClearAllStreaks 一次受理成功后清零真实通道全部信号计数；历史调用方等价于
// ClearAllStreaksFor(ChannelReal)。不解闸、不改恢复留痕。历史成功 / 迟到成功都不会
// 关闭已点亮的熔断。写失败置不确定标记并返回错误并告警。
func (b *Breaker) ClearAllStreaks() error {
	return b.ClearAllStreaksFor(gptcontract.ChannelReal)
}

// ClearAllStreaksFor 清零指定通道全部信号计数；Mock 受理成功只清 mock 行，绝不
// 清空真实故障计数。
func (b *Breaker) ClearAllStreaksFor(channel gptcontract.Channel) error {
	if b.store == nil {
		return nil
	}
	st := b.stateFor(channel)
	key := st.key
	wasUncertain := st.uncertain.Load()
	_, err := b.store.Mutate(key, func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
		state, err := breakerStateFromCurrent(current, found)
		if err != nil {
			return nil, err
		}
		for _, signal := range breakerSignals {
			state.Streak[signal] = 0
		}
		if wasUncertain {
			b.applyUncertainTrace(st, &state)
		}
		return state.toJSON(), nil
	})
	if err != nil {
		b.markUncertain(st, uncertainReasonClearAll)
		b.alert(alertBreakerUnavailable, fmt.Sprintf("channel=%s breaker clear all streaks write failed", channelLabel(key)))
		return ErrSaleBreakerUnavailable
	}
	if wasUncertain {
		b.resolveUncertain(st)
	}
	return nil
}

// Recover 受权人工恢复：同一 Mutate 内关闭熔断、清零全部计数并写恢复留痕，返回恢复后
// 只读视图。不自动放行任何在途事实；恢复动作本身由后台端点加 RBAC 与审计保护。
// 恢复写入失败置不确定标记并按不可用返回，期间停售。
func (b *Breaker) Recover(adminID uint, reason string) (gptcontract.BreakerView, error) {
	if b.store == nil {
		return gptcontract.BreakerView{}, ErrSaleBreakerUnavailable
	}
	// 人工恢复只作用真实开售熔断；mock 行的计数 / 留痕不被真实恢复动作改写。
	st := b.stateFor(gptcontract.ChannelReal)
	key := st.key
	var view gptcontract.BreakerView
	wasUncertain := st.uncertain.Load()
	_, err := b.store.Mutate(key, func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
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
		if wasUncertain {
			b.applyUncertainTrace(st, &state)
		}
		view = state.view()
		return state.toJSON(), nil
	})
	if err != nil {
		b.markUncertain(st, uncertainReasonRecover)
		b.alert(alertBreakerUnavailable, "channel=real breaker recover write failed")
		return gptcontract.BreakerView{}, ErrSaleBreakerUnavailable
	}
	if wasUncertain {
		b.resolveUncertain(st)
	}
	return view, nil
}

// Status 读取真实通道只读状态快照；mock 的写不确定 / 计数不影响该视图。写不确定、
// 缺行 / 损坏 / 读取失败一律返回不可用错误（fail-closed）。
func (b *Breaker) Status() (gptcontract.BreakerView, error) {
	st := b.stateFor(gptcontract.ChannelReal)
	if st.uncertain.Load() {
		return gptcontract.BreakerView{}, ErrSaleBreakerUnavailable
	}
	state, _, err := b.readState(st.key)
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

func (b *Breaker) readState(key string) (breakerState, bool, error) {
	if b.store == nil {
		return breakerState{}, false, errors.New("breaker store missing")
	}
	value, err := b.store.GetByKey(key)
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
	if v, ok := value["uncertain_at"].(string); ok {
		state.UncertainAt = v
	}
	if v, ok := value["uncertain_reason"].(string); ok {
		state.UncertainReason = v
	}
	if v, ok := value["uncertain_cleared_at"].(string); ok {
		state.UncertainClearedAt = v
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
	if s.UncertainAt != "" {
		out["uncertain_at"] = s.UncertainAt
	}
	if s.UncertainReason != "" {
		out["uncertain_reason"] = s.UncertainReason
	}
	if s.UncertainClearedAt != "" {
		out["uncertain_cleared_at"] = s.UncertainClearedAt
	}
	return out
}

func (s breakerState) view() gptcontract.BreakerView {
	streak := make(map[string]int, len(s.Streak))
	for k, v := range s.Streak {
		streak[k] = v
	}
	return gptcontract.BreakerView{
		Open:               s.Open,
		Streak:             streak,
		OpenedAt:           s.OpenedAt,
		RecoveredAt:        s.RecoveredAt,
		RecoveredBy:        s.RecoveredBy,
		RecoverReason:      s.RecoverReason,
		UncertainAt:        s.UncertainAt,
		UncertainReason:    s.UncertainReason,
		UncertainClearedAt: s.UncertainClearedAt,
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

// errChannelSnapshotUnavailable 表示订单快照缺失 / 读取失败 / 未注入读取端口，
// 无法确定真实或测试通道。它只作为受控哨兵：调用方据此 fail-closed 处理并上报固定
// 原因，错误链不携带底层仓储错误原文（可能含连接串等敏感细节）。
var errChannelSnapshotUnavailable = errors.New("channel=unknown;reason=order_snapshot_unavailable")

// alertTaskChannelUnavailable 是快照解析失败时的固定告警事件名；detail 只带受控
// channel/reason 令牌，不含订单号之外的敏感值（订单 ID 由告警参数单独传）。
const alertTaskChannelUnavailable = "task_channel_unavailable"

// resolveTaskChannel 统一解析充值任务的商户路由通道，并返回读到的订单安全快照
// （Submit 会复用它做归属 / 业务类型校验，避免同一父单读两次）。
//
// 判定优先级：
//  1. 保留的 Mock UUID 前缀（仅 trim 后前缀匹配，见 contract.IsMockOrderUUID）：
//     前缀是比 SKU 快照更靠后的纵深防御，即使快照读取失败，只要前缀明确就归 mock；
//  2. 订单快照 SKU 为内部测试编码 MOCK001（IsInternalTestSKU 已做大小写 / 空白归一）；
//  3. 其余已归属充值订单归真实通道；
//  4. 父单缺失、读取端口未注入或快照读取失败：ChannelUnknown + 受控错误。
//
// 轮询 / 对账场景允许在快照失败时继续按 unknown 出口查询（UUID 前缀仍可分流到
// mock），由调用方决定是否告警；提交场景在取槽 / 建单前失败返回，不消耗真实槽位、
// 不写任何熔断计数。
func resolveTaskChannel(
	reader gptcontract.OrderSnapshotReader,
	parentOrderID *uint,
	upstreamUUID string,
) (gptcontract.Channel, gptcontract.OrderSnapshot, error) {
	if gptcontract.IsMockOrderUUID(upstreamUUID) {
		// 前缀明确：不依赖订单快照，也不因为快照故障把异常前缀 ID 误判成真实单。
		return gptcontract.ChannelMock, gptcontract.OrderSnapshot{}, nil
	}
	if parentOrderID == nil || reader == nil {
		return gptcontract.ChannelUnknown, gptcontract.OrderSnapshot{}, errChannelSnapshotUnavailable
	}
	snapshot, err := reader.GetRechargeOrderSnapshot(*parentOrderID)
	if err != nil {
		// 不包装原始 err：底层错误可能含数据库地址 / 连接信息，只保留固定哨兵。
		return gptcontract.ChannelUnknown, snapshot, fmt.Errorf("%w", errChannelSnapshotUnavailable)
	}
	if gptcontract.IsInternalTestSKU(snapshot.SKUCode) {
		return gptcontract.ChannelMock, snapshot, nil
	}
	return gptcontract.ChannelReal, snapshot, nil
}

// merchantEgress 返回按通道分区的商户限流槽键：
//
//	real    -> merchant-%d / merchant-default（历史键，保持存量槽位与限流计数）
//	mock    -> mock-merchant-%d / mock-merchant-default
//	unknown -> unknown-merchant-%d / unknown-merchant-default
//
// 未绑定 MerchantID 时统一落到 -default 出口。空通道按 real 兼容。
func merchantEgress(channel gptcontract.Channel, merchantID *uint) string {
	prefix := "merchant"
	switch channel {
	case gptcontract.ChannelMock:
		prefix = "mock-merchant"
	case gptcontract.ChannelUnknown:
		prefix = "unknown-merchant"
	}
	if merchantID != nil {
		return fmt.Sprintf("%s-%d", prefix, *merchantID)
	}
	return prefix + "-default"
}

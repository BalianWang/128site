// Package probe 实现 /health（liveness）与 /ready（readiness）背后的一致性判定：
// 只回答"现在能不能正确服务请求"，不负责重启决策。
//
// 分层规则（与路由注释、README 保持一致，勿随意调整）：
//   - 主库（读写探测）是硬依赖：不可用即判定不就绪（调用方返回 503），
//     因为它决定几乎所有接口能不能正确服务。
//   - Redis 不是硬依赖：站点级请求主链路（目录、购物车、通用下单、支付回调）不依赖 Redis；
//     限流中间件在 Redis 缺失或故障时 fail-open，退回进程内计数继续放行
//     （见 httpserver/middleware/rate_limit.go）。
//     注意：个别次要流程本身按 fail-closed 设计（GPT 充值开售闸的 RateLimiterAvailable、
//     Google OAuth 重定向意图态），Redis 不可用时它们会各自拒绝——这不改变"本实例能否
//     服务请求"的站点级判定，所以 Redis 仍不是 readiness 的硬依赖。
//
// 该结论由两处测试共同锁定：middleware 侧证明 Redis 不可用时请求仍被正常受理，
// 本包单测证明失败只产生降级明细。没有重新核实 fail-open 之前，不要把 Redis
// 提升为硬依赖——那会让 Redis 抖动直接把整站摘出流量。
package probe

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/dujiao-next/internal/logger"
)

// Timeout 单次依赖探测的上限。
// 探针必须在秒级返回：超时即视为该依赖不可用，绝不允许请求挂住。
const Timeout = time.Second

// Budget 一次 /ready 的整体预算，由各单项探测共享。
// 主库探测失败后不再探测 Redis（快速失败），因此最坏耗时是主库 + Redis 各一次上限。
const Budget = 2 * Timeout

// warnInterval 依赖异常日志的节流窗口。探针会被部署脚本、CI、外部监控轮询，
// 故障期间必须避免每个请求都打一条日志。
const warnInterval = time.Minute

// Check 单个依赖的探测结果。
// Required 为 false 的依赖不可用时只产生 degraded 明细，不影响整体就绪。
type Check struct {
	Name     string `json:"name"`
	OK       bool   `json:"ok"`
	Required bool   `json:"required"`
	// Detail 只给出粗粒度原因（timeout / unavailable），不回传底层错误原文，
	// 避免把连接串、主机地址等部署细节暴露给未鉴权的探针调用方。
	Detail string `json:"detail,omitempty"`
}

// Report 一次就绪判定的结果。
type Report struct {
	Ready    bool
	Checks   []Check
	Degraded []string
}

// Probe 分层探测关键依赖。DBPing 缺失时按主库不可用处理（fail-closed），
// RedisPing 为 nil 表示未配置 Redis，不参与探测。
type Probe struct {
	DBPing    func(context.Context) error
	RedisPing func(context.Context) error

	dbWarn    warnThrottle
	redisWarn warnThrottle
}

// warnThrottle 用原子时间戳做进程内日志节流，零锁、并发安全。
type warnThrottle struct {
	lastUnixNano int64
}

func (t *warnThrottle) allow(now time.Time, window time.Duration) bool {
	last := atomic.LoadInt64(&t.lastUnixNano)
	if last != 0 && now.Sub(time.Unix(0, last)) < window {
		return false
	}
	return atomic.CompareAndSwapInt64(&t.lastUnixNano, last, now.UnixNano())
}

// probeOnce 在单次探测预算内执行 ping，把结果收敛成 (ok, detail)。
func probeOnce(ctx context.Context, ping func(context.Context) error) (bool, string) {
	if ping == nil {
		return true, ""
	}
	probeCtx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	err := ping(probeCtx)
	if err == nil {
		return true, ""
	}
	if probeCtx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false, "timeout"
	}
	return false, "unavailable"
}

// Run 按依赖重要性汇总探测结果。
func (p *Probe) Run(ctx context.Context, now time.Time) Report {
	report := Report{
		Ready:    true,
		Checks:   make([]Check, 0, 2),
		Degraded: make([]string, 0, 1),
	}

	// 未接线的主库探测按不可用处理：探针宁可误报不就绪，也不能把没检查过的实例标成就绪。
	dbPing := p.DBPing
	if dbPing == nil {
		dbPing = func(context.Context) error { return errors.New("database probe not wired") }
	}
	dbOK, dbDetail := probeOnce(ctx, dbPing)
	report.Checks = append(report.Checks, Check{
		Name:     "database",
		OK:       dbOK,
		Required: true,
		Detail:   dbDetail,
	})
	if !dbOK {
		report.Ready = false
		if p.dbWarn.allow(now, warnInterval) {
			logger.Warnw("readiness_database_unavailable", "detail", dbDetail)
		}
		// 主库不可用时其余依赖已无意义，直接快速失败。
		return report
	}

	if p.RedisPing == nil {
		return report
	}
	redisOK, redisDetail := probeOnce(ctx, p.RedisPing)
	report.Checks = append(report.Checks, Check{
		Name:     "redis",
		OK:       redisOK,
		Required: false,
		Detail:   redisDetail,
	})
	if !redisOK {
		report.Degraded = append(report.Degraded, "redis")
		if p.redisWarn.allow(now, warnInterval) {
			logger.Warnw("readiness_redis_degraded", "detail", redisDetail,
				"impact", "rate limit falls back to in-process counters")
		}
	}
	return report
}

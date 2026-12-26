package probe

import (
	"context"
	"errors"
	"testing"
	"time"
)

// blockUntilDeadline 模拟"探测挂住"的依赖：只有 ctx 到期才返回。
func blockUntilDeadline(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func checkByName(t *testing.T, report Report, name string) Check {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("readiness report missing check %q (checks=%+v)", name, report.Checks)
	return Check{}
}

func TestReportHealthyWithoutRedis(t *testing.T) {
	p := &Probe{
		DBPing: func(context.Context) error { return nil },
	}
	report := p.Run(context.Background(), time.Now())

	if !report.Ready {
		t.Fatal("主库可用且未配置 Redis 时应就绪")
	}
	if len(report.Checks) != 1 {
		t.Fatalf("未配置 Redis 时只应探测主库，checks=%+v", report.Checks)
	}
	dbCheck := checkByName(t, report, "database")
	if !dbCheck.OK || !dbCheck.Required || dbCheck.Detail != "" {
		t.Fatalf("主库检查项异常: %+v", dbCheck)
	}
	if len(report.Degraded) != 0 {
		t.Fatalf("无降级依赖时 degraded 应为空，got %+v", report.Degraded)
	}
}

// TestReportRedisDegraded 锁定依赖分层：Redis 不可用不是硬依赖，
// 依据是限流中间件在 Redis 故障时 fail-open（退回进程内计数），
// 见 middleware/rate_limit_test.go 的 Redis 故障回退用例。
func TestReportRedisDegraded(t *testing.T) {
	p := &Probe{
		DBPing:    func(context.Context) error { return nil },
		RedisPing: func(context.Context) error { return errors.New("connection refused") },
	}
	report := p.Run(context.Background(), time.Now())

	if !report.Ready {
		t.Fatal("Redis 不可用只能降级，不应判定不就绪")
	}
	if len(report.Degraded) != 1 || report.Degraded[0] != "redis" {
		t.Fatalf("degraded 应包含 redis，got %+v", report.Degraded)
	}
	redisCheck := checkByName(t, report, "redis")
	if redisCheck.OK {
		t.Fatal("Redis 探测失败时 ok 应为 false")
	}
	if redisCheck.Required {
		t.Fatal("Redis 不得标记为必需依赖")
	}
	if redisCheck.Detail == "" {
		t.Fatal("Redis 降级应带原因明细")
	}
	if redisCheck.Detail == "connection refused" {
		t.Fatal("明细不得回传底层错误原文（可能含地址等部署细节）")
	}
}

func TestReportDatabaseUnavailableShortCircuits(t *testing.T) {
	redisProbed := false
	p := &Probe{
		DBPing: func(context.Context) error { return errors.New("db down") },
		RedisPing: func(context.Context) error {
			redisProbed = true
			return nil
		},
	}
	report := p.Run(context.Background(), time.Now())

	if report.Ready {
		t.Fatal("主库不可用必须判定不就绪")
	}
	dbCheck := checkByName(t, report, "database")
	if dbCheck.OK || !dbCheck.Required || dbCheck.Detail != "unavailable" {
		t.Fatalf("主库检查项异常: %+v", dbCheck)
	}
	if redisProbed {
		t.Fatal("主库已失败时不应继续探测其它依赖")
	}
	if len(report.Checks) != 1 {
		t.Fatalf("主库失败时应快速失败，checks=%+v", report.Checks)
	}
}

// TestReportProbesDoNotHang 证明探测带死线：挂住的依赖不会拖住 /ready。
func TestReportProbesDoNotHang(t *testing.T) {
	start := time.Now()
	p := &Probe{
		DBPing:    blockUntilDeadline,
		RedisPing: blockUntilDeadline,
	}
	ctx, cancel := context.WithTimeout(context.Background(), Budget)
	defer cancel()
	report := p.Run(ctx, time.Now())
	elapsed := time.Since(start)

	if report.Ready {
		t.Fatal("挂住的依赖必须判定失败")
	}
	if report.Checks[0].Detail != "timeout" {
		t.Fatalf("主库探测挂住时明细应为 timeout，got %+v", report.Checks[0])
	}
	if elapsed > Budget+300*time.Millisecond {
		t.Fatalf("探测未受死线约束，耗时 %s", elapsed)
	}

	// Redis 挂住但主库健康：仍然 200，只是降级，且必须在预算内返回。
	start = time.Now()
	p = &Probe{
		DBPing:    func(context.Context) error { return nil },
		RedisPing: blockUntilDeadline,
	}
	report = p.Run(context.Background(), time.Now())
	elapsed = time.Since(start)

	if !report.Ready || len(report.Degraded) != 1 {
		t.Fatalf("Redis 挂住应降级但仍就绪，got ready=%v degraded=%+v", report.Ready, report.Degraded)
	}
	if checkByName(t, report, "redis").Detail != "timeout" {
		t.Fatalf("Redis 挂住时明细应为 timeout，got %+v", report.Checks)
	}
	if elapsed > Timeout+300*time.Millisecond {
		t.Fatalf("单项探测未受死线约束，耗时 %s", elapsed)
	}
}

func TestReportDegradedWarnIsThrottled(t *testing.T) {
	var throttle warnThrottle
	now := time.Now()

	if !throttle.allow(now, warnInterval) {
		t.Fatal("首次告警应放行")
	}
	if throttle.allow(now.Add(warnInterval/2), warnInterval) {
		t.Fatal("节流窗口内不应重复告警")
	}
	if !throttle.allow(now.Add(warnInterval+time.Second), warnInterval) {
		t.Fatal("超过节流窗口后应再次告警")
	}
}

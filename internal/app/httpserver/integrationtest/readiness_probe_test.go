package integrationtest

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dujiao-next/internal/app/httpserver"
	"github.com/dujiao-next/internal/cache"
	"github.com/dujiao-next/internal/config"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// panicCommandHook 让任何 Redis 命令直接 panic：用来证明 /health 压根不碰 Redis。
type panicCommandHook struct{}

func (panicCommandHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (panicCommandHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(context.Context, redis.Cmder) error {
		panic("liveness probe must not touch redis")
	}
}

func (panicCommandHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// closedRedisPort 预留一个必然连不上的本地端口，模拟 Redis 故障。
func closedRedisPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return port
}

// enableUnreachableRedis 接一个真实但不可达的 Redis 客户端，测试结束恢复为未启用。
func enableUnreachableRedis(t *testing.T, prefix string) *redis.Client {
	t.Helper()
	require.NoError(t, cache.InitRedis(&config.RedisConfig{
		Enabled: true,
		Host:    "127.0.0.1",
		Port:    closedRedisPort(t),
		Prefix:  prefix,
	}))
	t.Cleanup(func() {
		require.NoError(t, cache.InitRedis(&config.RedisConfig{Enabled: false}))
	})
	client := cache.Client()
	require.NotNil(t, client)
	return client
}

func probeJSON(t *testing.T, engine http.Handler, path string) (int, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var payload map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload), "response body: %s", rec.Body.String())
	return rec.Code, payload
}

func findCheck(t *testing.T, payload map[string]interface{}, name string) map[string]interface{} {
	t.Helper()
	checks, ok := payload["checks"].([]interface{})
	require.True(t, ok, "checks 必须是数组: %v", payload)
	for _, raw := range checks {
		check, isMap := raw.(map[string]interface{})
		require.True(t, isMap, "checks 元素必须是对象: %v", raw)
		if check["name"] == name {
			return check
		}
	}
	t.Fatalf("checks 缺少 %q: %v", name, checks)
	return nil
}

// TestReadinessDegradedWhenRedisUnavailable 是 HTTP 层端到端断言：
// Redis 不可用、主库健康时 /ready 仍 200 且 payload 明确 degraded，而不是 503。
func TestReadinessDegradedWhenRedisUnavailable(t *testing.T) {
	c := setupRechargeContainer(t)
	enableUnreachableRedis(t, "readiness-test")
	engine := httpserver.SetupRouter(c.Config, c)

	code, payload := probeJSON(t, engine, "/ready")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "ready", payload["status"])

	redisCheck := findCheck(t, payload, "redis")
	require.Equal(t, false, redisCheck["ok"])
	require.Equal(t, false, redisCheck["required"])
	require.NotEmpty(t, redisCheck["detail"], "降级应带粗粒度原因")

	degraded, ok := payload["degraded"].([]interface{})
	require.True(t, ok, "degraded 必须是数组: %v", payload)
	require.Equal(t, []interface{}{"redis"}, degraded)

	healthCode, healthPayload := probeJSON(t, engine, "/health")
	require.Equal(t, http.StatusOK, healthCode)
	require.Equal(t, "ok", healthPayload["status"])
}

// TestHealthProbeIgnoresDependencies 用一个"一被调用就 panic"的 Redis 客户端证明
// liveness 不碰外部依赖：/health 若摸到 Redis，Gin 恢复中间件会把 panic 变成 500。
func TestHealthProbeIgnoresDependencies(t *testing.T) {
	c := setupRechargeContainer(t)
	client := enableUnreachableRedis(t, "liveness-test")
	client.AddHook(panicCommandHook{})

	engine := httpserver.SetupRouter(c.Config, c)

	code, payload := probeJSON(t, engine, "/health")
	require.Equal(t, http.StatusOK, code, "/health 不得触达 Redis")
	require.Equal(t, "ok", payload["status"])
}

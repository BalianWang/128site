package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 账号核验开关的默认值必须是"启用核验"：缺配置 = 保持核验，绝不能被读成"关闭 = 跳过核验"。
// 只有显式写成关闭词才允许停售（停售由装配层用拒售闸门实现，而不是放行）。
func TestAccountProbeEnabledDefaultsToVerify(t *testing.T) {
	cases := map[string]bool{
		"":        true,
		"true":    true,
		"1":       true,
		"on":      true,
		"yes":     true,
		"  ":      true,
		"free":    true, // 看不懂的值一律按"启用核验"处理，不猜
		"false":   false,
		"0":       false,
		"off":     false,
		" FALSE ": false,
	}
	for raw, want := range cases {
		var cfg GptRechargeConfig
		cfg.AccountProbeEnabledRaw = raw
		require.Equal(t, want, cfg.AccountProbeEnabled(), "raw=%q", raw)
	}
}

// 超时缺省或非法回落 2s：核验是下单链路的同步依赖，不能因为配置写错就没有上界。
func TestAccountProbeTimeoutFallback(t *testing.T) {
	cases := map[string]time.Duration{
		"":      2 * time.Second,
		"  ":    2 * time.Second,
		"3s":    3 * time.Second,
		"800ms": 800 * time.Millisecond,
		"0":     2 * time.Second,
		"-1s":   2 * time.Second,
		"soon":  2 * time.Second,
	}
	for raw, want := range cases {
		var cfg GptRechargeConfig
		cfg.AccountProbeTimeout = raw
		require.Equal(t, want, cfg.AccountProbeTimeoutDuration(), "raw=%q", raw)
	}
}

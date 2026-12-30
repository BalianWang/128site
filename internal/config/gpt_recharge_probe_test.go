package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestAccountProbeEnabledDefaultsToVerify 账号核验开关的默认值必须是"启用核验"：缺配置 = 保持核验，绝不能被读成"关闭 = 跳过核验"。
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

// readyTestConfig 返回一份字段齐全、可判定测试通道就绪的配置；
// 各用例只改动一个字段，验证 fail-closed：任一必要条件缺失都不得就绪。
func readyTestConfig() GptRechargeConfig {
	return GptRechargeConfig{
		TestSKUCode:                 "MOCK001",
		TestSKUAllowedAccountIDs:    []string{"1001", " 1002 "},
		TestSKUDailyOrderLimit:      3,
		MockMerchantEnabled:         true,
		MockMerchantBaseURL:         "https://mock.example.test",
		MockMerchantAPIKey:          "mock-api-key",
		MockMerchantContractVersion: "mock-v1",
	}
}

func TestTestChannelConfigReady(t *testing.T) {
	require.True(t, readyTestConfig().TestChannelConfigReady(true),
		"完整配置且模拟客户端就绪时应为 true")

	// 白名单中的空白条目不算有效账号，但只要还有一个有效 ID 就满足"非空白名单"。
	cfg := readyTestConfig()
	cfg.TestSKUAllowedAccountIDs = []string{"", "  "}
	require.False(t, cfg.TestChannelConfigReady(true), "仅含空白的白名单必须视为空")

	invalidations := map[string]func(*GptRechargeConfig){
		"mock_disabled": func(c *GptRechargeConfig) {
			c.MockMerchantEnabled = false
		},
		"sku_empty": func(c *GptRechargeConfig) {
			c.TestSKUCode = ""
		},
		"sku_wrong": func(c *GptRechargeConfig) {
			c.TestSKUCode = "PLUS"
		},
		"sku_lowercase_normalized": func(c *GptRechargeConfig) {
			// 与 NormalizeSKUCode 同口径：大小写与首尾空白归一化后仍须是 MOCK001。
			c.TestSKUCode = "  mock001 "
		},
		"base_url_empty": func(c *GptRechargeConfig) {
			c.MockMerchantBaseURL = "   "
		},
		"api_key_empty": func(c *GptRechargeConfig) {
			c.MockMerchantAPIKey = ""
		},
		"contract_version_empty": func(c *GptRechargeConfig) {
			c.MockMerchantContractVersion = ""
		},
		"allowed_ids_empty": func(c *GptRechargeConfig) {
			c.TestSKUAllowedAccountIDs = nil
		},
	}

	for name, mutate := range invalidations {
		t.Run(name, func(t *testing.T) {
			c := readyTestConfig()
			mutate(&c)
			wantReady := name == "sku_lowercase_normalized"
			require.Equal(t, wantReady, c.TestChannelConfigReady(true))
		})
	}

	// 模拟商户客户端未就绪时，即使配置齐全也不得放行。
	require.False(t, readyTestConfig().TestChannelConfigReady(false))

	// 日限额不是就绪条件：0（fail-closed 拒绝全部下单）只在下单配额判定时生效，
	// 不应让"配置/客户端就绪"的装配判定变成 false。
	zeroLimit := readyTestConfig()
	zeroLimit.TestSKUDailyOrderLimit = 0
	require.True(t, zeroLimit.TestChannelConfigReady(true))
}

// TestTestChannelDefaultsOff 锁定零值配置的安全默认：测试通道与模拟商户默认关闭，
// 白名单为空、日限额为 0；SKU 编码在配置层有固定缺省值。
func TestTestChannelDefaultsOff(t *testing.T) {
	var cfg GptRechargeConfig
	require.False(t, cfg.MockMerchantEnabled)
	require.False(t, cfg.TestChannelConfigReady(true))
	require.Empty(t, cfg.TestSKUAllowedAccountIDs)
	require.Zero(t, cfg.TestSKUDailyOrderLimit)
	require.Empty(t, cfg.MockMerchantBaseURL)
	require.Empty(t, cfg.MockMerchantAPIKey)
	require.Empty(t, cfg.MockMerchantContractVersion)
}

// TestTestChannelDefaultsFromViper 验证配置加载层为新字段写入的缺省值，
// 避免仅靠结构体零值而漏掉 viper 默认（例如显式读取 TestSKUCode 的装配路径）。
func TestTestChannelDefaultsFromViper(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(path, []byte("gpt_recharge:\n  enabled: false\n"), 0o600))

	cfg, err := Load(path)
	require.NoError(t, err)
	require.False(t, cfg.GptRecharge.MockMerchantEnabled)
	require.Equal(t, "MOCK001", cfg.GptRecharge.TestSKUCode)
	require.Empty(t, cfg.GptRecharge.TestSKUAllowedAccountIDs)
	require.Zero(t, cfg.GptRecharge.TestSKUDailyOrderLimit)
	require.Equal(t, "https://chatgpt.com", cfg.GptRecharge.AccountProbeBaseURL)
	require.Equal(t, "2s", cfg.GptRecharge.AccountProbeTimeout)
	require.True(t, cfg.GptRecharge.AccountProbeEnabled())
}

// TestConfigExampleTestChannelKeys 直接解析随仓库分发的 config.yml.example，
// 锁定默认关闭的测试通道字段、account_probe 缺省项与合法 YAML 键名。
func TestConfigExampleTestChannelKeys(t *testing.T) {
	examplePath := filepath.Join("..", "..", "config.yml.example")
	cfg, err := Load(examplePath)
	require.NoError(t, err)

	g := cfg.GptRecharge
	require.False(t, g.MockMerchantEnabled, "示例配置必须默认关闭模拟商户通道")
	require.False(t, g.TestChannelConfigReady(true), "示例在未填凭据/白名单时不得判定就绪")
	require.Equal(t, "MOCK001", g.TestSKUCode)
	require.Empty(t, g.TestSKUAllowedAccountIDs)
	require.Zero(t, g.TestSKUDailyOrderLimit)
	require.Empty(t, g.MockMerchantBaseURL)
	require.Empty(t, g.MockMerchantAPIKey)
	require.Empty(t, g.MockMerchantContractVersion)

	require.Equal(t, "https://chatgpt.com", g.AccountProbeBaseURL)
	require.Equal(t, "2s", g.AccountProbeTimeout)
	require.True(t, g.AccountProbeEnabled())
}

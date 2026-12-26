package container

import (
	"testing"

	"github.com/dujiao-next/internal/config"
)

// TestRechargeTxStoreFactoryRequiresBothKeys 守住缺陷 09 的回落门槛：
// 两把密钥缺任一把时不注入事务工厂（保持既有装配，避免用访客凭据密钥写生产密文）。
func TestRechargeTxStoreFactoryRequiresBothKeys(t *testing.T) {
	base := func() *config.Config {
		cfg := &config.Config{}
		cfg.GptRecharge.AESSecret = "contact-aes-secret-0123456789abcdef"
		cfg.GptRecharge.ContactIndexSecret = "contact-index-secret-0123456789ab"
		return cfg
	}

	t.Run("both_keys_configured", func(t *testing.T) {
		c := &Container{Config: base()}
		if c.RechargeTxStoreFactory() == nil {
			t.Fatal("两把密钥齐备时必须注入事务工厂")
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(*config.Config)
	}{
		{name: "missing_aes", mutate: func(cfg *config.Config) { cfg.GptRecharge.AESSecret = " " }},
		{name: "missing_index", mutate: func(cfg *config.Config) { cfg.GptRecharge.ContactIndexSecret = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(cfg)
			c := &Container{Config: cfg}
			if factory := c.RechargeTxStoreFactory(); factory != nil {
				t.Fatal("密钥缺失时不得注入事务工厂")
			}
			if keys := c.GptRechargeStoreKeys(); keys.Configured() {
				t.Fatalf("keys must report unconfigured: %+v", keys)
			}
		})
	}
}

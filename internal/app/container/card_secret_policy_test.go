package container

import (
	"testing"

	"github.com/dujiao-next/internal/config"
)

// TestRechargeCardSecretPolicyRequiresDedicatedKeys 守住缺陷 08 的装配侧：
// 只有 gpt_recharge 专用且相互独立的加密/指纹密钥才会构造出内部卡密策略；
// 缺项、同源或与联系方式密钥复用一律返回 nil，装配层据此拒绝开售。
func TestRechargeCardSecretPolicyRequiresDedicatedKeys(t *testing.T) {
	newContainer := func(mutate func(*config.Config)) *Container {
		cfg := &config.Config{}
		cfg.App.SecretKey = "app-secret-key-0123456789abcdef"
		cfg.GptRecharge.AESSecret = "contact-aes-secret-0123456789abcdef"
		cfg.GptRecharge.ContactIndexSecret = "contact-index-secret-0123456789ab"
		cfg.GptRecharge.RecoveryCodeSecret = "recovery-secret-0123456789abcdef"
		cfg.GptRecharge.CardSecretKey = "card-encrypt-secret-0123456789abc"
		cfg.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-secret-0123456789"
		if mutate != nil {
			mutate(cfg)
		}
		return &Container{Config: cfg}
	}

	t.Run("dedicated_keys_build_default_version", func(t *testing.T) {
		policy := newContainer(nil).CardSecretPolicy()
		if policy == nil {
			t.Fatal("专用密钥齐备时必须构造策略")
		}
		if policy.KeyVersion() != "v1" {
			t.Fatalf("key version=%q, want default v1", policy.KeyVersion())
		}
	})

	t.Run("explicit_version", func(t *testing.T) {
		policy := newContainer(func(cfg *config.Config) {
			cfg.GptRecharge.CardSecretKeyVersion = "v7"
		}).CardSecretPolicy()
		if policy == nil || policy.KeyVersion() != "v7" {
			t.Fatalf("policy=%v, want version v7", policy)
		}
	})

	t.Run("missing_fingerprint_key", func(t *testing.T) {
		policy := newContainer(func(cfg *config.Config) {
			cfg.GptRecharge.CardSecretFingerprintKey = ""
		}).CardSecretPolicy()
		if policy != nil {
			t.Fatal("缺指纹密钥时不得构造策略")
		}
	})

	t.Run("shared_with_contact_aes", func(t *testing.T) {
		policy := newContainer(func(cfg *config.Config) {
			cfg.GptRecharge.CardSecretKey = cfg.GptRecharge.AESSecret
		}).CardSecretPolicy()
		if policy != nil {
			t.Fatal("卡密密钥复用联系方式密钥时必须拒绝")
		}
	})

	t.Run("shared_with_contact_index", func(t *testing.T) {
		policy := newContainer(func(cfg *config.Config) {
			cfg.GptRecharge.CardSecretKey = cfg.GptRecharge.ContactIndexSecret
		}).CardSecretPolicy()
		if policy != nil {
			t.Fatal("卡密密钥复用联系索引密钥时必须拒绝")
		}
	})

	t.Run("fingerprint_shared_with_recovery", func(t *testing.T) {
		policy := newContainer(func(cfg *config.Config) {
			cfg.GptRecharge.CardSecretFingerprintKey = cfg.GptRecharge.RecoveryCodeSecret
		}).CardSecretPolicy()
		if policy != nil {
			t.Fatal("指纹密钥复用找回码密钥时必须拒绝")
		}
	})

	t.Run("encrypt_equals_fingerprint", func(t *testing.T) {
		policy := newContainer(func(cfg *config.Config) {
			cfg.GptRecharge.CardSecretFingerprintKey = cfg.GptRecharge.CardSecretKey
		}).CardSecretPolicy()
		if policy != nil {
			t.Fatal("加密密钥与指纹密钥同源时必须拒绝")
		}
	})
}

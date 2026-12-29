package publicconfigwiring

import (
	"testing"

	"github.com/dujiao-next/internal/config"
)

// 公开配置里的 verify_code_ttl_minutes 必须与发信/落库同一个 resolver：
// 与 userauthapp.ResolveVerifyCodeExpireMinutes 完全一致的兜底（≤0 → config.DefaultVerifyCodeExpireMinutes），不另存一份默认值。
func TestPublicConfigVerifyCodeTTLMinutes(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.Config
		want int
	}{
		{
			name: "zero falls back to 10",
			cfg:  &config.Config{Email: config.EmailConfig{VerifyCode: config.VerifyCodeConfig{ExpireMinutes: 0}}},
			want: 10,
		},
		{
			name: "negative falls back to 10",
			cfg:  &config.Config{Email: config.EmailConfig{VerifyCode: config.VerifyCodeConfig{ExpireMinutes: -5}}},
			want: 10,
		},
		{
			name: "configured value passes through",
			cfg:  &config.Config{Email: config.EmailConfig{VerifyCode: config.VerifyCodeConfig{ExpireMinutes: 15}}},
			want: 15,
		},
		{
			name: "nil cfg falls back to 10",
			cfg:  nil,
			want: 10,
		},
	}
	for _, test := range tests {
		adapter := publicConfigSettingsAdapter{cfg: test.cfg}
		if got := adapter.GetVerifyCodeTTLMinutes(); got != test.want {
			t.Fatalf("%s: GetVerifyCodeTTLMinutes() = %d, want %d", test.name, got, test.want)
		}
	}
}

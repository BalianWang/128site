package application

import (
	"testing"

	"github.com/dujiao-next/internal/config"
)

// 验证码有效期只有一个默认值（10 分钟）：发信、落库、公开配置都走 ResolveVerifyCodeExpireMinutes，
// 任何一处在别的地方再写一个 `10` 都会让页面提示和后端实际到期时间分叉。
func TestResolveVerifyCodeExpireMinutes(t *testing.T) {
	if config.DefaultVerifyCodeExpireMinutes != 10 {
		t.Fatalf("兜底有效期被改动：want 10, got %d", config.DefaultVerifyCodeExpireMinutes)
	}
	tests := []struct {
		name string
		in   int
		want int
	}{
		{name: "missing config falls back", in: 0, want: 10},
		{name: "negative falls back", in: -30, want: 10},
		{name: "one minute passes through", in: 1, want: 1},
		{name: "configured value passes through", in: 15, want: 15},
		{name: "large value passes through", in: 1440, want: 1440},
	}
	for _, test := range tests {
		got := ResolveVerifyCodeExpireMinutes(config.VerifyCodeConfig{ExpireMinutes: test.in})
		if got != test.want {
			t.Fatalf("%s: ResolveVerifyCodeExpireMinutes(%d) = %d, want %d", test.name, test.in, got, test.want)
		}
	}
	// 同结构的其它字段不参与：避免有人把"发送间隔"误当有效期读
	if got := ResolveVerifyCodeExpireMinutes(config.VerifyCodeConfig{SendIntervalSeconds: 600}); got != 10 {
		t.Fatalf("send interval must not leak into ttl: got %d", got)
	}
}

package credential

import (
	"testing"
	"time"
)

// nilStore 只用于构造服务：NewService 仅校验 store 非空，本文件的用例不落库。
type nilStore struct{ SessionStore }

// TestDefaultClockIsNotFrozen 守住默认时钟必须是"每次调用取当前时间"。
//
// 回归背景：Options.Now 缺省时曾写成 `now = time.Now().UTC`（漏括号），
// 这在 Go 里是把 `.UTC` 作为方法值绑定到 time.Now() 返回的那个 Time 值，
// 得到一个恒返回进程启动瞬间的时钟。后果是会话 ExpiresAt 被钉在
// "启动时刻 + 30m"：进程存活超过 30 分钟后，每个新提交的会话一落库就已过期，
// 下单链路全程 ErrSessionNotFound，充值单全量不可下。
func TestDefaultClockIsNotFrozen(t *testing.T) {
	svc := NewService(Options{Store: nilStore{}, AESSecret: "test-clock-secret"})

	first := svc.now()
	time.Sleep(10 * time.Millisecond)
	second := svc.now()

	if !second.After(first) {
		t.Fatalf("默认时钟被冻结：first=%s second=%s（毫秒级推进必须可见）", first, second)
	}
	if drift := time.Since(second); drift < 0 || drift > time.Second {
		t.Fatalf("默认时钟与真实时间偏差 %v，应接近 0", drift)
	}
}

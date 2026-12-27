package accountcheck

import (
	"testing"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// nilProbe 只用于构造服务：NewService 仅校验 probe 非空，本文件的用例不探测。
type nilProbe struct{ gptcontract.AccountProbe }

// TestDefaultClockIsNotFrozen 守住默认时钟必须是"每次调用取当前时间"。
//
// 回归背景：Options.Now 缺省时曾写成 `now = time.Now().UTC`（漏括号），
// 这在 Go 里是把 `.UTC` 作为方法值绑定到 time.Now() 返回的那个 Time 值，
// 得到一个恒返回进程启动瞬间的时钟。后果之一是缓存条目 expiresAt 恒晚于
// s.now()，60s TTL 永不生效：一次成功的 free 判定会在进程生命周期内被永久固化，
// 买家补订后仍会被当作可充值账号放行。
func TestDefaultClockIsNotFrozen(t *testing.T) {
	svc := NewService(Options{Probe: nilProbe{}})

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

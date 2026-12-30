package accountcheck

import (
	"context"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// 上游只接受 Free（无有效订阅）账号充值，所以"读不到订阅状态"与"核验被关掉"是同一件事：
// 都不能放行。核验被运维关闭时装配本闸门，而不是让端口为 nil —— nil 端口在订单侧等于
// 跳过核验（放行），那会把一次误配置直接变成"给在订账号重复收款"的资金事故。

// DisabledGate 是"核验已关闭"时装配的拒售闸门：结论恒为不可用，与上游探测失败的
// 处理路径完全一致（同一哨兵、同一 503 文案），因此关开关等价于停售充值单。
type DisabledGate struct {
	now func() time.Time
}

// 编译期确保拒售闸门同时满足下单闸门与提交回执两条消费侧端口。
var (
	_ gptcontract.SessionAccountChecker     = (*DisabledGate)(nil)
	_ gptcontract.SessionAccountSnapshotter = (*DisabledGate)(nil)
	_ gptcontract.AccountVerifier           = (*DisabledGate)(nil)
)

// NewDisabledGate 构造拒售闸门。
func NewDisabledGate() *DisabledGate {
	return &DisabledGate{now: func() time.Time { return time.Now().UTC() }}
}

// EnsureSessionRechargeable 恒拒：核验关闭期间不存在任何"可以充值"的账号。
func (g *DisabledGate) EnsureSessionRechargeable(context.Context, string, string, string) error {
	return gptcontract.ErrAccountCheckUnavailable
}

// VerifySessionRechargeable 与下单闸门保持同一 fail-closed 结论，且不返回身份。
func (g *DisabledGate) VerifySessionRechargeable(context.Context, string, string, string) (gptcontract.AccountIdentity, error) {
	return gptcontract.AccountIdentity{}, gptcontract.ErrAccountCheckUnavailable
}

// SnapshotBySession 返回与探测失败一致的不可用视图，让提交回执仍能告诉买家
// "读不到账号信息、下单会被拒"，而不是静默少一块。
func (g *DisabledGate) SnapshotBySession(context.Context, string, string, string) gptcontract.AccountSnapshot {
	return gptcontract.AccountSnapshot{
		CheckStatus:        gptcontract.AccountCheckUnavailable,
		SubscriptionStatus: gptcontract.SubscriptionUnknown,
		CheckedAt:          g.now(),
	}
}

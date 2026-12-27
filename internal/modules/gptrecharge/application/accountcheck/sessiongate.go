package accountcheck

import (
	"context"
	"time"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
)

// CredentialPeeker 是只读解凭据端口（credential.Service 实现）；适配器只取用
// accessToken，不接触密文、不推进会话状态、不写库。
type CredentialPeeker interface {
	PeekByRef(ctx context.Context, tenantID, browserDigest, ref string) (gptcontract.Credential, error)
}

// SessionGate 组合凭据只读端口与核验用例，分别服务下单闸门（Ensure）与提交回执
// （Snapshot）两条路径；accessToken 不出 gpt 模块。
type SessionGate struct {
	peeker  CredentialPeeker
	checker gptcontract.AccountChecker
}

// 编译期确保适配器满足两条消费侧端口。
var (
	_ gptcontract.SessionAccountChecker     = (*SessionGate)(nil)
	_ gptcontract.SessionAccountSnapshotter = (*SessionGate)(nil)
)

// NewSessionGate 构造适配器；peeker / checker 缺失时 fail-closed panic。
func NewSessionGate(peeker CredentialPeeker, checker gptcontract.AccountChecker) *SessionGate {
	if peeker == nil {
		panic("gpt recharge account check: peeker is nil")
	}
	if checker == nil {
		panic("gpt recharge account check: checker is nil")
	}
	return &SessionGate{peeker: peeker, checker: checker}
}

// EnsureSessionRechargeable 解凭据后交核验用例 fail-closed 判定；解凭据失败原样上抛
// （ErrSessionNotFound），不做放行兜底。
func (g *SessionGate) EnsureSessionRechargeable(ctx context.Context, tenantID, browserDigest, ref string) error {
	cred, err := g.peeker.PeekByRef(ctx, tenantID, browserDigest, ref)
	if err != nil {
		return err
	}
	return g.checker.EnsureRechargeable(ctx, tenantID, ref, cred.AccessToken)
}

// SnapshotBySession 解凭据后产出受控快照；解凭据失败回 unavailable 视图，不报错、
// 不回显任何凭据。
func (g *SessionGate) SnapshotBySession(ctx context.Context, tenantID, browserDigest, ref string) gptcontract.AccountSnapshot {
	cred, err := g.peeker.PeekByRef(ctx, tenantID, browserDigest, ref)
	if err != nil {
		return gptcontract.AccountSnapshot{
			CheckStatus:        gptcontract.AccountCheckUnavailable,
			SubscriptionStatus: gptcontract.SubscriptionUnknown,
			CheckedAt:          time.Now().UTC(),
		}
	}
	return g.checker.Snapshot(ctx, tenantID, ref, cred.AccessToken)
}

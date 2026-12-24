package gptrecharge

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWiringOrphanRecoveryBound 结构守卫：孤儿收款行回收端口必须在补偿扫描装配处接线。
// 该端口是接口类型，漏接只会让"支付已成功但无归属收款行"的类别静默失效（不报错、
// 不告警），与 C1 同类（实现了但没装配）。用源码结构断言防止后续重构悄悄摘掉。
func TestWiringOrphanRecoveryBound(t *testing.T) {
	raw, err := os.ReadFile("wiring.go")
	require.NoError(t, err)
	src := string(raw)

	require.Contains(t, src, "OrphanRecovery: orphanRecovery",
		"ReconcileOptions 必须显式传入孤儿回收端口")
	require.Contains(t, src, "orphanRecovery == nil",
		"孤儿回收端口缺失必须在启动期拒绝，而不是运行时静默跳过")
}

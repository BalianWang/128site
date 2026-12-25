package integrationtest

import (
	"testing"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"

	"github.com/stretchr/testify/require"
)

// TestRechargeTaskContactReadableAcrossRealContainers 是缺陷 09 的真实装配验收：
// 经真实容器（initRepositories 绑定的订单存储）在订单事务内创建的充值任务，
// 必须能被集合装配出来的读取侧（找回匹配、后台受控解密）按联系方式命中并解回明文。
func TestRechargeTaskContactReadableAcrossRealContainers(t *testing.T) {
	c := setupRechargeContainerCompliance(t, true)
	require.NotNil(t, c.GptRechargeStore, "充值读取侧必须已装配")

	const contact = "keys@example.com"
	err := c.OrderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		port, ok := any(tx).(gptcontract.RechargeTx)
		require.True(t, ok, "订单事务必须实现充值事务端口")
		return port.Recharge().CreateTask(&gptdomain.Task{
			TenantID:     "main",
			RequestKey:   "req-keys-1",
			ChildOrderID: 90001,
			Contact:      contact,
			Status:       gptdomain.StatusQueued,
		})
	})
	require.NoError(t, err, "订单事务内创建充值任务必须成功")

	tasks, total, err := c.GptRechargeStore.ListTasksFiltered(gptcontract.TaskListFilter{Contact: contact})
	require.NoError(t, err)
	require.Equal(t, int64(1), total, "读取侧必须能按联系方式索引命中写入侧的任务（缺陷 09 根因）")
	require.Len(t, tasks, 1)

	task := tasks[0]
	require.Empty(t, task.Contact, "明文联系方式不得落库")
	require.NotEmpty(t, task.ContactIndex)
	require.NotContains(t, task.ContactIndex, "keys@", "索引必须是不可反查的摘要")

	plaintext, err := c.GptRechargeStore.DecryptContactCiphertext(task.ContactCiphertext)
	require.NoError(t, err, "读取侧必须能用同一组密钥解回密文")
	require.Equal(t, contact, plaintext)
}

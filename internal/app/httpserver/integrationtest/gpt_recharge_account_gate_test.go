package integrationtest

import (
	"context"
	"errors"
	"testing"

	"github.com/dujiao-next/internal/app/container"
	"github.com/dujiao-next/internal/bootstrap/database/migrations"
	gptrechargebootstrap "github.com/dujiao-next/internal/bootstrap/gptrecharge"
	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	gptaccountcheck "github.com/dujiao-next/internal/modules/gptrecharge/application/accountcheck"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/platform/database/gormdb"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// setupAccountGateContainer 装配一个只关心账号核验闸门的容器；probeRaw 为
// gpt_recharge.account_probe_enabled 的原始配置值（空串表示"没配"）。
func setupAccountGateContainer(t *testing.T, probeRaw string) *container.Container {
	t.Helper()
	originalDB, originalLog := gormdb.DB, logger.L
	t.Cleanup(func() { gormdb.DB, logger.L = originalDB, originalLog })
	logger.L = zap.NewNop()
	require.NoError(t, gormdb.InitDB("sqlite", ":memory:", gormdb.DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"))
	db, err := gormdb.DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, migrations.AutoMigrate())

	cfg := &config.Config{}
	cfg.App.SecretKey = "integration-test-secret-key-with-32-bytes-long"
	cfg.JWT.SecretKey = "integration-test-jwt-secret-key-with-32-bytes-long"
	cfg.Web.AdminPath = "/admin"
	cfg.GptRecharge.CardSecretKey = "card-encrypt-key-30356"
	cfg.GptRecharge.CardSecretFingerprintKey = "card-fingerprint-key-30356"
	cfg.GptRecharge.AESSecret = "integration-aes-secret-0123456789abcdef01234567"
	cfg.GptRecharge.ContactIndexSecret = "integration-index-secret-0123456789abcdef01"
	cfg.GptRecharge.RecoveryCodeSecret = "integration-recovery-secret-0123456789abcdef"
	c, err := container.NewContainer(cfg)
	require.NoError(t, err)

	c.Config.GptRecharge.Enabled = true
	c.Config.GptRecharge.ProductID = "1001"
	c.Config.GptRecharge.MerchantBaseURL = "https://pay.example.com"
	c.Config.GptRecharge.MerchantAPIKey = "test-merchant-key"
	c.Config.GptRecharge.EpayVersion = "v1"
	c.Config.GptRecharge.AccountProbeEnabledRaw = probeRaw
	c.PaymentProviderRegistry.Register(constants.PaymentProviderEpay, "", fakeRechargeVerifier{})
	require.NoError(t, gptrechargebootstrap.Assemble(c))
	return c
}

// 开关显式关闭 → 装配拒售闸门：下单被拒（与"核验不可用"同一哨兵），提交回执仍带
// unavailable 快照，页面能告诉买家"读不到信息、下单会被拒"。
func TestAccountGateDisabledBySwitchRejectsEverything(t *testing.T) {
	c := setupAccountGateContainer(t, "false")
	require.NotNil(t, c.GptRechargeAccountGate, "闸门必须存在；nil 等于跳过核验")

	_, isDisabled := c.GptRechargeAccountGate.(*gptaccountcheck.DisabledGate)
	require.True(t, isDisabled, "开关关闭时必须装配拒售闸门，而不是真实探测闸门")

	err := c.GptRechargeAccountGate.EnsureSessionRechargeable(context.Background(), "main.example.test", "browser", "ref")
	require.ErrorIs(t, err, gptcontract.ErrAccountCheckUnavailable)

	snap := c.GptRechargeAccountGate.SnapshotBySession(context.Background(), "main.example.test", "browser", "ref")
	require.Equal(t, gptcontract.AccountCheckUnavailable, snap.CheckStatus)
	require.Equal(t, gptcontract.SubscriptionUnknown, snap.SubscriptionStatus)
}

// 开关缺配置（默认）→ 装配真实探测闸门：默认是"核验"，不是"跳过核验"。
func TestAccountGateDefaultsToRealProbe(t *testing.T) {
	c := setupAccountGateContainer(t, "")
	require.NotNil(t, c.GptRechargeAccountGate)

	_, isDisabled := c.GptRechargeAccountGate.(*gptaccountcheck.DisabledGate)
	require.False(t, isDisabled, "缺配置时不得退化成拒售闸门，也不得留 nil")
	_, isSession := c.GptRechargeAccountGate.(*gptaccountcheck.SessionGate)
	require.True(t, isSession, "缺配置时必须装配真实探测闸门")
}

// 看不懂的开关值（例如 yes/free）也按"启用核验"处理：宁可多探一次，不可少拦一次。
func TestAccountGateUnknownSwitchValueKeepsProbe(t *testing.T) {
	c := setupAccountGateContainer(t, "yes")
	_, isSession := c.GptRechargeAccountGate.(*gptaccountcheck.SessionGate)
	require.True(t, isSession)
}

// 兜底断言：拒售闸门与真实闸门都必须满足两个消费侧端口，否则装配期就编译不过——
// 这里显式再断言一次，防止有人把闸门换成只实现一半接口的类型。
func TestAccountGateImplementsBothPorts(t *testing.T) {
	var gate interface {
		gptcontract.SessionAccountChecker
		gptcontract.SessionAccountSnapshotter
	} = gptaccountcheck.NewDisabledGate()
	require.NotNil(t, gate)
	require.True(t, errors.Is(gate.EnsureSessionRechargeable(context.Background(), "t", "b", "r"),
		gptcontract.ErrAccountCheckUnavailable))
}

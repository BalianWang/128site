package gptrecharge

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/app/container"
	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	rechargepaymentapp "github.com/dujiao-next/internal/modules/payment/application/gptrecharge"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/provider"
	"github.com/dujiao-next/internal/shared/jsonmap"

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

// TestWiringExpiredOrdersBound 结构守卫（缺陷 37）：过期未付父单的取消端口必须在补偿
// 扫描装配处接线。它是接口类型，漏接只会让"超时取消消息丢失"这一类静默失灵——扫描
// 照常运行、心跳照常刷新、什么都不报，只是卡和未付占位永久泄漏。集成用例自己注入
// 适配器，绕不过这条源码断言（复审 N1）。
func TestWiringExpiredOrdersBound(t *testing.T) {
	raw, err := os.ReadFile("wiring.go")
	require.NoError(t, err)
	src := string(raw)

	require.Contains(t, src, "ExpiredOrders: NewOrderExpiredCanceller(c.OrderService)",
		"ReconcileOptions 必须显式传入过期未付父单取消端口")
	require.Contains(t, src, "errWiringExpiredCanceller",
		"订单关单入口缺失必须在启动期拒绝，而不是让补偿扫描静默跳过")
}

// TestWiringImmediateSubmitChannelsBound 结构守卫（缺陷 38）：受理即投查询
// 依赖把协调器注入提交编排服务。该字段是接口类型，漏接不会报错，只会让
// 每一次受理都退化成"等下一分钟扫描"——短窗口下就是错过窗口，且没有任何日志或告警。
// 这里按构造函数切片断言，防止后续重构悄悄摘掉。
func TestWiringImmediateSubmitChannelsBound(t *testing.T) {
	raw, err := os.ReadFile("wiring.go")
	require.NoError(t, err)
	src := string(raw)

	submitAt := strings.Index(src, "NewSubmitService(")
	require.GreaterOrEqual(t, submitAt, 0, "提交服务必须在 wiring 内构造")
	pollAt := strings.Index(src, "NewPollService(")
	require.GreaterOrEqual(t, pollAt, 0, "查询服务必须在 wiring 内构造")

	section := func(name string, from, to int) string {
		require.Less(t, from, to, name+" 构造位置异常")
		return src[from:to]
	}
	require.Regexp(t, `Queue:\s+coordinator,`, section("提交服务", submitAt, pollAt),
		"受理后必须能立刻投递单笔查询任务")
}

// verifierOnlyProvider 只用于装配期能力断言：验证"实现主动查单能力的 epay 适配器"能被识别。
type verifierOnlyProvider struct {
	paymentcontract.GatewayProvider
}

func (v *verifierOnlyProvider) VerifyRecharge(jsonmap.JSON, map[string][]string) (paymentcontract.EpayEvidence, error) {
	return paymentcontract.EpayEvidence{}, nil
}

func (v *verifierOnlyProvider) QueryRecharge(context.Context, jsonmap.JSON, string) (paymentcontract.EpayEvidence, error) {
	return paymentcontract.EpayEvidence{}, nil
}

func completeRechargeConfig() config.GptRechargeConfig {
	var cfg config.GptRechargeConfig
	cfg.ProductID = "1001"
	cfg.MerchantBaseURL = "https://merchant.example.com"
	cfg.MerchantAPIKey = "merchant-key"
	cfg.EpayVersion = "v1"
	cfg.AESSecret = "aes-secret-value"
	cfg.ContactIndexSecret = "index-secret-value"
	cfg.RecoveryCodeSecret = "recovery-secret-value"
	cfg.CardSecretKey = "card-encrypt-key-98140"
	cfg.CardSecretFingerprintKey = "card-fingerprint-key-98140"
	return cfg
}

// stubRechargeCreator 建单器替身：装配期只关心"有没有"，不外呼。
type stubRechargeCreator struct{}

func (stubRechargeCreator) CreateRechargePayment(context.Context, paymentcontract.RechargeCreateInput) (paymentcontract.PaymentStart, error) {
	return paymentcontract.PaymentStart{}, nil
}

func rechargeContainerWithVerifier(cfg config.GptRechargeConfig, withVerifier bool) *container.Container {
	c := &container.Container{Config: &config.Config{}}
	c.Config.GptRecharge = cfg
	c.Config.App.SecretKey = "app-secret"
	c.GptRechargeService = rechargepaymentapp.NewService(rechargepaymentapp.Options{Creator: stubRechargeCreator{}})
	// 过期未付父单兜底需要订单关单入口（缺陷 37）；装配期只断言非空，零值实例足够。
	c.OrderService = &orderapp.OrderService{}
	if withVerifier {
		registry := provider.NewRegistry()
		// 与真实装配一致：epay 是单一渠道类型，按 (providerType, "") 注册。
		registry.Register(constants.PaymentProviderEpay, "", &verifierOnlyProvider{})
		c.PaymentProviderRegistry = registry
	}
	return c
}

// TestAssemblyBlockerSeparatesSaleFromCapability 守住缺陷 14 的口径分离：
// 装配可用性只由配置完整性决定；启用时任何缺项仍是启动期错误（fail-closed），
// 关闭总开关时同一缺项降级为"跳过装配"，不得拖垮整站启动。
func TestAssemblyBlockerSeparatesSaleFromCapability(t *testing.T) {
	t.Run("complete_config_passes", func(t *testing.T) {
		require.NoError(t, assemblyBlocker(rechargeContainerWithVerifier(completeRechargeConfig(), true)))
	})

	t.Run("missing_verifier_blocks", func(t *testing.T) {
		require.ErrorIs(t, assemblyBlocker(rechargeContainerWithVerifier(completeRechargeConfig(), false)), errWiringVerifier)
	})

	t.Run("missing_payment_creator_blocks", func(t *testing.T) {
		// 缺陷 03：没有建单器的收款链路只会在落库 initiated 尝试后才失败，必须启动期拒绝。
		c := rechargeContainerWithVerifier(completeRechargeConfig(), true)
		c.GptRechargeService = rechargepaymentapp.NewService(rechargepaymentapp.Options{})
		require.ErrorIs(t, assemblyBlocker(c), errWiringPaymentCreator)
	})

	t.Run("missing_order_service_blocks", func(t *testing.T) {
		// 缺陷 37：超时取消消息丢失后需要补偿扫描兜底关单，缺订单关单入口时
		// 预占卡与未付占位会永久泄漏，必须启动期拒绝。
		c := rechargeContainerWithVerifier(completeRechargeConfig(), true)
		c.OrderService = nil
		require.ErrorIs(t, assemblyBlocker(c), errWiringExpiredCanceller)
	})

	t.Run("missing_merchant_config_blocks", func(t *testing.T) {
		cfg := completeRechargeConfig()
		cfg.MerchantAPIKey = ""
		require.ErrorIs(t, assemblyBlocker(rechargeContainerWithVerifier(cfg, true)), errWiringConfigMissing)
	})

	t.Run("unknown_version_blocks", func(t *testing.T) {
		cfg := completeRechargeConfig()
		cfg.EpayVersion = "v9"
		require.ErrorIs(t, assemblyBlocker(rechargeContainerWithVerifier(cfg, true)), errWiringConfigMissing)
	})

	t.Run("disabled_with_blocker_skips_instead_of_failing", func(t *testing.T) {
		cfg := completeRechargeConfig()
		cfg.Enabled = false
		cfg.MerchantAPIKey = ""
		// 关闭总开关且配置不全：Assemble 直接返回 nil（不触碰数据库），站点照常启动。
		require.NoError(t, Assemble(rechargeContainerWithVerifier(cfg, false)))
	})

	t.Run("enabled_with_blocker_fails_startup", func(t *testing.T) {
		cfg := completeRechargeConfig()
		cfg.Enabled = true
		cfg.MerchantAPIKey = ""
		require.ErrorIs(t, Assemble(rechargeContainerWithVerifier(cfg, false)), errWiringConfigMissing)
	})
}

// TestWiringAccountGateAlwaysInjected 结构守卫：账号核验闸门必须无条件注入订单侧。
// 核验关闭时注入的是拒售闸门（DisabledGate），而不是"不装配 = nil = 跳过核验"——
// nil 端口在订单侧等于放行，一次误配置就会变成给在订账号重复收款。
func TestWiringAccountGateAlwaysInjected(t *testing.T) {
	raw, err := os.ReadFile("wiring.go")
	require.NoError(t, err)
	src := string(raw)

	require.Contains(t, src, "gptaccountcheck.NewDisabledGate()",
		"核验关闭时必须装配拒售闸门，而不是留 nil")
	require.Contains(t, src, "c.OrderService.SetRechargeAccountChecker(accountGate)",
		"闸门必须注入订单侧")
	// 注入语句不得再被"开关打开"的分支包起来：两分支都要走到同一句注入。
	assembleAt := strings.Index(src, "accountGate = gptaccountcheck.NewSessionGate(")
	injectAt := strings.Index(src, "c.OrderService.SetRechargeAccountChecker(accountGate)")
	require.GreaterOrEqual(t, assembleAt, 0)
	require.Greater(t, injectAt, assembleAt, "注入语句必须在两分支汇合之后")
	between := src[assembleAt:injectAt]
	require.Contains(t, between, "} else {", "真核验与拒售闸门应是同一处 if/else 的两个分支")
}

type unsupportedDailyCounterOrderStore struct {
	ordercontract.Store
}

func TestBuildRechargeTestChannelFallsBackWhenCounterUnsupported(t *testing.T) {
	c := &container.Container{OrderStore: unsupportedDailyCounterOrderStore{}}
	channel := buildRechargeTestChannel(c, config.GptRechargeConfig{}, nil, nil)
	require.NotNil(t, channel)
	require.False(t, channel.Ready())
}

func TestBuildRechargeTestChannelAssemblesCounterAndConfig(t *testing.T) {
	c := &container.Container{
		OrderStore: ordergormstore.New(nil, "test-guest-credential-secret-with-32-bytes"),
	}
	channel := buildRechargeTestChannel(c, config.GptRechargeConfig{}, nil, nil)
	require.NotNil(t, channel)
	require.True(t, channel.IsTestSKU(gptcontract.TestSKUCode))
	require.False(t, channel.Ready(), "mock client readiness is explicitly false until Task 9")
}

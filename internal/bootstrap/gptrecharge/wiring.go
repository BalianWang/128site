package gptrecharge

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/app/container"
	"github.com/dujiao-next/internal/cache"
	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	auditlogapp "github.com/dujiao-next/internal/modules/auditlog/application"
	cardsecretrecharge "github.com/dujiao-next/internal/modules/cardsecret/application/recharge"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptaccountcheck "github.com/dujiao-next/internal/modules/gptrecharge/application/accountcheck"
	gptcredential "github.com/dujiao-next/internal/modules/gptrecharge/application/credential"
	gpttestchannel "github.com/dujiao-next/internal/modules/gptrecharge/application/testchannel"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptaccountprobe "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/accountprobe"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	gptmerchant "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/merchant"
	gptqueue "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/queueadapter"
	gptrouting "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/routingmerchant"
	gptversion "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/version"
	gpthttp "github.com/dujiao-next/internal/modules/gptrecharge/transport/http"
	orderapp "github.com/dujiao-next/internal/modules/order/application"
	orderrefund "github.com/dujiao-next/internal/modules/order/application/refund"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/queue"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/shopspring/decimal"
)

// 装配期错误：缺配置 / 缺能力一律 fail-closed，保持停卖，不静默放行。
var (
	errWiringConfigMissing = errors.New("gpt recharge: incomplete sale configuration")
	errWiringVerifier      = errors.New("gpt recharge: epay recharge verifier with query capability is required")
	errWiringMerchant      = errors.New("gpt recharge: upstream merchant client not configured")
)

// Assemble 装配订阅充值领域服务、协调器与上游适配；返回启动期校验错误。
//
// 总开关（gpt_recharge.enabled）只决定"是否允许新收款"，不决定"是否装配"：
// 关闭开关后仍装配存量能力，否则一旦关开关，已发出支付链接的订单就再也
// 无法核对到账、迟到款无法入异常、历史订单无法售后（缺陷 14）。装配可用性
// 由配置完整性决定；关闭开关且配置不全时跳过装配（站点照常启动，仅记日志）。
func Assemble(c *container.Container) error {
	if c == nil || c.Config == nil {
		return errors.New("gpt recharge: container is nil")
	}
	cfg := c.Config.GptRecharge
	blocker := assemblyBlocker(c)
	if !cfg.Enabled {
		if blocker != nil {
			logger.Infow("gpt_recharge_assembly_skipped", "reason", blocker.Error())
			return nil
		}
	} else if blocker != nil {
		return blocker
	}
	// 验款器已在 assemblyBlocker 内做非空断言；装配处不再持有额外引用。
	// 密钥只从容器取一次：写侧（订单事务）与读侧必须是同一组（缺陷 09）。
	store := gptgormstore.NewWithKeys(gormdb.DB, c.GptRechargeStoreKeys())

	coordinator := gptqueue.NewCoordinator(gptqueue.CoordinatorConfig{
		Client:       c.QueueClient,
		Redis:        cache.Client(),
		QueueEnabled: c.Config.Queue.Enabled,
		// 总开关关闭时停止自动出库（"只收不发"不是期望状态），存量实收仍可核对入账。
		SubmissionAllowed: cfg.SubmitAllowed && cfg.Enabled,
		QueueName:         queue.DefaultQueue,
	})

	resolver, err := gptversion.New(cfg.EpayVersion)
	if err != nil {
		return fmt.Errorf("%w: %v", errWiringConfigMissing, err)
	}

	merchantClient, err := gptmerchant.NewClient(gptmerchant.Config{
		BaseURL: cfg.MerchantBaseURL,
		APIKey:  cfg.MerchantAPIKey,
		// 契约版本为空时 AuthorizationContractReady() 为 false，开售闸门据此停售。
		ContractVersion: cfg.MerchantContractVersion,
	})
	if err != nil {
		return fmt.Errorf("%w: %v", errWiringMerchant, err)
	}

	reader := &orderSnapshotReader{orders: c.OrderStore}
	cards := &rechargeCards{
		secrets: cardsecretgormstore.NewRechargeStore(gormdb.DB),
		policy:  c.CardSecretPolicy(),
		orders:  c.OrderStore,
	}
	alerts := &alertSink{store: store, orders: c.OrderStore}

	// 熔断：状态持久在 settings 原子行，缺行首次初始化；统计 / 告警复用同一告警出口。
	breaker := gptapplication.NewBreaker(c.SettingService, alerts, nil)
	// 显式开售开关：状态持久在 settings 原子行，默认关闭；只能经受权端点改写，
	// 缺行 / 坏数据 / 读失败一律停售（判定每次读库，关闭立即生效）。
	saleSwitch := gptapplication.NewSaleSwitch(c.SettingService, alerts, nil)

	access := gptapplication.NewService(gptapplication.Options{
		Store:          store,
		Reader:         reader,
		AESSecret:      cfg.AESSecret,
		IndexSecret:    cfg.ContactIndexSecret,
		RecoverySecret: cfg.RecoveryCodeSecret,
	})

	// 买家会话凭据服务：提交 / 销毁 / 补交绑定；密文与带密钥摘要口径与任务仓储同源。
	sessionSvc := gptcredential.NewService(gptcredential.Options{
		Store:     store,
		Queue:     coordinator,
		AESSecret: cfg.AESSecret,
	})

	// 账号订阅核验：独立探测客户端 + 60s 内存缓存用例；适配器同时服务提交回执快照与
	// 下单闸门。上游只接受 Free（无有效订阅）账号充值，所以"读不到订阅状态"绝不放行：
	// 开关关闭时装配拒售闸门（结论恒为不可用），关掉核验等于停售充值单，而不是跳过核验。
	var accountGate container.GptRechargeAccountGate
	if cfg.AccountProbeEnabled() {
		probeClient, err := gptaccountprobe.NewClient(gptaccountprobe.Config{
			BaseURL: cfg.AccountProbeBaseURL,
			Timeout: cfg.AccountProbeTimeoutDuration(),
		})
		if err != nil {
			return fmt.Errorf("%w: account probe base url", errWiringConfigMissing)
		}
		accountChecker := gptaccountcheck.NewService(gptaccountcheck.Options{Probe: probeClient})
		accountGate = gptaccountcheck.NewSessionGate(sessionSvc, accountChecker)
	} else {
		// 拒售也要喊出来：值班的人要知道"充值单全被拒"是开关造成的，不是故障。
		logger.Errorw("gpt_recharge_account_probe_disabled",
			"effect", "all recharge orders are rejected with error.recharge_account_check_unavailable",
			"config", "gpt_recharge.account_probe_enabled",
			"action", "re-enable account probe to resume sales")
		accountGate = gptaccountcheck.NewDisabledGate()
	}
	c.GptRechargeAccountGate = accountGate
	// 漏注入等于闸门静默失效（fail-open），所以装配期就报错，不留静默降级。
	if c.OrderService == nil {
		return fmt.Errorf("%w: order service required by account gate", errWiringConfigMissing)
	}
	c.OrderService.SetRechargeAccountChecker(accountGate)
	// Mock 商户只在测试开关与网关配置齐备时构造；缺配置或非法 HTTPS 等构造失败
	// 一律降级为 nil（由测试通道统一记录固定 reason），绝不阻断真实四档装配。
	mockMerchant := buildMockMerchant(cfg)
	testChannel := buildRechargeTestChannel(c, cfg, accountGate, alerts, mockMerchant)
	c.OrderService.SetRechargeTestChannel(testChannel)
	c.GptRechargeTestChannel = testChannel

	// 真实/Mock 分流 Router 同时注入提交、轮询与补偿扫描；授权能力只委托真实客户端，
	// Mock 就绪与否都不能放行真实销售闸门（设计 §4.4）。
	router := gptrouting.New(merchantClient, mockMerchant, testChannel)

	// 确认即投建单、受理即投查询：两条即时通道复用同一个协调器，省掉一次分钟级空档，
	// 短授权窗口才赶得上（缺陷 38）。
	submit := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:       store,
		Merchant:    router,
		Gate:        coordinator,
		Queue:       coordinator,
		Cards:       cards,
		Alerts:      alerts,
		Reader:      reader,
		Sessions:    sessionSvc,
		Breaker:     breaker,
		AESSecret:   cfg.AESSecret,
		IndexSecret: cfg.ContactIndexSecret,
	})

	poll := gptapplication.NewPollService(gptapplication.PollOptions{
		Store:    store,
		Merchant: router,
		Cards:    cards,
		Gate:     coordinator,
		Alerts:   alerts,
		Sessions: sessionSvc,
		// 轮询按订单 SKU / Mock UUID 前缀选择通道专属商户槽；快照失败降级 unknown。
		Reader: reader,
	})

	// 孤儿收款行回收：支付已标记成功但未产生归属收款行的记录（歧义恢复、回调丢失）
	// 必须由补偿扫描兜住。端口 nil 会让该类别静默失效，因此这里显式装配并在下方断言。
	var orphanRecovery gptapplication.OrphanReceiptRecovery
	if c.GptRechargeService != nil {
		orphanRecovery = c.GptRechargeService
	}

	reconcile := gptapplication.NewReconcileService(gptapplication.ReconcileOptions{
		Store:          store,
		Submitter:      submit,
		Poller:         poll,
		Merchant:       router,
		Coordinator:    coordinator,
		Versions:       resolver,
		Alerts:         alerts,
		OrphanRecovery: orphanRecovery,
		// 超时取消消息丢失兜底：装配期已断言 OrderService 非空，这里不会有静默 nil（缺陷 37）。
		ExpiredOrders: NewOrderExpiredCanceller(c.OrderService),
		SaleDisabled:  !cfg.Enabled,
		// 上游受托授权契约未提供时 AuthorizationContractReady() 恒 false，销售闸门据此停售；
		// 与提交开关（coordinator.SubmissionAllowed）独立，任一不满足都停新售（缺陷 02）。
		// Router 只把该判断委托给真实商户；Mock 客户端的契约状态不参与放行。
		AuthCapability: router,
		Breaker:        breaker,
		SaleSwitch:     saleSwitch,
		// 对账批次在构造前按通道分区：Mock UUID 前缀或 MOCK001 快照决定 real/mock，
		// 同商户 / 版本 / 窗口的混合批会拆成独立槽位与上游查询。
		Reader: reader,
	})

	refund := orderrefund.NewRechargeRefundService(orderrefund.RechargeRefundOptions{
		OrderStore: c.OrderStore,
		Payments:   c.PaymentStore,
		Settings:   c.SettingService,
		Sessions:   store,
	})
	// 订单取消 / 超时关单后尽力而为擦除绑定会话；擦除失败不阻断关单结果。
	// 这里不写 if-nil 保护：assemblyBlocker 已断言 OrderService 非空，写成条件注入只会
	// 让"端口漏接 = 凭据永不擦除"这一类静默失效重新有机会发生。
	c.OrderService.SetRechargeSessionEraser(store)

	// 启动期非空断言：协调器 / 版本解析器 / 闸门任一缺失即拒绝装配，
	// 禁止运行时静默 nil。心跳新鲜度由 ReadyForSale 在入口处 fail-closed 判断。
	if coordinator == nil || resolver == nil || merchantClient == nil {
		return errors.New("gpt recharge: coordinator / version resolver / merchant must not be nil")
	}
	if orphanRecovery == nil {
		return errors.New("gpt recharge: orphan receipt recovery must not be nil")
	}

	// 收款服务在集成容器内先行构建，协调器与告警哨兵在此补齐：付款确认且会话可用时
	// 归属事务提交后由它投递建单消息，会话不可用时由它落告警。
	if c.GptRechargeService != nil {
		c.GptRechargeService.AttachRechargeQueue(coordinator)
		c.GptRechargeService.AttachRechargeAlerts(alerts)
	}

	c.GptRechargeStore = store
	c.OrderService.SetRechargeTaskLookup(store)
	c.GptRechargeCoordinator = coordinator
	c.GptRechargeAccess = access
	c.GptRechargeSession = sessionSvc
	c.GptRechargeSubmit = submit
	c.GptRechargePoll = poll
	c.GptRechargeReconcile = reconcile
	c.GptRechargeRefund = refund
	c.GptRechargeBreaker = breaker
	c.GptRechargeSaleSwitch = saleSwitch

	return nil
}

// buildRechargeTestChannel 装配 MOCK001 测试通道。每日计数依赖订单 GORM 仓储的
// 专属 SQL 实现；若当前订单仓储不满足计数端口，只把测试通道降级为关闭，不影响真实四档。
// mockMerchant 为模拟商户客户端：缺失或构造失败时 MockClientReady=false，通道
// Ready() 随之关闭；Router 仍可被构造，但 Mock 创建/查询会 fail-closed。
func buildRechargeTestChannel(
	c *container.Container,
	cfg config.GptRechargeConfig,
	verifier gptcontract.AccountVerifier,
	alerts gptcontract.AlertSink,
	mockMerchant gptcontract.Merchant,
) gptcontract.RechargeTestChannel {
	counter, ok := c.OrderStore.(gptcontract.DailyOrderCounter)
	if !ok {
		logger.Warnw("gpt_recharge_test_channels_unavailable",
			"reason", "daily_order_counter_unavailable")
		return gpttestchannel.NewDisabled()
	}

	channel := gpttestchannel.New(gpttestchannel.Options{
		Config:          cfg,
		MockClientReady: mockMerchant != nil,
		Verifier:        verifier,
		Counter:         counter,
		Alerts:          alerts,
	})
	if !channel.Ready() {
		// 只允许固定 reason 令牌；配置值、URL、密钥与上游自由文本一律不进日志。
		logger.Warnw("gpt_recharge_test_channel_disabled",
			"reason", "test_channel_not_ready")
	}
	return channel
}

// buildMockMerchant 按生产配置构造 MOCK001 模拟商户 HTTP 客户端。总开关关闭、
// 网关/密钥/契约版本任一缺失，或 NewClient 校验失败（如非 HTTPS）时返回 nil。
// 构造错误可能携带 URL 等配置细节，这里不记录原始 err；降级事实由测试通道统一以
// 固定事件 gpt_recharge_test_channel_disabled 输出。本函数不发起网络调用。
func buildMockMerchant(cfg config.GptRechargeConfig) gptcontract.Merchant {
	if !cfg.MockMerchantEnabled {
		return nil
	}
	if strings.TrimSpace(cfg.MockMerchantBaseURL) == "" ||
		strings.TrimSpace(cfg.MockMerchantAPIKey) == "" ||
		strings.TrimSpace(cfg.MockMerchantContractVersion) == "" {
		return nil
	}
	client, err := gptmerchant.NewClient(gptmerchant.Config{
		BaseURL:         cfg.MockMerchantBaseURL,
		APIKey:          cfg.MockMerchantAPIKey,
		ContractVersion: cfg.MockMerchantContractVersion,
	})
	if err != nil {
		return nil
	}
	return client
}

// assemblyBlocker 汇总装配期必需的配置与能力；返回 nil 表示可以装配。
// 启用时任何缺项都是启动期错误（fail-closed）；关闭总开关时调用方把它降级为
// "跳过装配"的日志理由，避免关开关就必须同时清空密钥这类脆弱的运维约束。
func assemblyBlocker(c *container.Container) error {
	if err := validateSettings(c.Config); err != nil {
		return err
	}
	if rechargeVerifier(c) == nil {
		// 验款能力断言：启动期拒绝 nil 且未实现主动查单能力的验款器。
		return errWiringVerifier
	}
	if c.CardSecretPolicy() == nil {
		// 卡密策略缺失：内部卡无法安全入库（导入一律拒绝），已入库的卡也无法解密外发，
		// 开售只会在提交边界卡死，因此装配期直接拒绝（缺陷 08）。
		return errWiringCardSecretPolicy
	}
	if c.GptRechargeService == nil || !c.GptRechargeService.PaymentCreatorReady() {
		// 建单能力断言：没有建单器的收款链路只会在落库 initiated 尝试之后才失败，
		// 重试也只会返回 processing。开售前必须拒绝装配（缺陷 03）。
		return errWiringPaymentCreator
	}
	if c.OrderService == nil {
		// 过期未付父单兜底需要订单侧的关单入口。缺失时超时取消消息一旦丢失，预占卡与
		// 未付占位将永久泄漏且无人兜底，因此装配期直接拒绝（缺陷 37）。
		return errWiringExpiredCanceller
	}
	return nil
}

// errWiringExpiredCanceller 订单关单入口缺失：过期未付父单无法被补偿扫描兜底。
var errWiringExpiredCanceller = errors.New("gpt recharge: order service (expired order canceller) not assembled")

// OrderExpiredCanceller 把订单服务适配为补偿扫描的"过期未付父单取消"端口。
// 只使用其关单语义（到期判定、到期时再核实收、释放预留卡与未付占位都在订单侧完成），
// 关单后的订单快照不参与编排（缺陷 37）。
//
// 导出供集成用例按真实接线装配：补偿扫描与超时取消消息必须走同一个关单入口，
// 测试里另造适配器会绕过这层接线。
type OrderExpiredCanceller struct {
	orders *orderapp.OrderService
}

// NewOrderExpiredCanceller 用真实订单服务构造关单端口；orders 为 nil 时
// 端口调用返回错误（不静默成功），装配期已保证非空。
func NewOrderExpiredCanceller(orders *orderapp.OrderService) *OrderExpiredCanceller {
	return &OrderExpiredCanceller{orders: orders}
}

func (e *OrderExpiredCanceller) CancelExpiredOrder(ctx context.Context, orderID uint) error {
	if e == nil || e.orders == nil {
		return errors.New("gpt recharge: order service unavailable")
	}
	_, err := e.orders.CancelExpiredOrder(ctx, orderID)
	return err
}

// errWiringCardSecretPolicy 内部卡密策略缺失：加密/指纹密钥未配置或同源。
var errWiringCardSecretPolicy = errors.New("gpt recharge: card secret policy (encrypt + fingerprint keys) not assembled")

// errWiringPaymentCreator 建单器缺失：充值收款无法生成支付链接。
var errWiringPaymentCreator = errors.New("gpt recharge: payment creator (recharge creation path) not assembled")

// rechargeVerifier 取出实现了充值主动查单能力的 epay 验款器；缺失返回 nil。
func rechargeVerifier(c *container.Container) paymentcontract.EpayRechargeVerifier {
	if c.PaymentProviderRegistry == nil {
		return nil
	}
	adapter, ok := c.PaymentProviderRegistry.Lookup(constants.PaymentProviderEpay, "")
	if !ok {
		return nil
	}
	verifier, implements := adapter.(paymentcontract.EpayRechargeVerifier)
	if !implements {
		return nil
	}
	return verifier
}

// Handlers 是充值 HTTP 入口装配结果。
type Handlers struct {
	Storefront *gpthttp.StorefrontHandler
	Access     *gpthttp.Handler
	Sessions   *gpthttp.SessionHandler
	Admin      *gpthttp.AdminHandler
	// Inventory 是内部卡库存只读汇总入口；卡密仓储与商品读端口齐备时才装配，
	// 未装配时路由层不注册（后台建品/导入之外仍能看到四档可发量）。
	Inventory *gpthttp.InventoryHandler
}

// New 装配充值 HTTP 处理器。路由按"是否已装配领域服务"注册，而不是按总开关：
// 关闭开关后仍要能查看/核对存量订单与售后（新收款由闸门拒绝）。未装配时返回
// nil 处理器，路由层不注册。
func New(c *container.Container) Handlers {
	var storefront *gpthttp.StorefrontHandler
	var accessHandler *gpthttp.Handler
	var sessionHandler *gpthttp.SessionHandler
	var admin *gpthttp.AdminHandler
	if c.GptRechargeStore != nil && c.GptRechargeService != nil {
		resolver := &orderNoResolver{}
		if concrete, ok := c.OrderStore.(*ordergormstore.Store); ok {
			resolver.store = concrete
		}
		accessHandler = gpthttp.NewHandler(c.GptRechargeAccess, resolver, nil)
		sessionHandler = gpthttp.NewSessionHandler(c.GptRechargeSession, resolver)
		if c.GptRechargeAccountGate != nil {
			sessionHandler.SetAccountSnapshotter(c.GptRechargeAccountGate)
		}
		plans := &rechargePlanCatalog{
			skus:      c.ProductSKURepo,
			products:  c.ProductRepo,
			stock:     c.CardSecretRepo,
			productID: c.OrderService.RechargeProductID(),
			// 每次取目录都现读站点币种：装配期缓存会让后台改币种对前台完全不生效。
			currency: func() string { return catalogCurrency(c.SettingService) },
			// 目录可售与下单、发起支付共用支付服务的收款资格判定（缺陷 N20）。
			collectable: c.GptRechargeService.RechargeCollectable,
			// 与订单服务共用同一个 MOCK001 测试通道策略（Task 7）。
			testPolicy: c.GptRechargeTestChannel,
		}
		storefront = gpthttp.NewStorefrontHandler(
			accessHandler,
			c.OrderService,
			c.GptRechargeService,
			c.GptRechargeReconcile,
			plans,
			resolver,
			c.Config.GptRecharge.CSRFTokenSecret(c.Config.App.SecretKey),
		)
		admin = gpthttp.NewAdminHandler(
			c.GptRechargeStore,
			&orderSummaryReader{store: c.OrderStore},
			c.GptRechargeStore,
			&auditRevealSink{svc: c.AuthzAuditService},
			c.GptRechargeRefund,
			c.GptRechargePoll,
			c.GptRechargePoll,
			c.GptRechargePoll,
			c.GptRechargeSession,
			c.GptRechargeBreaker,
			c.GptRechargeSaleSwitch,
		)
	}
	inventory := newRechargeInventory(c.ProductRepo, c.ProductSKURepo, c.CardSecretRepo)
	return Handlers{Storefront: storefront, Access: accessHandler, Sessions: sessionHandler, Admin: admin,
		Inventory: gpthttp.NewInventoryHandler(inventory)}
}

// auditRevealSink 把权限审计服务适配为联系方式明文查看留痕端口；
// 服务缺失或写入失败向上返回错误，由传输层 fail-closed 拒绝明文。
type auditRevealSink struct {
	svc *auditlogapp.AuthzService
}

func (a *auditRevealSink) RecordContactReveal(entry gpthttp.AuditRecord) error {
	if a == nil || a.svc == nil {
		return errors.New("gpt recharge: audit recorder unavailable")
	}
	detail := jsonmap.JSON{"source_ip": entry.SourceIP}
	for k, v := range entry.Detail {
		detail[k] = v
	}
	return a.svc.Record(auditlogapp.AuthzRecord{
		OperatorAdminID: entry.OperatorAdminID,
		Action:          entry.Action,
		Object:          entry.Object,
		Method:          entry.Method,
		Detail:          detail,
	})
}

// orderNoResolver 按订单号解析父单；仅限充值匿名访问等已校验访问权的窄场景。
type orderNoResolver struct {
	store *ordergormstore.Store
}

func (r *orderNoResolver) GetAnyByOrderNo(orderNo string) (*orderdomain.Order, error) {
	if r == nil || r.store == nil {
		return nil, errors.New("order resolver unavailable")
	}
	return r.store.GetAnyByOrderNo(orderNo)
}

// GetAnyByID 供找回响应把内部父单 ID 换成公开订单号（缺陷 24）。
func (r *orderNoResolver) GetAnyByID(id uint) (*orderdomain.Order, error) {
	if r == nil || r.store == nil || id == 0 {
		return nil, errors.New("order resolver unavailable")
	}
	return r.store.GetByID(id)
}

// orderSummaryReader 把订单仓储适配为后台批量读取订单展示快照的窄端口；
// 一次 IN 查询回填 order_no / sku / amount / currency / paid_at，避免列表内 N+1。
type orderSummaryReader struct {
	store ordercontract.Store
}

func (r *orderSummaryReader) GetOrderSummariesByIDs(orderIDs []uint) (map[uint]gpthttp.OrderSummary, error) {
	if r == nil || r.store == nil || len(orderIDs) == 0 {
		return map[uint]gpthttp.OrderSummary{}, nil
	}
	orders, err := r.store.GetByIDsWithChildren(orderIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[uint]gpthttp.OrderSummary, len(orders))
	for _, order := range orders {
		summary := gpthttp.OrderSummary{
			OrderNo:  order.OrderNo,
			Currency: order.Currency,
			PaidAt:   order.PaidAt,
			// 金额以 decimal String() 输出定长字符串，不经 float64 中转。
			Amount:  order.OnlinePaidAmount.Decimal.String(),
			SKUCode: orderSKUCode(&order),
		}
		out[order.ID] = summary
	}
	return out, nil
}

// orderSnapshotReader 把订单仓储只读适配为充值访问快照端口。
type orderSnapshotReader struct {
	orders ordercontract.Store
}

func (r *orderSnapshotReader) GetRechargeOrderSnapshot(orderID uint) (gptcontract.OrderSnapshot, error) {
	if r == nil || r.orders == nil {
		return gptcontract.OrderSnapshot{}, errors.New("order reader unavailable")
	}
	order, err := r.orders.GetByID(orderID)
	if err != nil || order == nil {
		return gptcontract.OrderSnapshot{}, errors.New("order not found")
	}
	snapshot := gptcontract.OrderSnapshot{
		OrderNo:   order.OrderNo,
		Amount:    order.OnlinePaidAmount.Decimal.String(),
		Currency:  order.Currency,
		Status:    order.Status,
		ExpiresAt: order.ExpiresAt,
		BizType:   order.BizType,
		SKUCode:   orderSKUCode(order),
	}
	return snapshot, nil
}

// orderSKUCode 取订单的套餐编码：专用下单把订单项挂在子单上，父单本身无订单项，
// 因此先看父单、再按子单顺序找第一个带订单项的子单。两处只读展示共用同一口径。
func orderSKUCode(order *orderdomain.Order) string {
	if order == nil {
		return ""
	}
	if code := skuCodeOfItems(order.Items); code != "" {
		return code
	}
	for i := range order.Children {
		if code := skuCodeOfItems(order.Children[i].Items); code != "" {
			return code
		}
	}
	return ""
}

func skuCodeOfItems(items []orderdomain.OrderItem) string {
	for i := range items {
		// 下单快照写入键见 order/application 的 SKUSnapshotJSON 构造，唯一口径为 sku_code。
		if code, ok := items[i].SKUSnapshotJSON["sku_code"].(string); ok && strings.TrimSpace(code) != "" {
			return code
		}
	}
	return ""
}

// rechargePlanCatalog 把商品 / SKU 仓储与内部卡库存拼成前台套餐目录读取端口。
//
// 可售标记与实际下单侧同口径（缺陷 31）：商品必须存在且已上架、SKU 启用、价格为正，
// 并且该 SKU 还有可用内部卡。只看"SKU 启用 + 正价"会让商品下架、缺货、卡全被隔离的套餐
// 依然显示可售，买家点进去必然失败。售罄档不剔除：条目照常返回，available=0、
// saleable=false，由前端置灰。币种每次读取，运营改站点币种后立即生效，不再停在
// 装配那一刻。展示只是提示，成交仍由下单事务内的校验与预占最终裁决。
type rechargePlanCatalog struct {
	skus      productcontract.SKURepository
	products  inventoryProductReader
	stock     cardsecretcontract.RechargeStockReader
	currency  func() string
	productID uint
	// testPolicy 是 MOCK001 内部测试通道策略（与订单服务同一实例）。未注入或未就绪时，
	// 任何查询都不会返回测试档；显式查询测试套餐但未放行时返回空目录（不回落真实四档）。
	testPolicy rechargeTestPlanPolicy
	// collectable 判定"这个金额按当前支付渠道现在收得到钱"，与下单、发起支付共用
	// 支付服务的同一实现（缺陷 N20）。缺失时按不可售处理，不猜。
	collectable func(amount decimal.Decimal) error
}

// rechargeTestPlanPolicy 是套餐目录对测试通道的最小依赖，由
// gptcontract.RechargeTestChannel 满足。
type rechargeTestPlanPolicy interface {
	Ready() bool
	CatalogFor(planQuery string) (includeTest, onlyTest bool)
}

// isExplicitTestPlanQuery 判断原始 plan 查询是否明确指向内部测试套餐
// （支持套餐码 mock001 或 SKU 码 MOCK001，大小写/空格由 Normalize 口径处理）。
func isExplicitTestPlanQuery(planQuery string) bool {
	code, ok := gptcontract.SKUCodeForPlan(strings.TrimSpace(planQuery))
	return ok && gptcontract.IsInternalTestSKU(code)
}

func (r *rechargePlanCatalog) Plans(_ context.Context, planQuery string) ([]gpthttp.PlanItem, error) {
	if r == nil || r.productID == 0 || r.skus == nil {
		return nil, nil
	}
	// 缺端口时不猜库存：直接按"无可售套餐"处理，宁可少展示也不展示点了必失败的条目。
	if r.products == nil || r.stock == nil {
		return nil, nil
	}
	product, err := r.products.GetByID(strconv.FormatUint(uint64(r.productID), 10))
	if err != nil || product == nil {
		return nil, nil
	}
	// 商品下架或不再是充值用途：整体不可售，返回空目录（前端按"暂未开放"渲染）。
	if !product.IsActive || strings.TrimSpace(product.FulfillmentType) != constants.FulfillmentTypeGPTRecharge {
		return nil, nil
	}

	// 测试档查询策略：默认目录（空/非法 plan）永远排除 MOCK001；只有通道就绪且
	// CatalogFor 放行时才允许包含测试档。显式查询 mock001 但未就绪/未放行时直接空目录，
	// 不能回落成真实四档，避免内部入口在关闭状态下泄漏真实套餐目录。
	ready := r.testPolicy != nil && r.testPolicy.Ready()
	includeTest, onlyTest := false, false
	if ready {
		includeTest, onlyTest = r.testPolicy.CatalogFor(planQuery)
	}
	if isExplicitTestPlanQuery(planQuery) && !onlyTest {
		return nil, nil
	}

	list, err := r.skus.ListByProduct(r.productID, true)
	if err != nil {
		return nil, err
	}
	counts, err := r.stock.CountRechargeBySKU(r.productID)
	if err != nil {
		return nil, err
	}
	// 隔离卡不解除占用但也不能发，只有 available 且未隔离的卡算可用余量。
	available := make(map[uint]int64, len(counts))
	for _, count := range counts {
		if count.Quarantined || count.Status != cardsecretdomain.StatusAvailable {
			continue
		}
		available[count.SKUID] += count.Total
	}
	currency := constants.SiteCurrencyDefault
	if r.currency != nil {
		currency = r.currency()
	}
	currencyMatched := strings.EqualFold(strings.TrimSpace(currency), constants.SiteCurrencyDefault)
	items := make([]gpthttp.PlanItem, 0, len(list))
	for _, sku := range list {
		code, ok := gptcontract.NormalizeSKUCode(sku.SKUCode)
		if !ok {
			continue
		}
		isTestSKU := gptcontract.IsInternalTestSKU(code)
		if onlyTest {
			// 显式测试查询：目录只允许出现 MOCK001。
			if !isTestSKU {
				continue
			}
		} else if isTestSKU && !includeTest {
			// 默认/真实档查询以及未放行的测试查询：MOCK001 绝不混入公开目录。
			continue
		}
		price := sku.PriceAmount.Decimal.Round(2)
		// 非库存条件：SKU 启用、正价、站点币种 CNY、当前渠道确实收得到钱。这些不满足的套餐
		// 不进目录；库存为 0 不再剔除条目——售罄档照常返回，只把 Saleable 置 false，
		// 前端据此置灰并提示，而不是让套餐从目录里消失。
		if !currencyMatched || !sku.IsActive ||
			!price.GreaterThan(decimal.Zero) || !r.collectableOK(price) {
			continue
		}
		stock := available[sku.ID]
		// 真实售罄档保留并置灰；内部测试档是显式查询入口，无可用卡时按“不可售即空”处理。
		if onlyTest && stock <= 0 {
			continue
		}
		items = append(items, gpthttp.PlanItem{
			SKUID:     sku.ID,
			SKUCode:   code,
			Name:      code,
			Price:     sku.PriceAmount.String(),
			Currency:  currency,
			Saleable:  stock > 0,
			Available: stock,
		})
	}
	return items, nil
}

// collectableOK 用支付侧同一实现判定收款资格；端口缺失（未装配收款链路）一律不可售。
func (r *rechargePlanCatalog) collectableOK(amount decimal.Decimal) bool {
	if r == nil || r.collectable == nil {
		return false
	}
	return r.collectable(amount) == nil
}

// catalogCurrency 读取站点币种；设置服务缺失或读取失败时回落到默认币种。
func catalogCurrency(svc *settingsapp.Service) string {
	if svc == nil {
		return constants.SiteCurrencyDefault
	}
	currency, err := svc.GetSiteCurrency(constants.SiteCurrencyDefault)
	if err != nil {
		return constants.SiteCurrencyDefault
	}
	return currency
}

// rechargeCards 把内部卡密仓储适配为提交边界预留卡读取端口。
//
// 内部卡在库里只有密文（缺陷 08）：外发前必须在本边界解密，并用指纹复核解密结果，
// 同时校验唯一预留、密钥版本与套餐归属；任何一项不成立都拒发，绝不把密文当卡密钥
// 发给商户（那样正常上游明文回包也永远匹配不上）。
type rechargeCards struct {
	secrets interface {
		// 完整预留关系（含隔离卡）用于区分"无预留卡"与"预留卡被隔离"（缺陷 N14）。
		ListReservedByChildOrderID(childID uint) ([]cardsecretdomain.Secret, error)
		// 可外发预留卡（排除隔离卡）：隔离卡一律不得分配（缺陷 08）。
		ListReleasableReservedByChildOrderID(childID uint) ([]cardsecretdomain.Secret, error)
		// QuarantineReserved 把本子单预留卡标记为风险隔离。
		QuarantineReserved(cardID, childID uint, now time.Time) error
	}
	policy *cardsecretrecharge.Policy
	orders rechargeChildOrderReader
}

// rechargeChildOrderReader 只读子单（含明细）：套餐归属比对只需要这一条能力。
type rechargeChildOrderReader interface {
	GetByID(id uint) (*orderdomain.Order, error)
}

var (
	// ErrCardSourceUnavailable 卡密来源或密钥策略未装配。
	ErrCardSourceUnavailable = errors.New("gpt recharge: card source unavailable")
	// ErrCardReservationAmbiguous 同一子单存在多张预留卡，无法确定外发哪一张。
	ErrCardReservationAmbiguous = errors.New("gpt recharge: reserved card is not unique")
	// ErrCardKeyVersionUnsupported 卡密密钥版本与当前策略不一致（需先轮换旧版本密钥）。
	ErrCardKeyVersionUnsupported = errors.New("gpt recharge: card secret key version unsupported")
	// ErrCardKeyUnreadable 卡密密文无法用当前密钥解开。
	ErrCardKeyUnreadable = errors.New("gpt recharge: card secret cannot be opened")
	// ErrCardFingerprintMismatch 解密结果与库内指纹不一致（密钥错误或数据被改写）。
	ErrCardFingerprintMismatch = errors.New("gpt recharge: card secret fingerprint mismatch")
	// ErrCardPlanMismatch 预留卡的套餐与子单套餐不一致。
	ErrCardPlanMismatch = errors.New("gpt recharge: reserved card does not belong to the ordered plan")
)

func (r *rechargeCards) ReservedRechargeCard(childID uint) (gptcontract.ReservedCard, error) {
	if r == nil || r.secrets == nil || r.policy == nil || r.orders == nil {
		return gptcontract.ReservedCard{}, ErrCardSourceUnavailable
	}
	// 发卡只看可外发的预留卡：隔离卡一律不得分配（缺陷 08）。但"没有卡"与"卡被隔离"
	// 必须区分——后者不是库存缺失，而是需要人工处置的事实（缺陷 N14）。
	secrets, err := r.secrets.ListReleasableReservedByChildOrderID(childID)
	if err != nil {
		return gptcontract.ReservedCard{}, err
	}
	if len(secrets) == 0 {
		all, err := r.secrets.ListReservedByChildOrderID(childID)
		if err != nil {
			return gptcontract.ReservedCard{}, err
		}
		if len(all) > 0 {
			return gptcontract.ReservedCard{}, gptcontract.ErrReservedCardQuarantined
		}
		return gptcontract.ReservedCard{}, nil
	}
	if len(secrets) > 1 {
		// 同一子单两张预留卡：无法判定外发哪一张，宁可拒发转人工。
		return gptcontract.ReservedCard{}, ErrCardReservationAmbiguous
	}
	card := secrets[0]
	if card.Purpose != cardsecretrecharge.Purpose {
		return gptcontract.ReservedCard{}, ErrCardSourceUnavailable
	}
	if card.KeyVersion == nil || strings.TrimSpace(*card.KeyVersion) != r.policy.KeyVersion() {
		return gptcontract.ReservedCard{}, ErrCardKeyVersionUnsupported
	}
	plain, err := r.policy.Open(card.Secret)
	if err != nil {
		return gptcontract.ReservedCard{}, ErrCardKeyUnreadable
	}
	if card.Fingerprint == nil || r.policy.Fingerprint(plain) != *card.Fingerprint {
		return gptcontract.ReservedCard{}, ErrCardFingerprintMismatch
	}
	// 套餐归属：子单唯一明细的 SKU 必须与预留卡 SKU 一致，跨套餐发卡等于错发。
	order, err := r.orders.GetByID(childID)
	if err != nil {
		return gptcontract.ReservedCard{}, err
	}
	if order == nil || len(order.Items) != 1 || order.Items[0].SKUID != card.SKUID {
		return gptcontract.ReservedCard{}, ErrCardPlanMismatch
	}
	// 套餐归属：预留卡前缀必须与订单不可变快照的套餐编码同属一个套餐（契约层单点映射）：
	// 对不上说明预留卡不属于本单套餐（跨套餐发卡等于错发，缺陷 N04 外发前这道闸）。
	// 命中后返回的套餐码供受理时核对上游回执的 plan_type。
	planCode, ok := gptcontract.MatchSKUPlan(skuCodeOfItems(order.Items), plain)
	if !ok {
		return gptcontract.ReservedCard{}, ErrCardPlanMismatch
	}
	return gptcontract.ReservedCard{
		CardID:   card.ID,
		SKUID:    card.SKUID,
		CardKey:  plain,
		PlanCode: planCode,
	}, nil
}

// IsolateReservedCard 把本子单预留卡标记为风险隔离：不回池、不核销、不可分配。
// 仅隔离既有预留关系，不释放占用；端口缺失或卡已不持有本子单时返回错误，由调用方告警。
func (r *rechargeCards) IsolateReservedCard(childID, cardID uint) error {
	if r == nil || r.secrets == nil {
		return ErrCardSourceUnavailable
	}
	return r.secrets.QuarantineReserved(cardID, childID, time.Now().UTC())
}

// alertSink 缺通知出口时的兜底告警：只保留本地日志证据，不产生外部副作用。
// store / orders 仅用于在告警时补登订单号，便于跨表排查；解析失败不影响告警本身。
type alertSink struct {
	store  gptcontract.Store
	orders ordercontract.Store
}

func (a *alertSink) AlertRecharge(kind string, taskID uint, attemptNo int, detail string) {
	orderNo := ""
	if a != nil && a.store != nil && taskID != 0 {
		if task, err := a.store.GetTaskByID(taskID); err == nil && task != nil &&
			task.ParentOrderID != nil && a.orders != nil {
			if order, err := a.orders.GetByID(*task.ParentOrderID); err == nil && order != nil {
				orderNo = order.OrderNo
			}
		}
	}
	logger.Warnw("gpt_recharge_alert", "kind", kind, "task_id", taskID, "attempt", attemptNo,
		"order_no", orderNo, "detail", detail)
}

// 编译期确保装配结果满足领域端口。
var (
	_ gptcontract.RechargeCardSource  = (*rechargeCards)(nil)
	_ gptcontract.OrderSnapshotReader = (*orderSnapshotReader)(nil)
	_ gptcontract.AlertSink           = (*alertSink)(nil)
)

// inventoryProductReader / inventorySKUReader / inventoryStockReader 是库存汇总
// 只依赖的最小读端口：商品（判定充值用途）、SKU（编码映射）与内部卡计数。
type inventoryProductReader interface {
	GetByID(id string) (*productdomain.Product, error)
}

type inventorySKUReader interface {
	ListByProduct(productID uint, onlyActive bool) ([]productdomain.ProductSKU, error)
}

// rechargeInventory 把商品读写端口与卡密库存计数拼成后台只读汇总端口。
// 只有计数流出：不读码体、不写库，商品不是充值用途一律按非法请求拒绝。
type rechargeInventory struct {
	products inventoryProductReader
	skus     inventorySKUReader
	stock    cardsecretcontract.RechargeStockReader
}

func newRechargeInventory(products inventoryProductReader, skus inventorySKUReader, stock cardsecretcontract.RechargeStockReader) *rechargeInventory {
	if products == nil || skus == nil || stock == nil {
		return nil
	}
	return &rechargeInventory{products: products, skus: skus, stock: stock}
}

// RechargeInventory 汇总该商品各 SKU 的内部卡数量。商品不存在、已删除或不是
// gpt_recharge 用途时返回 ErrInventoryProductInvalid，避免用普通商品探测内部卡。
func (r *rechargeInventory) RechargeInventory(productID uint) ([]gptcontract.RechargeInventoryRow, error) {
	if r == nil || productID == 0 {
		return nil, gptcontract.ErrInventoryProductInvalid
	}
	product, err := r.products.GetByID(strconv.FormatUint(uint64(productID), 10))
	if err != nil || product == nil {
		return nil, gptcontract.ErrInventoryProductInvalid
	}
	if strings.TrimSpace(product.FulfillmentType) != constants.FulfillmentTypeGPTRecharge {
		return nil, gptcontract.ErrInventoryProductInvalid
	}
	skus, err := r.skus.ListByProduct(productID, false)
	if err != nil {
		return nil, err
	}
	counts, err := r.stock.CountRechargeBySKU(productID)
	if err != nil {
		return nil, err
	}

	rows := make([]gptcontract.RechargeInventoryRow, 0, len(skus))
	index := make(map[uint]int, len(skus))
	for _, sku := range skus {
		code := strings.ToUpper(strings.TrimSpace(sku.SKUCode))
		if normalized, ok := gptcontract.NormalizeSKUCode(code); ok {
			code = normalized
		}
		index[sku.ID] = len(rows)
		rows = append(rows, gptcontract.RechargeInventoryRow{SKUID: sku.ID, SKUCode: code})
	}
	for _, count := range counts {
		position, ok := index[count.SKUID]
		if !ok {
			// 计数里出现不属于该商品的 SKU 说明数据越界，按错误上抛而不是静默丢弃。
			return nil, gptcontract.ErrInventoryProductInvalid
		}
		row := &rows[position]
		switch {
		case count.Quarantined:
			// 隔离卡不解除占用，但仍不算可发；单独计数便于运营排查。
			row.Quarantined += count.Total
		case count.Status == cardsecretdomain.StatusAvailable:
			row.Available += count.Total
		case count.Status == cardsecretdomain.StatusReserved:
			row.Reserved += count.Total
		case count.Status == cardsecretdomain.StatusUsed:
			row.Used += count.Total
		}
	}
	return rows, nil
}

// ValidateStartup 对已启用的充值配置做离线检查，不连接商户或数据库。
func ValidateStartup(settings *config.Config) error {
	cfg := settings.GptRecharge
	// 停售时完整配置仍会装配存量订单服务，明确填写的地址也需要校验。
	if strings.TrimSpace(cfg.MerchantBaseURL) != "" && strings.TrimSpace(cfg.MerchantAPIKey) != "" {
		if _, err := gptmerchant.NewClient(gptmerchant.Config{BaseURL: cfg.MerchantBaseURL, APIKey: cfg.MerchantAPIKey}); err != nil {
			return errors.New("gpt_recharge.merchant_base_url 需要有效 HTTPS 地址")
		}
	}
	if !cfg.Enabled {
		return nil
	}
	if err := validateSettings(settings); err != nil {
		return err
	}
	if msg := cfg.ValidateCardSecretKeys(); msg != "" {
		return errors.New(msg)
	}
	return nil
}

func validateSettings(settings *config.Config) error {
	cfg := settings.GptRecharge
	if msg := cfg.ValidateRechargeSecrets(); msg != "" {
		return errors.New(msg)
	}
	if strings.TrimSpace(cfg.CSRFTokenSecret(settings.App.SecretKey)) == "" {
		return errors.New("gpt recharge: csrf token secret missing")
	}
	if strings.TrimSpace(cfg.ProductID) == "" ||
		strings.TrimSpace(cfg.MerchantBaseURL) == "" ||
		strings.TrimSpace(cfg.MerchantAPIKey) == "" {
		return fmt.Errorf("%w: product_id / merchant_base_url / merchant_api_key 均不得为空", errWiringConfigMissing)
	}
	// 注意：epay_channel_id 不在 gptrecharge 装配层校验。支付建单链路
	// payment/gptrecharge.resolveChannel 在 EpayChannelID==0 或渠道未启用/非法时
	// 返回 ErrRechargeChannel fail-closed；配置缺失即停卖（无法生成支付单），
	// 不在装配期拒绝进程启动。
	if !gptcontract.KnownRechargeVersion(strings.TrimSpace(cfg.EpayVersion)) {
		return fmt.Errorf("%w: unsupported epay version", errWiringConfigMissing)
	}
	return nil
}

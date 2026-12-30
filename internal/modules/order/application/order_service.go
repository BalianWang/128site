package application

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	affiliatedomain "github.com/dujiao-next/internal/modules/affiliate/domain"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	couponcontract "github.com/dujiao-next/internal/modules/coupon/contract"
	coupondomain "github.com/dujiao-next/internal/modules/coupon/domain"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptdomain "github.com/dujiao-next/internal/modules/gptrecharge/domain"
	usercontract "github.com/dujiao-next/internal/modules/identity/user/contract"
	memberlevelapp "github.com/dujiao-next/internal/modules/memberlevel/application"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	orderriskcontract "github.com/dujiao-next/internal/modules/orderrisk/contract"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	promotioncontract "github.com/dujiao-next/internal/modules/promotion/contract"
	resellercontract "github.com/dujiao-next/internal/modules/reseller/contract"
	settingsapp "github.com/dujiao-next/internal/modules/settings/application"
	walletapp "github.com/dujiao-next/internal/modules/wallet/application"
	walletcontract "github.com/dujiao-next/internal/modules/wallet/contract"

	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/jsonslice"
	"github.com/dujiao-next/internal/shared/money"
	"github.com/dujiao-next/internal/shared/serial"

	"github.com/shopspring/decimal"
)

// OrderService 订单服务
type OrderService struct {
	orderStore              ordercontract.Store
	userRepo                usercontract.Store
	productRepo             productcontract.Repository
	productSKURepo          productcontract.SKURepository
	couponRepo              couponcontract.Repository
	couponUsageRepo         couponcontract.UsageRepository
	promotionRepo           promotioncontract.Repository
	queueClient             ordercontract.Queue
	settingService          *settingsapp.Service
	defaultEmailConfig      config.EmailConfig
	walletService           *walletapp.Service
	affiliateSvc            AffiliateOrderLifecycle
	memberLevelService      OrderMemberLevelService
	resellerPricingResolver *ResellerPricingResolver
	resellerAccounting      resellerAccountingTransactions
	riskControlSvc          orderriskcontract.Controller
	productMappingService   upstreamStockEnsurer
	rechargeProductID       uint
	expireMinutes           int
	rechargeExpiryChecker   RechargeExpiryChecker
	rechargeAuditor         RecheckAuditor
	recheckFailureLimit     int
	rechargeCollectability  RechargeCollectability
	rechargeSessionEraser   gptcontract.SessionEraser
	rechargeAccountChecker  gptcontract.SessionAccountChecker
	rechargeTestChannel     gptcontract.RechargeTestChannel
	rechargeTaskLookup      gptcontract.RechargeTaskLookup
}

type OrderMemberLevelService interface {
	ResolveMemberPrice(levelID, productID, skuID uint, basePrice decimal.Decimal) (decimal.Decimal, decimal.Decimal)
	LoadUserPriceBook(userID uint) (memberlevelapp.UserPriceBook, error)
	OnOrderPaid(userID uint, amount decimal.Decimal) error
}

// AffiliateOrderLifecycle 是订单域调用推广返利用例的最小端口。
type AffiliateOrderLifecycle interface {
	ResolveOrderAffiliateSnapshot(userID uint, rawCode, rawVisitorKey string) (*uint, string, error)
	HandleOrderPaid(orderID uint) error
	HandleOrderCanceled(orderID uint, reason string) error
}

// resellerAccountingTransactions 是订单事务内调用分销账务用例的最小端口。
type resellerAccountingTransactions interface {
	PostOrderProfitForOrder(store resellercontract.AccountingLedgerStore, order *orderdomain.Order) error
	HandleRefundDeduct(
		store resellercontract.AccountingLedgerStore,
		order *orderdomain.Order,
		refundRecord *orderdomain.OrderRefundRecord,
		refundedBefore decimal.Decimal,
	) error
}

// upstreamStockEnsurer 是下单校验依赖的最小 Catalog Mapping 用例端口。
type upstreamStockEnsurer interface {
	EnsureUpstreamStockForOrder(localSKUID uint, quantity int) error
}

// RechargeExpiryChecker 充值单超时关单前的网关查证端口（写事务外调用）。
// 返回 true 表示已核实到账并完成归属，调用方不得再关单。
type RechargeExpiryChecker interface {
	RecheckRechargeOrderPending(ctx context.Context, orderID uint) (bool, error)
}

// RecheckAuditor 关单前查证失败留痕端口：连续失败次数落在既有充值任务审计事件上，
// 达到上限后打人工复核标记。端口未装配时只记结构化日志，fail-closed 不解除。
type RecheckAuditor interface {
	// RecordRecheckFailure 登记一次查证失败；返回当前连续失败次数（含本次）。
	RecordRecheckFailure(parentOrderID uint, now time.Time) (consecutive int, err error)
	// MarkRecheckReview 把达上限的待付任务打人工复核标记；已被其它原因冻结时返回 false。
	MarkRecheckReview(parentOrderID uint, reason string, now time.Time) (bool, error)
}

// RechargeCollectability 是"按当前配置这笔金额现在能不能收到钱"的窄端口，由支付侧实现
// （渠道启用、版本/商户/网关齐备、无费率与换算、CNY）。目录与下单必须与发起支付同口径，
// 否则会"标可售、能下单、付款才拒"（缺陷 N20）。
// 限额只能按真实订单金额判，而真实金额要到事务内锁后才有，渠道配置又只能在事务外读
// （单连接池下事务内跨连接读会自锁），因此这里取"上下限快照"，事务内用支付侧的同一个
// 纯规则函数（paymentcontract.ValidateAmountWithinLimits）复核最终价。
type RechargeCollectability interface {
	RechargeAmountLimits() (minAmount decimal.Decimal, maxAmount decimal.Decimal, err error)
}

// OrderServiceOptions 订单服务构造参数
type OrderServiceOptions struct {
	OrderStore              ordercontract.Store
	UserStore               usercontract.Store
	ProductStore            productcontract.Repository
	ProductSKUStore         productcontract.SKURepository
	CouponStore             couponcontract.Repository
	CouponUsageStore        couponcontract.UsageRepository
	PromotionRepo           promotioncontract.Repository
	Queue                   ordercontract.Queue
	SettingService          *settingsapp.Service
	DefaultEmailConfig      config.EmailConfig
	WalletService           *walletapp.Service
	AffiliateService        AffiliateOrderLifecycle
	MemberLevelService      OrderMemberLevelService
	ResellerPricingResolver *ResellerPricingResolver
	ResellerAccounting      resellerAccountingTransactions
	RiskControlService      orderriskcontract.Controller
	ProductMappingService   upstreamStockEnsurer
	RechargeProductID       uint
	ExpireMinutes           int
	RecheckFailureLimit     int
}

// SetProductMappingService 注入商品映射服务（用于下单前上游库存兜底校验）。
// 由 provider 在 ProductMappingService 构造之后调用，避免构造顺序耦合。
func (s *OrderService) SetProductMappingService(svc upstreamStockEnsurer) {
	if s == nil {
		return
	}
	s.productMappingService = svc
}

// SetRechargeCollectability 注入充值收款资格判定；与发起支付共用同一实现。
func (s *OrderService) SetRechargeCollectability(gate RechargeCollectability) {
	if s == nil {
		return
	}
	s.rechargeCollectability = gate
}

// SetRechargeExpiryChecker 注入充值单关单前的网关查证端口。
func (s *OrderService) SetRechargeExpiryChecker(svc RechargeExpiryChecker) {
	if s == nil {
		return
	}
	s.rechargeExpiryChecker = svc
}

// SetRecheckAuditor 注入查证失败留痕 / 人工复核标记端口。
func (s *OrderService) SetRecheckAuditor(auditor RecheckAuditor) {
	if s == nil {
		return
	}
	s.rechargeAuditor = auditor
}

// SetRechargeSessionEraser 注入关单后尽力而为擦除绑定会话的窄端口。
// 擦除是密文善后：失败只记告警，不回滚或阻断订单关单结果；未装配时跳过擦除。
func (s *OrderService) SetRechargeSessionEraser(eraser gptcontract.SessionEraser) {
	if s == nil {
		return
	}
	s.rechargeSessionEraser = eraser
}

// SetRechargeAccountChecker 注入账号订阅核验闸门：只允许给当前无生效订阅的账号充值。
// 未装配（本地 / 测试）时跳过核验、保持既有行为；生产装配由 wiring 保证非 nil。
func (s *OrderService) SetRechargeAccountChecker(checker gptcontract.SessionAccountChecker) {
	if s == nil {
		return
	}
	s.rechargeAccountChecker = checker
}

// SetRechargeTestChannel 注入 MOCK001 测试通道的账号、白名单与配额策略。
// 未装配时测试 SKU 新单 fail-closed；真实四档不经过该通道。
func (s *OrderService) SetRechargeTestChannel(channel gptcontract.RechargeTestChannel) {
	if s == nil {
		return
	}
	s.rechargeTestChannel = channel
}

// SetRechargeTaskLookup 注入下单前的只读幂等预检端口；事务内仍以任务行锁和回放为准。
func (s *OrderService) SetRechargeTaskLookup(lookup gptcontract.RechargeTaskLookup) {
	if s == nil {
		return
	}
	s.rechargeTaskLookup = lookup
}

// RechargeProductID 返回装配注入的充值专用商品 ID；0 表示未配置。
// 供装配层与集成测试核对容器是否已把配置中的商品 ID 注入下单链路。
func (s *OrderService) RechargeProductID() uint {
	if s == nil {
		return 0
	}
	return s.rechargeProductID
}

// NewOrderService 创建订单服务
func NewOrderService(opts OrderServiceOptions) *OrderService {
	return &OrderService{
		orderStore:              opts.OrderStore,
		userRepo:                opts.UserStore,
		productRepo:             opts.ProductStore,
		productSKURepo:          opts.ProductSKUStore,
		couponRepo:              opts.CouponStore,
		couponUsageRepo:         opts.CouponUsageStore,
		promotionRepo:           opts.PromotionRepo,
		queueClient:             opts.Queue,
		settingService:          opts.SettingService,
		defaultEmailConfig:      opts.DefaultEmailConfig,
		walletService:           opts.WalletService,
		affiliateSvc:            opts.AffiliateService,
		memberLevelService:      opts.MemberLevelService,
		resellerPricingResolver: opts.ResellerPricingResolver,
		resellerAccounting:      opts.ResellerAccounting,
		riskControlSvc:          opts.RiskControlService,
		productMappingService:   opts.ProductMappingService,
		rechargeProductID:       opts.RechargeProductID,
		expireMinutes:           opts.ExpireMinutes,
		recheckFailureLimit:     recheckFailureLimitOrDefault(opts.RecheckFailureLimit),
	}
}

// defaultRecheckFailureLimit 关单前查证连续失败进入人工复核的默认上限：TTL 15 分钟、
// 补偿扫描每分钟一轮，默认 5 轮仍查不明即打复核标记，避免网关长时间故障把待付单无限悬挂。
const defaultRecheckFailureLimit = 5

func recheckFailureLimitOrDefault(limit int) int {
	if limit > 0 {
		return limit
	}
	return defaultRecheckFailureLimit
}

// CreateOrderInput 创建订单输入
type CreateOrderInput struct {
	UserID              uint
	Tenant              resellercontract.TenantContext
	Items               []CreateOrderItem
	CouponCode          string
	AffiliateCode       string
	AffiliateVisitorKey string
	ClientIP            string
	ManualFormData      map[string]jsonmap.JSON
	SkipRiskControl     bool // 完全跳过风控（下游订单）
	SkipIPRiskControl   bool // 跳过 IP 维度风控（渠道/Bot 订单）
}

// CreateGuestOrderInput 游客创建订单输入
type CreateGuestOrderInput struct {
	Email               string
	OrderPassword       string
	Locale              string
	Tenant              resellercontract.TenantContext
	Items               []CreateOrderItem
	CouponCode          string
	AffiliateCode       string
	AffiliateVisitorKey string
	ClientIP            string
	ManualFormData      map[string]jsonmap.JSON
}

// CreateOrderItem 创建订单项输入
type CreateOrderItem struct {
	ProductID       uint
	SKUID           uint
	Quantity        int
	FulfillmentType string
}

// childOrderPlan 子订单计划数据
type childOrderPlan struct {
	Product           *productdomain.Product
	SKU               *productdomain.ProductSKU
	Item              orderdomain.OrderItem
	TotalAmount       decimal.Decimal
	MemberDiscount    decimal.Decimal
	PromotionDiscount decimal.Decimal
	WholesaleDiscount decimal.Decimal
	CouponDiscount    decimal.Decimal
	Currency          string
}

var allowedTransitions = map[string]map[string]bool{
	constants.OrderStatusPendingPayment: {
		constants.OrderStatusPaid:     true,
		constants.OrderStatusCanceled: true,
	},
	constants.OrderStatusPaid: {
		constants.OrderStatusFulfilling:         true,
		constants.OrderStatusPartiallyDelivered: true,
		constants.OrderStatusDelivered:          true,
		constants.OrderStatusPartiallyRefunded:  true,
		constants.OrderStatusRefunded:           true,
	},
	constants.OrderStatusFulfilling: {
		constants.OrderStatusPartiallyDelivered: true,
		constants.OrderStatusDelivered:          true,
		constants.OrderStatusPartiallyRefunded:  true,
		constants.OrderStatusRefunded:           true,
	},
	constants.OrderStatusPartiallyDelivered: {
		constants.OrderStatusDelivered:         true,
		constants.OrderStatusCompleted:         true,
		constants.OrderStatusPartiallyRefunded: true,
		constants.OrderStatusRefunded:          true,
	},
	constants.OrderStatusDelivered: {
		constants.OrderStatusCompleted:         true,
		constants.OrderStatusPartiallyRefunded: true,
		constants.OrderStatusRefunded:          true,
	},
	constants.OrderStatusCompleted: {
		constants.OrderStatusPartiallyRefunded: true,
		constants.OrderStatusRefunded:          true,
	},
	constants.OrderStatusPartiallyRefunded: {
		constants.OrderStatusRefunded: true,
	},
}

// CreateOrder 创建订单
func (s *OrderService) CreateOrder(input CreateOrderInput) (*orderdomain.Order, error) {
	if input.UserID == 0 {
		return nil, ErrInvalidOrderItem
	}
	return s.createOrder(orderCreateParams{
		UserID:              input.UserID,
		Tenant:              input.Tenant,
		Items:               input.Items,
		CouponCode:          input.CouponCode,
		AffiliateCode:       input.AffiliateCode,
		AffiliateVisitorKey: input.AffiliateVisitorKey,
		ClientIP:            input.ClientIP,
		ManualFormData:      input.ManualFormData,
		SkipRiskControl:     input.SkipRiskControl,
		SkipIPRiskControl:   input.SkipIPRiskControl,
	})
}

// CreateGuestOrder 游客创建订单
func (s *OrderService) CreateGuestOrder(input CreateGuestOrderInput) (*orderdomain.Order, error) {
	email, err := normalizeGuestEmail(input.Email)
	if err != nil {
		return nil, err
	}
	password := strings.TrimSpace(input.OrderPassword)
	if err := validateGuestPassword(password); err != nil {
		return nil, err
	}
	locale := strings.TrimSpace(input.Locale)
	return s.createOrder(orderCreateParams{
		UserID:              0,
		GuestEmail:          email,
		GuestPassword:       password,
		GuestLocale:         locale,
		Tenant:              input.Tenant,
		Items:               input.Items,
		CouponCode:          input.CouponCode,
		AffiliateCode:       input.AffiliateCode,
		AffiliateVisitorKey: input.AffiliateVisitorKey,
		ClientIP:            input.ClientIP,
		IsGuest:             true,
		ManualFormData:      input.ManualFormData,
	})
}

// rechargeSecretsTx 是订单事务工作单元暴露充值卡密仓储的窄端口。
type rechargeSecretsTx interface {
	RechargeSecrets() cardsecretcontract.RechargeRepository
}

// CreateRechargeOrder 专用充值下单：固定一父一子、一 SKU、数量 1。
// 父子订单与订单项用途均为 gpt_recharge；失败整体回滚，含已预占的内部卡。
func (s *OrderService) CreateRechargeOrder(input gptcontract.CheckoutInput) (*orderdomain.Order, error) {
	return s.createRechargeOrder(input, 1)
}

// createRechargeOrder 的单次尝试可因并发替代冲突重入一次：第一次事务内若发现同联系方式
// 同浏览器又出现了未核实的待付单，回滚后整体重读并重新查证，让最新请求稳定收敛。
func (s *OrderService) createRechargeOrder(input gptcontract.CheckoutInput, supersedeRetry int) (*orderdomain.Order, error) {
	if s.queueClient == nil || !s.queueClient.Enabled() {
		return nil, ErrQueueUnavailable
	}
	if s.rechargeProductID == 0 {
		return nil, ErrRechargeProductNotConfigured
	}

	req, err := gptapplication.Prepare(input)
	if err != nil {
		switch {
		case errors.Is(err, gptapplication.ErrCheckoutSKUUnsupported):
			return nil, ErrRechargeSKUUnsupported
		case errors.Is(err, gptapplication.ErrSKUPlanMismatch):
			return nil, ErrRechargePlanMismatch
		}
		return nil, ErrRechargeCheckoutInvalid
	}

	riskParams := orderCreateParams{
		UserID:  0,
		IsGuest: true,
		Items:   []CreateOrderItem{{ProductID: s.rechargeProductID, Quantity: 1}},
		// 客户端 IP 由传输层按可信代理链解析后传入：风控与支付都读它，缺失即空值。
		ClientIP: strings.TrimSpace(input.ClientIP),
	}
	if err := s.checkOrderRisk(&riskParams, true); err != nil {
		return nil, err
	}

	expireMinutes := s.resolveExpireMinutes()
	if riskParams.RiskPaymentExpireMinutes > 0 {
		expireMinutes = riskParams.RiskPaymentExpireMinutes
	}
	now := time.Now()
	expiresAt := now.Add(time.Duration(expireMinutes) * time.Minute)
	// 站点币种属于全局设置，必须在事务外解析，事务内不访问全局连接。
	currency := resolveSiteCurrency(s.settingService)
	// 收款资格与目录、发起支付同口径（缺陷 N20）：站点币种必须是 CNY（收款路径固定
	// CNY，改币种后展示价与实收价不一致），且按当前支付渠道配置确实收得到钱。
	// 资格判定读的是支付渠道与全局设置，必须在事务外完成（事务只持有唯一连接，
	// 事务内跨连接读会锁等待）；静态资格是开售前的软闸门，金额是否在限额内则由事务内
	// 锁后最终价复核，库存仍由事务内重查裁决。
	if !strings.EqualFold(strings.TrimSpace(currency), constants.SiteCurrencyDefault) {
		logger.Warnw("recharge_order_currency_unsupported", "currency", currency)
		return nil, ErrRechargeUnavailable
	}
	if s.rechargeCollectability == nil {
		// 收款链路未装配：宁可停卖，也不留下"占卡成功、付款必败"的订单。
		return nil, ErrRechargeUnavailable
	}
	// 静态资格与渠道金额上下限一起在事务外取（都读渠道配置）；快照只用于事务内复核，
	// 事务内绝不再读渠道（单连接池下跨连接读会自锁）。
	channelMinAmount, channelMaxAmount, collectErr := s.rechargeCollectability.RechargeAmountLimits()
	if collectErr != nil {
		logger.Warnw("recharge_order_not_collectable", "error", collectErr)
		return nil, ErrRechargeUnavailable
	}

	// 测试 SKU 先做只读幂等预检：若请求键已有任务，事务内回放仍拥有最终裁决权，
	// 且关闭/白名单/配额/探测故障都不能阻止合法重试。未命中时才在事务外完成账号核验、
	// 配额预检；事务内只允许纯内存授权。
	testCandidate := false
	var testIdentity gptcontract.AccountIdentity
	ctx := context.Background()
	isTestCandidate, candidateLookupErr := s.isRechargeTestCandidate(req)
	if candidateLookupErr != nil {
		// 无法判定数值 SKU 是否为测试档时 fail-closed：不做幂等预检/账号探测，
		// 也不回落真实充值链路，避免测试单误入真实上游。
		logger.Warnw("recharge_test_candidate_lookup_failed", "error", candidateLookupErr)
		return nil, ErrRechargeUnavailable
	}
	if isTestCandidate {
		testCandidate, testIdentity, err = s.prepareRechargeTestCandidate(ctx, req)
		if err != nil {
			return nil, err
		}
	} else if s.rechargeAccountChecker != nil && req.SessionRef != "" {
		// 真实四档保持原有账号订阅闸门。核验不可用一律 fail-closed；闸门必须在事务外，
		// 因为核验要走网络 I/O，事务只持有唯一连接，事务内不访问外部上游。
		if err := s.rechargeAccountChecker.EnsureSessionRechargeable(
			ctx, req.SiteID, req.BrowserDigest, req.SessionRef); err != nil {
			return nil, err
		}
	}

	// 同一联系方式再次下单时以最新一笔为准：先核实旧的在途待付单确未支付，
	// 再在新单同一事务内取消旧单、释放占位与预占卡密，随后创建新单；
	// 新单任一校验失败会连同旧单取消一起回滚，不会把旧单白白取消掉。
	// 查证失败或旧单已支付时保持 fail-closed，不取消旧单也不重复开单。
	// 幂等回放（同一 RequestKey）不进入这里，避免重试旧请求时误取消更新的订单。
	supersedeOrderIDs, err := s.prepareSupersededRechargeOrders(context.Background(), req)
	if err != nil {
		return nil, err
	}

	var parent *orderdomain.Order
	var canceledSuperseded []uint
	replay := false

	err = s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		rechargeStore := rechargePort.Recharge()
		secretsPort, ok := any(tx).(rechargeSecretsTx)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		rechargeSecrets := secretsPort.RechargeSecrets()

		// 1) 先统一套餐身份：编码与数值 ID 两条入口都收敛到同一 SKU，且只认白名单编码；
		// 未付占位摘要按归一化编码计算，与付款侧口径一致（都做 upper+trim），避免身份
		// 未定时用空编码算槽（缺陷 23）。
		sku, err := resolveRechargeSKU(tx, s.rechargeProductID, req)
		if err != nil {
			return err
		}
		// 1b) 与内部卡首批入库、套餐改绑按同一顺序（product → SKU）加行锁后重读：
		// 锁外解析到的编码 / 价格 / 启用状态可能已被并发改绑改掉，旧请求不能按旧价
		// 或旧编码占卡落单（缺陷 N13）。锁序与 cardsecret gormstore.LockProductSKUs、
		// product SKUStore.LockProductSKUs 完全一致，三处不得单独改动。
		locker, ok := tx.CardSecrets().(cardsecretcontract.SKUBindingLocker)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		lockedProduct, lockedSKUs, lockErr := locker.LockProductSKUs(s.rechargeProductID)
		if lockErr != nil {
			return lockErr
		}
		if lockedProduct.ID != s.rechargeProductID ||
			strings.TrimSpace(lockedProduct.FulfillmentType) != constants.FulfillmentTypeGPTRecharge ||
			!lockedProduct.IsActive {
			return ErrProductNotAvailable
		}
		var fresh *productdomain.ProductSKU
		for i := range lockedSKUs {
			if lockedSKUs[i].ID == sku.ID {
				fresh = &lockedSKUs[i]
				break
			}
		}
		if fresh == nil || fresh.ProductID != s.rechargeProductID || !fresh.IsActive {
			return ErrProductSKUInvalid
		}
		// 编码入口：锁内编码必须仍是玩家请求的那个套餐，改绑后不得把旧意图落成新套餐。
		if strings.TrimSpace(req.SKU) != "" &&
			!strings.EqualFold(strings.TrimSpace(fresh.SKUCode), strings.TrimSpace(req.SKU)) {
			return ErrProductSKUInvalid
		}
		sku = fresh
		skuCode, ok := gptcontract.NormalizeSKUCode(sku.SKUCode)
		if !ok {
			return ErrRechargeSKUUnsupported
		}
		req.PendingSlot = gptcontract.PendingSlotDigest(req.SiteID, req.BrowserDigest, skuCode)

		// 2) 幂等回放：同请求键独立比对持有人（联系方式索引）与不可变意图（套餐身份、
		// 数量、用途），不依赖付款后即被清空的占位摘要；终态任务拒绝回放且绝不开新单。
		taskByKey, err := rechargeStore.GetTaskByRequestKey(req.SiteID, req.RequestKey)
		if err != nil {
			return err
		}
		if taskByKey != nil {
			replayOrder, err := s.verifyRechargeReplay(tx, rechargeStore, taskByKey, req, sku)
			if err != nil {
				return err
			}
			if replayOrder != nil {
				parent = replayOrder
				replay = true
				return nil
			}
			return ErrRechargeCheckoutInvalid
		}

		// 2a-b) 新测试单的最终纯内存授权必须在取消旧单、建单、占卡之前；事务外配额与
		// 账号核验不能替代这里的并发一致性裁决。幂等回放命中已在上面返回，不会执行。
		if testCandidate || gptcontract.IsInternalTestSKU(skuCode) {
			if err := s.authorizeNewTestOrder(testIdentity); err != nil {
				return err
			}
		}

		// 2b) 新单路径：必须携带会话引用。回放命中已在上一步返回原单、不校验会话；
		// 这里只拦截新单缺 ref。
		if req.SessionRef == "" {
			return ErrRechargeSessionRequired
		}

		// 2c) 事务内校验会话可用（attached、未绑单、未过期、浏览器与站点归属），
		// 再进入建单占卡；任一条件不成立整体回滚，不留父子单也不留占卡。明文 ref 只在这里
		// 派生摘要，不写库、不进日志或事件。
		refDigest, err := rechargeStore.SessionRefDigest(req.SessionRef)
		if err != nil {
			return err
		}
		session, err := rechargeStore.GetSessionByRefDigest(refDigest)
		if err != nil {
			return err
		}
		if !rechargeSessionUsable(session, req.SiteID, req.BrowserDigest, now) {
			return ErrRechargeSessionUnusable
		}

		// 2c-b) 并发保护：锁内重查同联系方式 + 同浏览器的待付任务。若出现事务外准备阶段
		// 没看到的并发新单（不同请求键），不能无查证地取消它，也不能再插入第二笔活动单；
		// 返回内部竞态信号，由外层回滚后重新走一遍查证与替代。
		contactIndexForGuard, err := rechargeStore.ContactIndex(req.Contact)
		if err != nil {
			return err
		}
		preparedOldIDs := make(map[uint]struct{}, len(supersedeOrderIDs))
		for _, orderID := range supersedeOrderIDs {
			preparedOldIDs[orderID] = struct{}{}
		}
		liveTasks, err := rechargeStore.ListTasksByContactIndex(req.SiteID, contactIndexForGuard)
		if err != nil {
			return err
		}
		for _, liveTask := range liveTasks {
			if liveTask == nil || liveTask.ParentOrderID == nil || *liveTask.ParentOrderID == 0 {
				continue
			}
			if liveTask.Status != gptdomain.StatusPendingPayment ||
				liveTask.BrowserDigest != req.BrowserDigest {
				continue
			}
			if _, ok := preparedOldIDs[*liveTask.ParentOrderID]; ok {
				continue
			}
			return errRechargeSupersedeRace
		}

		// 2d) 同一联系方式的旧待付单已在事务外核实未付：在创建新单的同一事务内取消旧单，
		// 释放其占位与预占卡密。后续任何一步失败都会整体回滚，旧单仍可继续支付。
		for _, oldOrderID := range supersedeOrderIDs {
			oldParent, err := tx.Orders().GetByIDForUpdate(oldOrderID)
			if err != nil {
				return ErrOrderFetchFailed
			}
			if oldParent == nil || oldParent.Status == constants.OrderStatusCanceled {
				continue
			}
			if oldParent.BizType != constants.FulfillmentTypeGPTRecharge {
				return ErrRechargeFrozen
			}
			if oldParent.Status != constants.OrderStatusPendingPayment {
				// 事务外查证后旧单状态发生变化（例如支付回调先到）：不能取消，整单回滚。
				return ErrRechargeOrderAlreadyPaid
			}
			if err := s.cancelRechargeOrderInTx(tx, oldParent, now); err != nil {
				if errors.Is(err, ErrOrderCancelNotAllowed) || errors.Is(err, ErrRechargeFrozen) {
					return ErrRechargeSlotConflict
				}
				return err
			}
			canceledSuperseded = append(canceledSuperseded, oldOrderID)
		}

		// 3) 占位：同站点/浏览器/套餐只允许一张未付单。
		taskBySlot, err := rechargeStore.GetTaskByPendingSlot(req.SiteID, req.PendingSlot)
		if err != nil {
			return err
		}
		if taskBySlot != nil && taskBySlot.RequestKey != req.RequestKey {
			return ErrRechargeSlotConflict
		}

		// 4) 事务内重读商品做最终可售判定；锁外读取不用于决策。
		product, err := tx.Products().GetByID(strconv.FormatUint(uint64(s.rechargeProductID), 10))
		if err != nil {
			return err
		}
		if product == nil || !product.IsActive ||
			strings.TrimSpace(product.FulfillmentType) != constants.FulfillmentTypeGPTRecharge {
			return ErrProductNotAvailable
		}

		if sku == nil || !sku.IsActive || sku.ProductID != product.ID {
			return ErrProductSKUInvalid
		}
		unitPrice := sku.PriceAmount.Decimal.Round(2)
		if unitPrice.LessThanOrEqual(decimal.Zero) {
			return ErrProductPriceInvalid
		}

		// 5) 风控待支付闸门（事务内序列化）。
		if s.riskControlSvc != nil {
			riskParams.Items[0].SKUID = sku.ID
			if err := s.riskControlSvc.CheckPendingOrderAllowed(buildRiskCheckInput(riskParams, false), riskParams.RiskCheckResult, tx.Orders()); err != nil {
				return err
			}
		}

		total := unitPrice.Mul(decimal.NewFromInt(1)).Round(2)
		// 限额按事务内锁后确定的最终价判（缺陷 N20 残留）：事务外只按零值判静态资格，
		// 等于跳过限额，旧页面趁改价/调额窗口仍能占卡落单，买家付款时才被拦下。这里复用
		// 支付侧的同一规则函数，失败整体回滚，不留父子单也不留占位。
		if err := paymentcontract.ValidateAmountWithinLimits(total, channelMinAmount, channelMaxAmount); err != nil {
			logger.Warnw("recharge_order_amount_outside_channel_limits", "amount", total.String(),
				"min_amount", channelMinAmount.String(), "max_amount", channelMaxAmount.String(), "error", err)
			return ErrRechargeUnavailable
		}

		parentOrder := &orderdomain.Order{
			OrderNo:          generateOrderNo(),
			UserID:           0,
			Status:           constants.OrderStatusPendingPayment,
			Currency:         currency,
			OriginalAmount:   money.FromDecimal(total),
			TotalAmount:      money.FromDecimal(total),
			WalletPaidAmount: money.FromDecimal(decimal.Zero),
			OnlinePaidAmount: money.FromDecimal(total),
			RefundedAmount:   money.FromDecimal(decimal.Zero),
			BizType:          constants.FulfillmentTypeGPTRecharge,
			ExpiresAt:        &expiresAt,
			ClientIP:         strings.TrimSpace(riskParams.ClientIP),
			RiskIP:           riskParams.RiskIP,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := tx.Orders().Create(parentOrder, nil); err != nil {
			return err
		}

		childOrder := &orderdomain.Order{
			OrderNo:          buildChildOrderNo(parentOrder.OrderNo, 1),
			ParentID:         &parentOrder.ID,
			UserID:           0,
			Status:           constants.OrderStatusPendingPayment,
			Currency:         currency,
			OriginalAmount:   money.FromDecimal(total),
			TotalAmount:      money.FromDecimal(total),
			WalletPaidAmount: money.FromDecimal(decimal.Zero),
			OnlinePaidAmount: money.FromDecimal(total),
			RefundedAmount:   money.FromDecimal(decimal.Zero),
			BizType:          constants.FulfillmentTypeGPTRecharge,
			ExpiresAt:        &expiresAt,
			ClientIP:         parentOrder.ClientIP,
			RiskIP:           parentOrder.RiskIP,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		item := orderdomain.OrderItem{
			ProductID:          product.ID,
			SKUID:              sku.ID,
			TitleJSON:          product.TitleJSON,
			SKUSnapshotJSON:    jsonmap.JSON{"sku_id": sku.ID, "sku_code": sku.SKUCode, "spec_values": sku.SpecValuesJSON},
			Tags:               product.Tags,
			OriginalUnitPrice:  money.FromDecimal(unitPrice),
			UnitPrice:          money.FromDecimal(unitPrice),
			CostPrice:          sku.CostPriceAmount,
			Quantity:           1,
			OriginalTotalPrice: money.FromDecimal(total),
			TotalPrice:         money.FromDecimal(total),
			FulfillmentType:    constants.FulfillmentTypeGPTRecharge,
			InstructionsJSON:   product.InstructionsJSON,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		if err := tx.Orders().Create(childOrder, []orderdomain.OrderItem{item}); err != nil {
			return err
		}

		// 5) 预占首张内部卡；无库存整体回滚。
		cardID, err := rechargeSecrets.ReserveRecharge(sku.ID, childOrder.ID, now)
		if err != nil {
			return err
		}
		if cardID == 0 {
			return ErrCardSecretInsufficient
		}

		// 会话与订单 1:1 绑定到父单（买家可见订单）：CAS 仅命中 attached 且未绑单的会话行；
		// 绑定竞争失败整体回滚，已建父子单与已占卡一并撤销。CAS 未命中（并发竞争 / 已被
		// 他单抢先绑定）归对外不可用哨兵；其余持久化错误仍是服务端故障，原样上抛走 5xx。
		// 口径与读路径（submit/poll/receipt 按 ParentOrderID 取会话）保持一致。
		bound, err := rechargeStore.BindSessionToOrder(session.ID, parentOrder.ID, now)
		if err != nil {
			if errors.Is(err, gptcontract.ErrSessionOrderConflict) {
				return ErrRechargeSessionUnusable
			}
			return err
		}
		if !bound {
			return ErrRechargeSessionUnusable
		}

		// 6) 落库待付款任务。浏览器摘要绑定本设备；联系方式由充值仓储加密落库。
		task := &gptdomain.Task{
			TenantID:      req.SiteID,
			ParentOrderID: &parentOrder.ID,
			ChildOrderID:  childOrder.ID,
			RequestKey:    req.RequestKey,
			Status:        gptdomain.StatusPendingPayment,
			PendingSlot:   &req.PendingSlot,
			BrowserDigest: req.BrowserDigest,
			Contact:       req.Contact,
			AttemptNo:     0,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := rechargeStore.CreateTask(task); err != nil {
			// 并发竞争撞请求键/占位唯一索引：类型化为占位冲突，由上层按冲突或幂等回放处理。
			if errors.Is(err, gptcontract.ErrSlotConflict) {
				return ErrRechargeSlotConflict
			}
			return err
		}
		parent = parentOrder
		return nil
	})
	if err != nil {
		if supersedeRetry > 0 &&
			(errors.Is(err, errRechargeSupersedeRace) || errors.Is(err, ErrRechargeSlotConflict)) {
			return s.createRechargeOrder(input, supersedeRetry-1)
		}
		if errors.Is(err, errRechargeSupersedeRace) {
			return nil, ErrRechargeSlotConflict
		}
		return nil, err
	}

	// 旧单已随新单事务一起取消：事务外做会话擦除与返利善后（失败不回滚已成立的关单）。
	for _, oldOrderID := range canceledSuperseded {
		s.eraseBoundRechargeSession(oldOrderID, gptdomain.EraseReasonOrderCancelled)
		if s.affiliateSvc != nil {
			if err := s.affiliateSvc.HandleOrderCanceled(oldOrderID, "order_superseded"); err != nil {
				logger.Warnw("affiliate_handle_order_canceled_failed",
					"order_id", oldOrderID,
					"error", err,
				)
			}
		}
		logger.Infow("recharge_order_superseded_by_new_checkout",
			"old_order_id", oldOrderID, "new_order_id", parent.ID)
	}

	if !replay {
		if err := s.queueClient.EnqueueTimeoutCancel(parent.ID, time.Duration(expireMinutes)*time.Minute); err != nil {
			// 入队失败会留下孤儿订单与预留卡：复用专用关单路径补偿（释放确切卡、清占位、
			// 关任务、父子单 canceled），避免卡长期泄漏；补偿失败仅记录日志，上层按队列不可用返回。
			logger.Errorw("recharge_order_enqueue_timeout_cancel_failed",
				"order_id", parent.ID,
				"error", err,
			)
			if full, fetchErr := s.orderStore.GetByID(parent.ID); fetchErr == nil && full != nil {
				if cancelErr := s.cancelOrderWithChildren(full, false, constants.OrderCancelSourceSystem); cancelErr != nil {
					logger.Errorw("recharge_order_timeout_rollback_cancel_failed",
						"order_id", parent.ID,
						"error", cancelErr,
					)
				}
			}
			return nil, ErrQueueUnavailable
		}
	}
	return s.orderStore.GetByID(parent.ID)
}

// isRechargeTestCandidate 判断本次请求是否走 MOCK 测试通道。SKU 编码与数值 SKU ID
// 是两个等价入口；编码无法解析、ID 为 0、目录未配置或 SKU 不存在（ErrRecordNotFound）
// 时按“非测试候选”处理，让事务内既有 SKU 解析与校验给出确定结果。
//
// 但目录查询的基础设施错误（连接失败、复制延迟等）不能当作“SKU 不存在”而静默放行：
// 否则测试单可能跳过只读幂等预检、误触真实账号探测。此时返回错误，由调用方 fail-closed。
func (s *OrderService) isRechargeTestCandidate(req gptapplication.CheckoutRequest) (bool, error) {
	if gptcontract.IsInternalTestSKU(req.SKU) {
		return true, nil
	}
	if s.rechargeTestChannel != nil && s.rechargeTestChannel.IsTestSKU(req.SKU) {
		return true, nil
	}
	if req.SKUID == "" {
		return false, nil
	}
	id, err := strconv.ParseUint(strings.TrimSpace(req.SKUID), 10, 64)
	if err != nil || id == 0 || s.productSKURepo == nil {
		return false, nil
	}
	sku, err := s.productSKURepo.GetByID(uint(id))
	if err != nil {
		// 仓储适配器已把“未找到”归一化为 (nil, nil)；因此此处任何非空 error 都属于
		// 基础设施故障（连接/复制延迟等），不能当作“SKU 不存在”而静默放行。
		return false, err
	}
	if sku == nil {
		// 明确不存在：交给事务内的 SKU 校验返回业务错误，而非基础设施故障。
		return false, nil
	}
	return gptcontract.IsInternalTestSKU(sku.SKUCode), nil
}

// prepareRechargeTestCandidate 执行测试单事务外的只读幂等预检、账号核验和配额预检。
// 外部幂等任务存在时不做网络核验/配额预检；最终回放仍由事务内 verifyRechargeReplay
// 裁决，因此通道关闭、白名单为空、探测失败或配额超限都不能影响合法重试。
func (s *OrderService) prepareRechargeTestCandidate(ctx context.Context, req gptapplication.CheckoutRequest) (bool, gptcontract.AccountIdentity, error) {
	if s.rechargeTaskLookup == nil {
		return true, gptcontract.AccountIdentity{}, rejectTestOrder(nil, "idempotency_lookup_unavailable")
	}
	existingTask, err := s.rechargeTaskLookup.GetTaskByRequestKey(req.SiteID, req.RequestKey)
	if err != nil {
		// 不把存储错误原文写入结构化日志或返回文本；请求键不属于本日志的受控字段。
		return true, gptcontract.AccountIdentity{}, rejectTestOrder(nil, "idempotency_lookup_unavailable")
	}
	if existingTask != nil {
		return true, gptcontract.AccountIdentity{}, nil
	}

	if s.rechargeTestChannel == nil {
		return true, gptcontract.AccountIdentity{}, rejectTestOrder(nil, "test_channel_unavailable")
	}
	identity, err := s.rechargeTestChannel.VerifyAccount(
		ctx, req.SiteID, req.BrowserDigest, req.SessionRef,
	)
	if err != nil {
		return true, gptcontract.AccountIdentity{}, rejectTestOrder(err, "account_verify_failed")
	}
	if err := s.rechargeTestChannel.AllowCreate(identity); err != nil {
		return true, identity, rejectTestOrder(err, "test_order_not_allowed")
	}
	return true, identity, nil
}

// authorizeNewTestOrder 是事务内唯一允许的测试单授权：不得访问网络、配额计数或其他
// 事务外资源。幂等回放命中时不会调用本方法。
func (s *OrderService) authorizeNewTestOrder(identity gptcontract.AccountIdentity) error {
	if s.rechargeTestChannel == nil {
		return rejectTestOrder(nil, "test_channel_unavailable")
	}
	if err := s.rechargeTestChannel.AuthorizeCreate(identity); err != nil {
		return rejectTestOrder(err, "test_order_not_allowed")
	}
	return nil
}

// rejectTestOrder 只记录受控 reason 与尚未生成的 order_id；账号、邮箱、会话、令牌、
// 请求键、CDK 与上游自由文本均不得进入日志。错误包装保留固定哨兵与受控错误链。
func rejectTestOrder(cause error, fallbackReason string) error {
	reason := testOrderRejectionReason(cause, fallbackReason)
	logger.Warnw("test_order_rejected", "reason", reason, "order_id", uint(0))
	if cause == nil {
		return ErrRechargeSKUUnsupported
	}
	return fmt.Errorf("%w: %w", ErrRechargeSKUUnsupported, cause)
}

func testOrderRejectionReason(err error, fallback string) string {
	var reasoner interface{ Reason() string }
	if errors.As(err, &reasoner) {
		if reason := strings.TrimSpace(reasoner.Reason()); reason != "" {
			return reason
		}
	}
	switch {
	case errors.Is(err, gptcontract.ErrTestChannelUnavailable):
		return "channel_unavailable"
	case errors.Is(err, gptcontract.ErrTestAccountNotAllowed):
		return "account_not_allowed"
	case errors.Is(err, gptcontract.ErrTestDailyLimitExceeded):
		return "daily_limit_exceeded"
	case errors.Is(err, gptcontract.ErrTestOrderCountUnavailable):
		return "order_count_unavailable"
	case errors.Is(err, gptcontract.ErrTestAccountVerifyFailed), errors.Is(err, gptcontract.ErrAccountCheckUnavailable):
		return "account_verify_failed"
	default:
		if fallback != "" {
			return fallback
		}
		return "test_order_rejected"
	}
}

// prepareSupersededRechargeOrders 找出同一联系方式下尚未支付的旧充值订单，核实旧单
// 确未支付后返回待取消的父单 ID；真正取消放在创建新单的同一事务里，保证原子让位。
// 只处理 pending_payment 的待付单；已支付/待授权/排队中的订单一律不动。
// 网关查证必须明确未付才允许让位，已付或结论不明时返回占位冲突（fail-closed）。
func (s *OrderService) prepareSupersededRechargeOrders(ctx context.Context, req gptapplication.CheckoutRequest) ([]uint, error) {
	var candidates []uint
	err := s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		rechargePort, ok := any(tx).(gptcontract.RechargeTx)
		if !ok {
			return ErrRechargeTxAdapterMissing
		}
		rechargeStore := rechargePort.Recharge()
		// 同 RequestKey 已在途：交给下单事务里的幂等回放/身份复核处理，不能在这里先动别的单。
		existing, err := rechargeStore.GetTaskByRequestKey(req.SiteID, req.RequestKey)
		if err != nil {
			return err
		}
		if existing != nil {
			return nil
		}
		contactIndex, err := rechargeStore.ContactIndex(req.Contact)
		if err != nil {
			return err
		}
		tasks, err := rechargeStore.ListTasksByContactIndex(req.SiteID, contactIndex)
		if err != nil {
			return err
		}
		hasPending := false
		for _, task := range tasks {
			if task != nil && task.ParentOrderID != nil && *task.ParentOrderID != 0 &&
				task.Status == gptdomain.StatusPendingPayment &&
				task.BrowserDigest == req.BrowserDigest {
				hasPending = true
				break
			}
		}
		// 没有旧待付单可取消时，不提前校验会话/SKU，完全交给下单事务按原有顺序报错。
		if !hasPending {
			return nil
		}
		// 先验证本次新单的会话可用，再进入旧单查证；否则无效会话会走到取消阶段，
		// 白白取消买家原本仍然可付的旧单。
		if req.SessionRef == "" {
			return ErrRechargeSessionRequired
		}
		refDigest, err := rechargeStore.SessionRefDigest(req.SessionRef)
		if err != nil {
			return err
		}
		session, err := rechargeStore.GetSessionByRefDigest(refDigest)
		if err != nil {
			return err
		}
		if !rechargeSessionUsable(session, req.SiteID, req.BrowserDigest, time.Now()) {
			return ErrRechargeSessionUnusable
		}
		for _, task := range tasks {
			if task == nil || task.ParentOrderID == nil || *task.ParentOrderID == 0 {
				continue
			}
			// 联系方式只是找回与售后线索，不是跨设备授权凭证：只替代同一浏览器凭证下
			// 的同联系方式旧待付单，防止知道邮箱/手机号的人从别的设备取消他人订单。
			if task.Status == gptdomain.StatusPendingPayment &&
				task.BrowserDigest == req.BrowserDigest {
				candidates = append(candidates, *task.ParentOrderID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	ready := make([]uint, 0, len(candidates))
	for _, orderID := range candidates {
		order, err := s.orderStore.GetByID(orderID)
		if err != nil {
			return nil, ErrOrderFetchFailed
		}
		if order == nil || order.BizType != constants.FulfillmentTypeGPTRecharge ||
			order.Status != constants.OrderStatusPendingPayment {
			continue
		}
		_, outcome, err := s.recheckRechargeExpiry(ctx, order)
		if err != nil {
			// 查证失败：不取消旧单，也不放卡；返回可重试的独立错误，等待网关恢复或旧单过期。
			logger.Warnw("recharge_supersede_recheck_inconclusive",
				"old_order_id", order.ID, "error", err)
			return nil, ErrRechargeRecheckUnavailable
		}
		if outcome == recheckPaid {
			logger.Infow("recharge_supersede_blocked_by_paid_order", "old_order_id", order.ID)
			return nil, ErrRechargeOrderAlreadyPaid
		}
		ready = append(ready, orderID)
	}
	return ready, nil
}

// rechargeSessionUsable 校验下单会话五条件：attached、未绑单、未过期、浏览器凭证一致、
// 同站点归属。不存在的会话同样落到 false——对外不区分"存在但不可用"与"不存在"。
func rechargeSessionUsable(s *gptdomain.Session, siteID, browserDigest string, now time.Time) bool {
	return s != nil &&
		s.State == gptdomain.SessionAttached &&
		s.OrderID == nil &&
		s.ExpiresAt.After(now) &&
		s.BrowserDigest == browserDigest &&
		s.TenantID == siteID
}

// verifyRechargeReplay 复核同键在途任务对应的原单是否仍可返回。
// 身份判定只用不可变事实：站点（调用方已按站点 + 请求键取到任务）、持有人（联系方式
// 索引 + 下单时的浏览器凭证摘要）与意图（解析后的 SKU、数量、用途）。占位摘要只用于
// 未付单互斥、付款即被清空，不能当身份证据；终态、用途不一致或内容不符一律拒绝，
// 且绝不另开新单（缺陷 23）。
func (s *OrderService) verifyRechargeReplay(tx ordercontract.Transaction, rechargeStore gptcontract.Store, task *gptdomain.Task, req gptapplication.CheckoutRequest, sku *productdomain.ProductSKU) (*orderdomain.Order, error) {
	if task == nil {
		return nil, nil
	}
	if task.Status != gptdomain.StatusPendingPayment && task.Status != gptdomain.StatusAwaitingAuth && task.Status != gptdomain.StatusQueued {
		return nil, ErrRechargeCheckoutInvalid
	}
	if task.ParentOrderID == nil || task.ChildOrderID == 0 {
		return nil, ErrRechargeTaskMissing
	}
	if task.TenantID != req.SiteID {
		return nil, ErrRechargeCheckoutInvalid
	}
	// 浏览器凭证也必须同一：请求键只在原始设备上有意义，换个浏览器不构成"重试"。
	if task.BrowserDigest == "" || task.BrowserDigest != req.BrowserDigest {
		return nil, ErrRechargeCheckoutInvalid
	}
	// 持有人必须逐字同一：同键换联系方式是另一次购买意图，不能把原单交给另一个联系方式。
	contactIndex, err := rechargeStore.ContactIndex(req.Contact)
	if err != nil {
		return nil, err
	}
	if task.ContactIndex == "" || task.ContactIndex != contactIndex {
		return nil, ErrRechargeCheckoutInvalid
	}
	if sku == nil {
		return nil, ErrRechargeCheckoutInvalid
	}
	orderStore := tx.Orders()
	order, err := orderStore.GetByID(*task.ParentOrderID)
	if err != nil {
		return nil, err
	}
	if order == nil || order.Status != constants.OrderStatusPendingPayment {
		return nil, ErrRechargeCheckoutInvalid
	}
	if order.BizType != constants.FulfillmentTypeGPTRecharge {
		return nil, ErrRechargeFrozen
	}
	child, err := orderStore.GetByID(task.ChildOrderID)
	if err != nil {
		return nil, err
	}
	if child == nil || child.ParentID == nil || *child.ParentID != order.ID {
		return nil, ErrRechargeFrozen
	}
	if child.BizType != constants.FulfillmentTypeGPTRecharge {
		return nil, ErrRechargeFrozen
	}
	items, err := orderStore.ListItemsByOrderID(child.ID)
	if err != nil {
		return nil, err
	}
	// 意图必须逐项同一：单品、本商户充值商品、解析后的同一 SKU、数量 1、用途一致。
	if len(items) != 1 || items[0].ProductID != s.rechargeProductID || items[0].SKUID != sku.ID || items[0].Quantity != 1 {
		return nil, ErrRechargeCheckoutInvalid
	}
	if items[0].FulfillmentType != constants.FulfillmentTypeGPTRecharge {
		return nil, ErrRechargeFrozen
	}
	return order, nil
}

// resolveRechargeSKU 在事务内把套餐身份统一收敛到一个 SKU：编码入参按本商户商品下的
// 编码查；数值 ID 入参按 ID 查后必须属于本商户充值商品。编码白名单由调用方对解析结果
// 统一校验一次，确保两条入口走同一判定。回放比对、占位摘要与落单都只认这一个结果，
// 保证"按编码"与"按 ID"是同一身份（缺陷 23）。
// 可售性（商品启用、SKU 启用、价格）由调用方在回放之后单独判定：历史单的套餐下架
// 不能让买家的重试变成"内容不符"。
func resolveRechargeSKU(tx ordercontract.Transaction, productID uint, req gptapplication.CheckoutRequest) (*productdomain.ProductSKU, error) {
	switch {
	case req.SKU != "":
		sku, err := tx.ProductSKUs().GetByProductAndCode(productID, req.SKU)
		if err != nil {
			return nil, err
		}
		if sku == nil || sku.ProductID != productID {
			return nil, ErrProductSKUInvalid
		}
		return sku, nil
	case req.SKUID != "":
		skuID, err := strconv.ParseUint(req.SKUID, 10, 64)
		if err != nil || skuID == 0 {
			return nil, ErrRechargeSKUUnsupported
		}
		sku, err := tx.ProductSKUs().GetByID(uint(skuID))
		if err != nil {
			return nil, err
		}
		if sku == nil || sku.ProductID != productID {
			return nil, ErrProductSKUInvalid
		}
		return sku, nil
	default:
		return nil, ErrRechargeCheckoutInvalid
	}
}

type orderCreateParams struct {
	UserID                   uint
	GuestEmail               string
	GuestPassword            string
	GuestLocale              string
	Tenant                   resellercontract.TenantContext
	Items                    []CreateOrderItem
	CouponCode               string
	AffiliateCode            string
	AffiliateVisitorKey      string
	ClientIP                 string
	RiskIP                   string
	RiskPaymentExpireMinutes int
	RiskCheckResult          orderriskcontract.CheckResult
	IsGuest                  bool
	ManualFormData           map[string]jsonmap.JSON
	SkipManualFormCheck      bool
	SkipRiskControl          bool
	SkipIPRiskControl        bool
}

// OrderPreview 订单金额预览
type OrderPreview struct {
	Currency                string             `json:"currency"`
	OriginalAmount          money.Amount       `json:"original_amount"`
	MemberDiscountAmount    money.Amount       `json:"member_discount_amount"`
	DiscountAmount          money.Amount       `json:"discount_amount"`
	PromotionDiscountAmount money.Amount       `json:"promotion_discount_amount"`
	WholesaleDiscountAmount money.Amount       `json:"wholesale_discount_amount"`
	TotalAmount             money.Amount       `json:"total_amount"`
	Items                   []OrderPreviewItem `json:"items"`
}

// OrderPreviewItem 订单项金额预览
type OrderPreviewItem struct {
	ProductID          uint              `json:"product_id"`
	SKUID              uint              `json:"sku_id"`
	TitleJSON          jsonmap.JSON      `json:"title"`
	SKUSnapshotJSON    jsonmap.JSON      `json:"sku_snapshot"`
	Tags               jsonslice.Strings `json:"tags"`
	OriginalUnitPrice  money.Amount      `json:"original_unit_price"`
	UnitPrice          money.Amount      `json:"unit_price"`
	Quantity           int               `json:"quantity"`
	OriginalTotalPrice money.Amount      `json:"original_total_price"`
	TotalPrice         money.Amount      `json:"total_price"`
	MemberDiscount     money.Amount      `json:"member_discount_amount"`
	CouponDiscount     money.Amount      `json:"coupon_discount_amount"`
	PromotionDiscount  money.Amount      `json:"promotion_discount_amount"`
	WholesaleDiscount  money.Amount      `json:"wholesale_discount_amount"`
	FulfillmentType    string            `json:"fulfillment_type"`
}

type orderBuildResult struct {
	Plans                   []childOrderPlan
	OrderItems              []orderdomain.OrderItem
	OriginalAmount          decimal.Decimal
	MemberDiscountAmount    decimal.Decimal
	PromotionDiscountAmount decimal.Decimal
	WholesaleDiscountAmount decimal.Decimal
	DiscountAmount          decimal.Decimal
	TotalAmount             decimal.Decimal
	Currency                string
	OrderPromotionID        *uint
	MemberLevelID           *uint
	AppliedCoupon           *coupondomain.Coupon
}

// PreviewOrder 用户订单金额预览
func (s *OrderService) PreviewOrder(input CreateOrderInput) (*OrderPreview, error) {
	if input.UserID == 0 {
		return nil, ErrInvalidOrderItem
	}
	params := orderCreateParams{
		UserID:              input.UserID,
		Tenant:              input.Tenant,
		Items:               input.Items,
		CouponCode:          input.CouponCode,
		AffiliateCode:       input.AffiliateCode,
		AffiliateVisitorKey: input.AffiliateVisitorKey,
		ClientIP:            input.ClientIP,
		ManualFormData:      input.ManualFormData,
		SkipManualFormCheck: true,
	}
	if err := s.checkOrderRisk(&params, false); err != nil {
		return nil, err
	}
	return s.previewOrder(params)
}

// PreviewGuestOrder 游客订单金额预览
func (s *OrderService) PreviewGuestOrder(input CreateGuestOrderInput) (*OrderPreview, error) {
	params := orderCreateParams{
		GuestEmail:          input.Email,
		GuestPassword:       input.OrderPassword,
		GuestLocale:         input.Locale,
		Tenant:              input.Tenant,
		Items:               input.Items,
		CouponCode:          input.CouponCode,
		AffiliateCode:       input.AffiliateCode,
		AffiliateVisitorKey: input.AffiliateVisitorKey,
		ClientIP:            input.ClientIP,
		IsGuest:             true,
		ManualFormData:      input.ManualFormData,
		SkipManualFormCheck: true,
	}
	if err := s.checkOrderRisk(&params, false); err != nil {
		return nil, err
	}
	return s.previewOrder(params)
}

func (s *OrderService) previewOrder(input orderCreateParams) (*OrderPreview, error) {
	result, err := s.buildOrderResult(input)
	if err != nil {
		return nil, err
	}
	if s.resellerPricingResolver != nil {
		if _, err := s.resellerPricingResolver.ApplyToOrderBuildResult(input.Tenant, input.UserID, result); err != nil {
			return nil, err
		}
	} else if isResellerOrderContext(input.Tenant) {
		return nil, ErrResellerProductNotListed
	}
	items := make([]OrderPreviewItem, 0, len(result.Plans))
	for _, plan := range result.Plans {
		item := plan.Item
		items = append(items, OrderPreviewItem{
			ProductID:          item.ProductID,
			SKUID:              item.SKUID,
			TitleJSON:          item.TitleJSON,
			SKUSnapshotJSON:    item.SKUSnapshotJSON,
			Tags:               item.Tags,
			OriginalUnitPrice:  item.OriginalUnitPrice,
			UnitPrice:          item.UnitPrice,
			Quantity:           item.Quantity,
			OriginalTotalPrice: item.OriginalTotalPrice,
			TotalPrice:         item.TotalPrice,
			MemberDiscount:     item.MemberDiscount,
			CouponDiscount:     item.CouponDiscount,
			PromotionDiscount:  item.PromotionDiscount,
			WholesaleDiscount:  item.WholesaleDiscount,
			FulfillmentType:    item.FulfillmentType,
		})
	}
	return &OrderPreview{
		Currency:                result.Currency,
		OriginalAmount:          money.FromDecimal(result.OriginalAmount),
		MemberDiscountAmount:    money.FromDecimal(result.MemberDiscountAmount),
		DiscountAmount:          money.FromDecimal(result.DiscountAmount),
		PromotionDiscountAmount: money.FromDecimal(result.PromotionDiscountAmount),
		WholesaleDiscountAmount: money.FromDecimal(result.WholesaleDiscountAmount),
		TotalAmount:             money.FromDecimal(result.TotalAmount),
		Items:                   items,
	}, nil
}

func (s *OrderService) createOrder(input orderCreateParams) (*orderdomain.Order, error) {
	if s.queueClient == nil || !s.queueClient.Enabled() {
		return nil, ErrQueueUnavailable
	}

	if err := s.checkOrderRisk(&input, true); err != nil {
		return nil, err
	}

	result, err := s.buildOrderResult(input)
	if err != nil {
		return nil, err
	}
	var pricingCtx *resellercontract.OrderPricingContext
	if s.resellerPricingResolver != nil {
		pricingCtx, err = s.resellerPricingResolver.ApplyToOrderBuildResult(input.Tenant, input.UserID, result)
		if err != nil {
			return nil, err
		}
	} else if isResellerOrderContext(input.Tenant) {
		return nil, ErrResellerProductNotListed
	}

	// 仅允许钱包余额支付时，在创建订单（锁库存）前预校验余额是否充足
	if s.settingService != nil && s.settingService.GetWalletOnlyPayment() {
		if input.UserID == 0 {
			// 游客无钱包，wallet-only 模式下不允许下单
			return nil, walletcontract.ErrOnlyPaymentRequired
		}
		if s.walletService == nil {
			return nil, walletcontract.ErrOnlyPaymentRequired
		}
		account, accErr := s.walletService.GetAccount(input.UserID)
		if accErr != nil {
			return nil, walletcontract.ErrOnlyPaymentRequired
		}
		if account.Balance.Decimal.LessThan(result.TotalAmount) {
			return nil, walletcontract.ErrInsufficientBalance
		}
	}

	affiliateCode := affiliatedomain.NormalizeCode(input.AffiliateCode)
	affiliateVisitorKey := strings.TrimSpace(input.AffiliateVisitorKey)
	var affiliateProfileID *uint
	if pricingCtx != nil {
		affiliateCode = ""
		affiliateVisitorKey = ""
	} else if s.affiliateSvc != nil {
		resolvedID, resolvedCode, resolveErr := s.affiliateSvc.ResolveOrderAffiliateSnapshot(input.UserID, affiliateCode, affiliateVisitorKey)
		if resolveErr != nil {
			return nil, resolveErr
		}
		affiliateProfileID = resolvedID
		affiliateCode = resolvedCode
	}

	if len(input.Items) == 0 {
		return nil, ErrInvalidOrderItem
	}
	if s.productSKURepo == nil {
		return nil, ErrProductSKUInvalid
	}
	if input.IsGuest && input.GuestEmail == "" {
		return nil, ErrGuestEmailRequired
	}
	if input.IsGuest {
		if err := validateGuestPassword(input.GuestPassword); err != nil {
			return nil, err
		}
	}

	expireMinutes := s.resolveExpireMinutes()
	if input.RiskPaymentExpireMinutes > 0 {
		expireMinutes = input.RiskPaymentExpireMinutes
	}
	now := time.Now()
	expiresAt := now.Add(time.Duration(expireMinutes) * time.Minute)
	order := &orderdomain.Order{
		OrderNo:                 generateOrderNo(),
		UserID:                  input.UserID,
		GuestEmail:              input.GuestEmail,
		GuestPassword:           input.GuestPassword,
		GuestLocale:             input.GuestLocale,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                result.Currency,
		OriginalAmount:          money.FromDecimal(result.OriginalAmount),
		MemberDiscountAmount:    money.FromDecimal(result.MemberDiscountAmount),
		DiscountAmount:          money.FromDecimal(result.DiscountAmount),
		PromotionDiscountAmount: money.FromDecimal(result.PromotionDiscountAmount),
		WholesaleDiscountAmount: money.FromDecimal(result.WholesaleDiscountAmount),
		TotalAmount:             money.FromDecimal(result.TotalAmount),
		WalletPaidAmount:        money.FromDecimal(decimal.Zero),
		OnlinePaidAmount:        money.FromDecimal(result.TotalAmount),
		RefundedAmount:          money.FromDecimal(decimal.Zero),
		MemberLevelID:           result.MemberLevelID,
		CouponID:                nil,
		PromotionID:             result.OrderPromotionID,
		AffiliateProfileID:      affiliateProfileID,
		AffiliateCode:           affiliateCode,
		ExpiresAt:               &expiresAt,
		ClientIP:                strings.TrimSpace(input.ClientIP),
		RiskIP:                  input.RiskIP,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if pricingCtx != nil {
		resellerID := pricingCtx.ResellerID
		order.ResellerID = &resellerID
		order.ResellerDomain = pricingCtx.Domain
		order.ResellerProfitAmount = money.FromDecimal(pricingCtx.EffectiveProfit)
	}

	if result.AppliedCoupon != nil {
		order.CouponID = &result.AppliedCoupon.ID
	}

	err = s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		orderStore := tx.Orders()
		productSKURepo := tx.ProductSKUs()
		if s.riskControlSvc != nil && !input.SkipRiskControl {
			if err := s.riskControlSvc.CheckPendingOrderAllowed(buildRiskCheckInput(input, false), input.RiskCheckResult, orderStore); err != nil {
				return err
			}
		}
		if err := orderStore.Create(order, nil); err != nil {
			return err
		}

		for idx := range result.Plans {
			plan := result.Plans[idx]
			childProfit := decimal.Zero
			if pricingCtx != nil && idx < len(pricingCtx.Items) && pricingCtx.ProfitEligible {
				childProfit = pricingCtx.Items[idx].ProfitAmount
			}
			childOrder := &orderdomain.Order{
				OrderNo:                 buildChildOrderNo(order.OrderNo, idx+1),
				ParentID:                &order.ID,
				UserID:                  order.UserID,
				GuestEmail:              order.GuestEmail,
				GuestPassword:           input.GuestPassword,
				GuestLocale:             order.GuestLocale,
				Status:                  constants.OrderStatusPendingPayment,
				Currency:                plan.Currency,
				OriginalAmount:          money.FromDecimal(plan.TotalAmount),
				MemberDiscountAmount:    money.FromDecimal(plan.MemberDiscount),
				DiscountAmount:          money.FromDecimal(plan.CouponDiscount),
				PromotionDiscountAmount: money.FromDecimal(plan.PromotionDiscount),
				WholesaleDiscountAmount: money.FromDecimal(plan.WholesaleDiscount),
				TotalAmount:             money.FromDecimal(normalizeOrderAmount(plan.TotalAmount.Sub(plan.CouponDiscount))),
				WalletPaidAmount:        money.FromDecimal(decimal.Zero),
				OnlinePaidAmount:        money.FromDecimal(normalizeOrderAmount(plan.TotalAmount.Sub(plan.CouponDiscount))),
				RefundedAmount:          money.FromDecimal(decimal.Zero),
				CouponID:                nil,
				PromotionID:             plan.Item.PromotionID,
				AffiliateProfileID:      affiliateProfileID,
				AffiliateCode:           affiliateCode,
				ExpiresAt:               &expiresAt,
				ClientIP:                order.ClientIP,
				RiskIP:                  order.RiskIP,
				CreatedAt:               now,
				UpdatedAt:               now,
			}
			if pricingCtx != nil {
				resellerID := pricingCtx.ResellerID
				childOrder.ResellerID = &resellerID
				childOrder.ResellerDomain = pricingCtx.Domain
				childOrder.ResellerProfitAmount = money.FromDecimal(childProfit)
			}
			if result.AppliedCoupon != nil && plan.CouponDiscount.GreaterThan(decimal.Zero) {
				childOrder.CouponID = &result.AppliedCoupon.ID
			}
			items := []orderdomain.OrderItem{plan.Item}
			if err := orderStore.Create(childOrder, items); err != nil {
				return err
			}
			if len(items) > 0 {
				result.Plans[idx].Item = items[0]
				plan.Item = items[0]
				if pricingCtx != nil {
					pricingCtx.BindCreatedOrderItem(idx, childOrder.ID, items[0].ID)
				}
			}

			if strings.TrimSpace(plan.Item.FulfillmentType) == constants.FulfillmentTypeAuto {
				secretRepo := tx.CardSecrets()
				rows, err := secretRepo.ListAvailableByProductForUpdate(plan.Item.ProductID, plan.Item.SKUID, plan.Item.Quantity)
				if err != nil {
					return err
				}
				if len(rows) < plan.Item.Quantity {
					return ErrCardSecretInsufficient
				}
				ids := make([]uint, 0, len(rows))
				for _, row := range rows {
					ids = append(ids, row.ID)
				}
				affected, err := secretRepo.Reserve(ids, childOrder.ID, now)
				if err != nil {
					return err
				}
				if int(affected) != len(ids) {
					return ErrCardSecretInsufficient
				}
			}
			if strings.TrimSpace(plan.Item.FulfillmentType) == constants.FulfillmentTypeManual &&
				plan.SKU != nil &&
				productdomain.ShouldEnforceManualSKUStock(plan.Product, plan.SKU) {
				affected, err := productSKURepo.ReserveManualStock(plan.Item.SKUID, plan.Item.Quantity)
				if err != nil {
					return err
				}
				if affected == 0 {
					return ErrManualStockInsufficient
				}
			}
		}

		if result.AppliedCoupon != nil {
			couponRepo := tx.Coupons()
			usageRepo := tx.CouponUsages()
			lockedCoupon, err := couponRepo.GetByIDForUpdate(result.AppliedCoupon.ID)
			if err != nil {
				return err
			}
			if lockedCoupon == nil {
				return couponcontract.ErrNotFound
			}
			if lockedCoupon.UsageLimit > 0 && lockedCoupon.UsedCount >= lockedCoupon.UsageLimit {
				return couponcontract.ErrUsageLimit
			}
			if lockedCoupon.PerUserLimit > 0 && input.UserID != 0 {
				count, err := usageRepo.CountByUser(lockedCoupon.ID, input.UserID)
				if err != nil {
					return err
				}
				if int(count) >= lockedCoupon.PerUserLimit {
					return couponcontract.ErrPerUserLimit
				}
			}
			usage := &coupondomain.CouponUsage{
				CouponID:       result.AppliedCoupon.ID,
				UserID:         input.UserID,
				OrderID:        order.ID,
				DiscountAmount: money.FromDecimal(result.DiscountAmount),
				CreatedAt:      now,
			}
			if err := usageRepo.Create(usage); err != nil {
				return err
			}
			if err := couponRepo.IncrementUsedCount(result.AppliedCoupon.ID, 1); err != nil {
				return err
			}
		}
		if pricingCtx != nil {
			resellerRepo := tx.ResellerOrders()
			if err := resellerRepo.CreateOrderSnapshot(pricingCtx.BuildSnapshot(order.ID, now)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		for _, couponErr := range []error{
			couponcontract.ErrNotFound,
			couponcontract.ErrUsageLimit,
			couponcontract.ErrPerUserLimit,
		} {
			if errors.Is(err, couponErr) {
				return nil, err
			}
		}
		for _, riskErr := range []error{
			orderriskcontract.ErrClientIPUnavailable,
			orderriskcontract.ErrTooManyPendingOrders,
			orderriskcontract.ErrProductQuantityLimit,
			orderriskcontract.ErrPendingProductQuantityLimit,
			orderriskcontract.ErrOrderRateLimited,
		} {
			if errors.Is(err, riskErr) {
				return nil, err
			}
		}
		if errors.Is(err, ErrCardSecretInsufficient) {
			return nil, ErrCardSecretInsufficient
		}
		if errors.Is(err, ErrManualStockInsufficient) {
			return nil, ErrManualStockInsufficient
		}
		return nil, ErrOrderCreateFailed
	}

	if s.queueClient != nil {
		if err := s.queueClient.EnqueueTimeoutCancel(order.ID, time.Duration(expireMinutes)*time.Minute); err != nil {
			logger.Errorw("order_enqueue_timeout_cancel_failed",
				"order_id", order.ID,
				"order_no", order.OrderNo,
				"error", err,
			)
			full, fetchErr := s.orderStore.GetByID(order.ID)
			if fetchErr != nil {
				logger.Errorw("order_fetch_for_timeout_rollback_failed",
					"order_id", order.ID,
					"order_no", order.OrderNo,
					"error", fetchErr,
				)
			} else if full != nil {
				if cancelErr := s.cancelOrderWithChildren(full, true, constants.OrderCancelSourceSystem); cancelErr != nil {
					logger.Errorw("order_timeout_rollback_cancel_failed",
						"order_id", order.ID,
						"order_no", order.OrderNo,
						"error", cancelErr,
					)
				}
			}
			return nil, ErrQueueUnavailable
		}
	}

	full, err := s.orderStore.GetByID(order.ID)
	if err == nil && full != nil {
		FillOrderItemsFromChildren(full)
		return full, nil
	}
	FillOrderItemsFromChildren(order)
	return order, nil
}

func (s *OrderService) checkOrderRisk(input *orderCreateParams, consumeRateLimit bool) error {
	if input == nil {
		return nil
	}
	input.ClientIP = strings.TrimSpace(input.ClientIP)
	input.RiskIP = orderriskcontract.NormalizeRiskIP(input.ClientIP)
	input.RiskPaymentExpireMinutes = 0
	input.RiskCheckResult = orderriskcontract.CheckResult{}
	if s.riskControlSvc == nil || input.SkipRiskControl {
		return nil
	}
	result, err := s.riskControlSvc.CheckOrderAllowed(buildRiskCheckInput(*input, consumeRateLimit))
	if err != nil {
		return err
	}
	input.RiskIP = result.RiskIP
	input.RiskPaymentExpireMinutes = result.PaymentExpireMinutes
	input.RiskCheckResult = result
	return nil
}

func buildRiskCheckInput(input orderCreateParams, consumeRateLimit bool) orderriskcontract.CheckInput {
	items := make([]orderriskcontract.OrderItem, 0, len(input.Items))
	for _, item := range input.Items {
		items = append(items, orderriskcontract.OrderItem{ProductID: item.ProductID, Quantity: item.Quantity})
	}
	return orderriskcontract.CheckInput{
		UserID:           input.UserID,
		ClientIP:         input.ClientIP,
		RiskIP:           input.RiskIP,
		IsGuest:          input.IsGuest,
		SkipIPCheck:      input.SkipIPRiskControl,
		ConsumeRateLimit: consumeRateLimit,
		Items:            items,
	}
}

func generateOrderNo() string {
	return serial.Generate("DJ")
}

// guestPasswordMinLength 游客订单密码最小长度
const guestPasswordMinLength = 6

func validateGuestPassword(password string) error {
	password = strings.TrimSpace(password)
	if password == "" {
		return ErrGuestPasswordRequired
	}
	if len([]rune(password)) < guestPasswordMinLength {
		return ErrGuestPasswordTooShort
	}
	return nil
}

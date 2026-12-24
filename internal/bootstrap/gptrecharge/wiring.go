package gptrecharge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dujiao-next/internal/app/container"
	"github.com/dujiao-next/internal/cache"
	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	auditlogapp "github.com/dujiao-next/internal/modules/auditlog/application"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	gptapplication "github.com/dujiao-next/internal/modules/gptrecharge/application"
	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	gptgormstore "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/gormstore"
	gptmerchant "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/merchant"
	gptqueue "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/queueadapter"
	gptversion "github.com/dujiao-next/internal/modules/gptrecharge/infrastructure/version"
	gpthttp "github.com/dujiao-next/internal/modules/gptrecharge/transport/http"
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
// 未启用时不装配任何领域服务，HTTP 入口按停卖返回，Worker 对应任务静默跳过。
func Assemble(c *container.Container) error {
	if c == nil || c.Config == nil {
		return errors.New("gpt recharge: container is nil")
	}
	cfg := c.Config.GptRecharge
	if !cfg.Enabled {
		return nil
	}

	if msg := cfg.ValidateRechargeSecrets(); msg != "" {
		return errors.New(msg)
	}
	if strings.TrimSpace(cfg.CSRFTokenSecret(c.Config.App.SecretKey)) == "" {
		return errors.New("gpt recharge: csrf token secret missing")
	}
	if strings.TrimSpace(cfg.ProductID) == "" ||
		strings.TrimSpace(cfg.MerchantBaseURL) == "" ||
		strings.TrimSpace(cfg.MerchantAPIKey) == "" {
		return fmt.Errorf("%w: product_id / merchant_base_url / merchant_api_key 均不得为空", errWiringConfigMissing)
	}
	if !gptcontract.KnownRechargeVersion(strings.TrimSpace(cfg.EpayVersion)) {
		return fmt.Errorf("%w: unsupported epay version %q", errWiringConfigMissing, cfg.EpayVersion)
	}

	// 验款能力断言：启动期拒绝 nil 且未实现主动查单能力的验款器。
	var verifier paymentcontract.EpayRechargeVerifier
	if c.PaymentProviderRegistry != nil {
		if adapter, ok := c.PaymentProviderRegistry.Lookup(constants.PaymentProviderEpay, ""); ok {
			if v, implements := adapter.(paymentcontract.EpayRechargeVerifier); implements {
				verifier = v
			}
		}
	}
	if verifier == nil {
		return errWiringVerifier
	}

	store := gptgormstore.NewWithKeys(gormdb.DB, gptgormstore.Keys{
		AESSecret:   cfg.AESSecret,
		IndexSecret: cfg.ContactIndexSecret,
	})

	coordinator := gptqueue.NewCoordinator(gptqueue.CoordinatorConfig{
		Client:            c.QueueClient,
		Redis:             cache.Client(),
		QueueEnabled:      c.Config.Queue.Enabled,
		SubmissionAllowed: cfg.SubmitAllowed,
		QueueName:         queue.DefaultQueue,
	})

	resolver, err := gptversion.New(cfg.EpayVersion)
	if err != nil {
		return fmt.Errorf("%w: %v", errWiringConfigMissing, err)
	}

	merchantClient, err := gptmerchant.NewClient(gptmerchant.Config{
		BaseURL: cfg.MerchantBaseURL,
		APIKey:  cfg.MerchantAPIKey,
	})
	if err != nil {
		return fmt.Errorf("%w: %v", errWiringMerchant, err)
	}

	reader := &orderSnapshotReader{orders: c.OrderStore}
	cards := &rechargeCards{secrets: cardsecretgormstore.NewRechargeStore(gormdb.DB)}
	alerts := &alertSink{}

	access := gptapplication.NewService(gptapplication.Options{
		Store:          store,
		Reader:         reader,
		IndexSecret:    cfg.ContactIndexSecret,
		RecoverySecret: cfg.RecoveryCodeSecret,
	})

	authorize := gptapplication.NewAuthorizeService(gptapplication.AuthorizeOptions{
		Store:        store,
		Merchant:     merchantClient,
		Reader:       reader,
		AESSecret:    cfg.AESSecret,
		IndexSecret:  cfg.ContactIndexSecret,
		ChallengeTTL: time.Duration(cfg.ChallengeTTLMinutes) * time.Minute,
	})

	submit := gptapplication.NewSubmitService(gptapplication.SubmitOptions{
		Store:       store,
		Merchant:    merchantClient,
		Gate:        coordinator,
		Cards:       cards,
		Alerts:      alerts,
		Reader:      reader,
		AESSecret:   cfg.AESSecret,
		IndexSecret: cfg.ContactIndexSecret,
	})

	poll := gptapplication.NewPollService(gptapplication.PollOptions{
		Store:    store,
		Merchant: merchantClient,
		Cards:    cards,
		Gate:     coordinator,
		Alerts:   alerts,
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
		Merchant:       merchantClient,
		Coordinator:    coordinator,
		Versions:       resolver,
		Alerts:         alerts,
		OrphanRecovery: orphanRecovery,
	})

	refund := orderrefund.NewRechargeRefundService(orderrefund.RechargeRefundOptions{
		OrderStore: c.OrderStore,
		Payments:   c.PaymentStore,
		Settings:   c.SettingService,
	})

	// 启动期非空断言：协调器 / 版本解析器 / 闸门任一缺失即拒绝装配，
	// 禁止运行时静默 nil。心跳新鲜度由 ReadyForSale 在入口处 fail-closed 判断。
	if coordinator == nil || resolver == nil || merchantClient == nil {
		return errors.New("gpt recharge: coordinator / version resolver / merchant must not be nil")
	}
	if orphanRecovery == nil {
		return errors.New("gpt recharge: orphan receipt recovery must not be nil")
	}

	c.GptRechargeStore = store
	c.GptRechargeCoordinator = coordinator
	c.GptRechargeMerchant = merchantClient
	c.GptRechargeAccess = access
	c.GptRechargeAuthorize = authorize
	c.GptRechargeSubmit = submit
	c.GptRechargePoll = poll
	c.GptRechargeReconcile = reconcile
	c.GptRechargeRefund = refund

	return nil
}

// Handlers 是充值 HTTP 入口装配结果。
type Handlers struct {
	Storefront *gpthttp.StorefrontHandler
	Access     *gpthttp.Handler
	Admin      *gpthttp.AdminHandler
}

// New 装配充值 HTTP 处理器；未启用时返回 nil 处理器，路由层按停卖不注册。
func New(c *container.Container) Handlers {
	var storefront *gpthttp.StorefrontHandler
	var accessHandler *gpthttp.Handler
	var admin *gpthttp.AdminHandler
	if c.Config.GptRecharge.Enabled {
		accessHandler = gpthttp.NewHandler(c.GptRechargeAccess, nil)
		resolver := &orderNoResolver{}
		if concrete, ok := c.OrderStore.(*ordergormstore.Store); ok {
			resolver.store = concrete
		}
		plans := &rechargePlanCatalog{
			skus:      c.ProductSKURepo,
			productID: c.OrderService.RechargeProductID(),
			currency:  catalogCurrency(c.SettingService),
		}
		storefront = gpthttp.NewStorefrontHandler(
			accessHandler,
			c.OrderService,
			c.GptRechargeService,
			c.GptRechargeAuthorize,
			c.GptRechargeSubmit,
			c.GptRechargeReconcile,
			plans,
			resolver,
			c.Config.GptRecharge.CSRFTokenSecret(c.Config.App.SecretKey),
		)
		admin = gpthttp.NewAdminHandler(
			c.GptRechargeStore,
			&orderPaidAtReader{store: c.OrderStore},
			c.GptRechargeStore,
			&auditRevealSink{svc: c.AuthzAuditService},
			c.GptRechargeRefund,
			c.GptRechargePoll,
			c.GptRechargePoll,
		)
	}
	return Handlers{Storefront: storefront, Access: accessHandler, Admin: admin}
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

// orderPaidAtReader 把订单仓储适配为后台读取支付时间的窄端口；缺仓储或订单不存在返回 nil。
type orderPaidAtReader struct {
	store ordercontract.Store
}

func (r *orderPaidAtReader) GetOrderPaidAt(orderID uint) (*time.Time, error) {
	if r == nil || r.store == nil {
		return nil, nil
	}
	order, err := r.store.GetByID(orderID)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, nil
	}
	return order.PaidAt, nil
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
	}
	if len(order.Items) > 0 {
		snapshot.SKUCode = skuCode(order.Items[0].SKUSnapshotJSON)
	}
	return snapshot, nil
}

func skuCode(snap jsonmap.JSON) string {
	if len(snap) == 0 {
		return ""
	}
	for _, key := range []string{"code", "sku_code", "SKUCode"} {
		if value, ok := snap[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// rechargePlanCatalog 把商品 SKU 仓储适配为前台套餐目录读取端口；仅返回首发允许集合内的 SKU。
type rechargePlanCatalog struct {
	skus      productcontract.SKURepository
	productID uint
	currency  string
}

func (r *rechargePlanCatalog) Plans(_ context.Context) ([]gpthttp.PlanItem, error) {
	if r == nil || r.productID == 0 || r.skus == nil {
		return nil, nil
	}
	list, err := r.skus.ListByProduct(r.productID, true)
	if err != nil {
		return nil, err
	}
	items := make([]gpthttp.PlanItem, 0, len(list))
	for _, sku := range list {
		code, ok := gptcontract.NormalizeSKUCode(sku.SKUCode)
		if !ok {
			continue
		}
		saleable := sku.IsActive && sku.PriceAmount.Decimal.GreaterThan(decimal.Zero)
		items = append(items, gpthttp.PlanItem{
			SKUID:    sku.ID,
			SKUCode:  code,
			Name:     code,
			Price:    sku.PriceAmount.String(),
			Currency: r.currency,
			Saleable: saleable,
		})
	}
	return items, nil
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
type rechargeCards struct {
	secrets interface {
		ListReservedByChildOrderID(childID uint) ([]cardsecretdomain.Secret, error)
	}
}

func (r *rechargeCards) ReservedRechargeCard(childID uint) (gptcontract.ReservedCard, error) {
	if r == nil || r.secrets == nil {
		return gptcontract.ReservedCard{}, errors.New("card source unavailable")
	}
	secrets, err := r.secrets.ListReservedByChildOrderID(childID)
	if err != nil {
		return gptcontract.ReservedCard{}, err
	}
	if len(secrets) == 0 {
		return gptcontract.ReservedCard{}, nil
	}
	first := secrets[0]
	return gptcontract.ReservedCard{
		CardID:  first.ID,
		SKUID:   first.SKUID,
		CardKey: first.Secret,
	}, nil
}

// alertSink 缺通知出口时的兜底告警：只保留本地日志证据，不产生外部副作用。
type alertSink struct{}

func (alertSink) AlertRecharge(kind string, taskID uint, attemptNo int, detail string) {
	logger.Warnw("gpt_recharge_alert", "kind", kind, "task_id", taskID, "attempt", attemptNo, "detail", detail)
}

// 编译期确保装配结果满足领域端口。
var (
	_ gptcontract.RechargeCardSource  = (*rechargeCards)(nil)
	_ gptcontract.OrderSnapshotReader = (*orderSnapshotReader)(nil)
	_ gptcontract.AlertSink           = (*alertSink)(nil)
)

// 保留 context 引用避免未使用导入；ReadyForSale 入口使用。
var _ = context.Background
